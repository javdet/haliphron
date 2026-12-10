package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strconv"
	"sync"
	"time"

	"github.com/automagicops/haliphron/backend/app"
)

// The bot's updates.
//
// Telegram hands a bot's updates to one consumer. A second concurrent
// getUpdates is refused with 409, and so is any getUpdates while a webhook is
// set. So one replica at a time polls: the one holding the platform's poller
// lock in the store. The others stand by and try for the lock now and then; a
// replica that dies releases it with its database session.
//
// Nothing depends on there being one poller. An update is confirmed only when
// the next getUpdates names an offset past it, and that call is made only once
// every message of the batch has been journalled and handled. A poller that
// dies mid-batch leaves the batch unconfirmed, the next poller is given it
// again, the journal takes the same rows again, and the claim in
// app.Chat.Handle makes the second handling a duplicate.
//
// Telegram keeps unconfirmed updates for 24 hours. A bot nobody polled for
// longer has lost what was said in that time, and the journal has a gap.

const (
	// pollSeconds is how long one getUpdates waits for the first update. Below
	// the 30 seconds many proxies allow an idle request.
	pollSeconds = 25
	// standby is how often a replica that is not the poller tries for the
	// lock.
	standby     = 10 * time.Second
	minBackoff  = time.Second
	maxBackoff  = time.Minute
	stableAfter = time.Minute
	// pruneEvery is how often the poller deletes journal rows past their
	// retention.
	pruneEvery = time.Hour
	// workers bounds the messages handled at once.
	workers = 8
)

// Handler is what the poller hands messages to. *app.Chat is one.
type Handler interface {
	Handle(ctx context.Context, m app.ChatMessage) (app.ChatOutcome, error)
	Allows(channelID string) bool
}

// Leadership is the store's say over which replica polls. *app.Service is
// one.
type Leadership interface {
	HoldChatPoller(ctx context.Context, platform string) (app.ChatPollerLock, bool, error)
	PruneChatJournal(ctx context.Context, platform string) (int64, error)
}

// Poller consumes the bot's updates while this replica holds the lock.
type Poller struct {
	client  *Client
	handler Handler
	journal Journal
	lead    Leadership
	log     *slog.Logger

	slots chan struct{}

	// Timings, fields so a test need not wait for them.
	standby, minBackoff, maxBackoff time.Duration
	pollSeconds                     int

	polling chan struct{} // closed on the first answered poll, for tests
	once    sync.Once

	mu        sync.Mutex
	strangers map[int64]bool
}

// NewPoller returns a poller that hands the bot's messages to handler.
func NewPoller(c *Client, handler Handler, journal Journal, lead Leadership, log *slog.Logger) *Poller {
	return &Poller{
		client:      c,
		handler:     handler,
		journal:     journal,
		lead:        lead,
		log:         log.With("platform", Name),
		slots:       make(chan struct{}, workers),
		standby:     standby,
		minBackoff:  minBackoff,
		maxBackoff:  maxBackoff,
		pollSeconds: pollSeconds,
		polling:     make(chan struct{}),
		strangers:   make(map[int64]bool),
	}
}

// WithTimings shortens the waits, for tests.
func (p *Poller) WithTimings(standby time.Duration, pollSeconds int) *Poller {
	if standby > 0 {
		p.standby = standby
		p.minBackoff = standby
	}
	if pollSeconds >= 0 {
		p.pollSeconds = pollSeconds
	}
	return p
}

// Polling is closed once this poller has first been answered by Telegram.
func (p *Poller) Polling() <-chan struct{} { return p.polling }

// Run stands by or polls until the context ends.
func (p *Poller) Run(ctx context.Context) {
	backoff := p.minBackoff
	for {
		lock, ok, err := p.lead.HoldChatPoller(ctx, Name)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			p.log.Warn("could not ask the store which replica polls Telegram", "error", err)
		case !ok:
			// Another replica polls. Quiet: this is every replica but one.
			if !p.wait(ctx, jitter(p.standby)) {
				return
			}
			continue
		default:
			started := time.Now()
			err = p.poll(ctx, lock)
			lock.Release()
			if ctx.Err() != nil {
				return
			}
			if time.Since(started) >= stableAfter {
				backoff = p.minBackoff
			}
			p.report(err, &backoff)
		}
		if !p.wait(ctx, jitter(backoff)) {
			return
		}
		backoff = min(backoff*2, p.maxBackoff)
	}
}

// report logs why polling stopped, and stretches the wait where retrying
// sooner cannot help.
func (p *Poller) report(err error, backoff *time.Duration) {
	var apiErr *APIError
	switch {
	case err == nil:
	case errors.As(err, &apiErr) && apiErr.Unauthorised():
		// A revoked or mistyped token does not fix itself, but the API this
		// process also serves is no reason to stop.
		*backoff = p.maxBackoff
		p.log.Error("Telegram refused the bot's token", "method", apiErr.Method, "retry_in", *backoff)
	case errors.As(err, &apiErr) && apiErr.Conflict():
		*backoff = p.maxBackoff
		p.log.Error("another consumer is taking this bot's updates: another installation, "+
			"or a script, polls with the same token", "retry_in", *backoff)
	case errors.As(err, &apiErr) && apiErr.RetryAfter > 0:
		*backoff = max(*backoff, apiErr.RetryAfter)
		p.log.Warn("Telegram is rate limiting the bot", "method", apiErr.Method, "retry_in", *backoff)
	default:
		p.log.Warn("stopped polling Telegram", "error", err, "retry_in", *backoff)
	}
}

// poll consumes updates while the lock holds.
func (p *Poller) poll(ctx context.Context, lock app.ChatPollerLock) error {
	self, err := p.client.Me(ctx)
	if err != nil {
		return err
	}
	if err := p.client.deleteWebhook(ctx); err != nil {
		return err
	}
	p.log.Info("this replica polls Telegram", "bot", "@"+self.Username)

	var (
		offset    int64
		lastPrune time.Time
	)
	for ctx.Err() == nil {
		if err := lock.Alive(ctx); err != nil {
			return fmt.Errorf("telegram: lost the poller lock: %w", err)
		}
		if time.Since(lastPrune) >= pruneEvery {
			lastPrune = time.Now()
			if n, err := p.lead.PruneChatJournal(ctx, Name); err != nil {
				p.log.Warn("could not prune the Telegram journal", "error", err)
			} else if n > 0 {
				p.log.Debug("pruned the Telegram journal", "messages", n)
			}
		}
		updates, err := p.client.getUpdates(ctx, offset, p.pollSeconds)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		p.once.Do(func() { close(p.polling) })
		if err := p.process(ctx, self, updates); err != nil {
			// Unconfirmed: the batch is delivered again to whoever polls next.
			return err
		}
		for _, u := range updates {
			offset = max(offset, u.UpdateID+1)
		}
	}
	return nil
}

// process journals a batch and hands its new messages to the rules, and
// returns once every one has been handled. An error is a batch that must be
// delivered again.
func (p *Poller) process(ctx context.Context, self Identity, updates []wireUpdate) error {
	var batch []app.ChatMessage
	for _, u := range updates {
		if u.MyChatMember != nil {
			p.membership(u)
			continue
		}
		m, edited := u.Message, false
		if m == nil {
			m, edited = u.EditedMessage, true
		}
		if m == nil {
			continue
		}
		if !p.handler.Allows(strconv.FormatInt(m.Chat.ID, 10)) {
			p.stranger(m.Chat)
			continue
		}
		if m.MigrateToChatID != 0 {
			p.log.Warn("an allowed Telegram group became a supergroup and changed its id; "+
				"add the new id to the allowed chats", "chat_id", m.Chat.ID, "new_chat_id", m.MigrateToChatID)
		}
		thread, err := p.threadOf(ctx, m, self)
		if err != nil {
			return err
		}
		if err := p.journal.RecordChatPost(ctx, journalPost(m, thread, self)); err != nil {
			return err
		}
		if !edited {
			batch = append(batch, decodeMessage(m, thread, self))
		}
	}

	var wg sync.WaitGroup
	for _, m := range batch {
		select {
		case p.slots <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-p.slots }()
			// The handler outlives a shutdown that starts mid-message: a claim
			// abandoned halfway is one the reply loop answers five minutes
			// later with "ask again", and finishing is cheaper than that.
			outcome, err := p.handler.Handle(context.WithoutCancel(ctx), m)
			switch {
			case err != nil:
				p.log.Error("a message could not be handled", "message", m.ID, "error", err)
			case outcome != app.ChatIgnored:
				p.log.Debug("message handled", "message", m.ID, "outcome", outcome.String())
			}
		}()
	}
	wg.Wait()
	return nil
}

// threadOf is the thread a message belongs to: its forum topic; else, for a
// reply, the thread of the message it answers, which is journalled when the
// journal did not have it; else the message itself.
func (p *Poller) threadOf(ctx context.Context, m *wireMessage, self Identity) (string, error) {
	if t := m.topicThread(); t != "" {
		return t, nil
	}
	r := m.realReply()
	if r == nil {
		return postID(m.Chat.ID, m.MessageID), nil
	}
	parent := postID(m.Chat.ID, r.MessageID)
	thread, ok, err := p.journal.ChatJournalThreadOf(ctx, Name, parent)
	if err != nil {
		return "", err
	}
	if ok {
		return thread, nil
	}
	// A reply to a message from before the bot was polling: the message is in
	// the update, without whatever it answered, so it becomes the root.
	r.Chat = m.Chat
	if err := p.journal.RecordChatPost(ctx, journalPost(r, parent, self)); err != nil {
		return "", err
	}
	return parent, nil
}

// stranger logs, once per chat and process, a chat the bot is not allowed in.
// This is how an operator learns the id of a group to allow: mention the bot
// there and read it here. Nothing the chat said is logged.
func (p *Poller) stranger(c wireChat) {
	p.mu.Lock()
	seen := p.strangers[c.ID]
	if !seen {
		if len(p.strangers) >= 1024 {
			clear(p.strangers)
		}
		p.strangers[c.ID] = true
	}
	p.mu.Unlock()
	if seen {
		return
	}
	attrs := []any{"chat_id", c.ID, "chat_type", c.Type}
	if c.Type != "private" {
		attrs = append(attrs, "chat_title", c.Title)
	}
	p.log.Info("ignoring a Telegram chat that is not among the allowed chats; "+
		"add its id to serve it", attrs...)
}

// membership logs the bot being added to or removed from a chat.
func (p *Poller) membership(u wireUpdate) {
	c, status := u.MyChatMember.Chat, u.MyChatMember.NewChatMember.Status
	allowed := p.handler.Allows(strconv.FormatInt(c.ID, 10))
	p.log.Info("the Telegram bot's membership changed", "chat_id", c.ID, "chat_type", c.Type,
		"status", status, "allowed", allowed)
}

func (p *Poller) wait(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// jitter spreads retries over ±20%, so replicas that lost Telegram at the
// same moment do not all return to it at the same moment.
func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
}
