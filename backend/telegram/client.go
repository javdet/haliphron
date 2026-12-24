// Package telegram is the chat adapter for a Telegram bot: the long poll for
// its updates, the decoding of what arrives, the journal that stands in for
// the history Telegram does not let a bot read, and the handful of Bot API
// calls the bot makes back.
//
// It is transport, like the mattermost and slack adapters. It reports what a
// message is — who wrote it, where, in which thread, whether it names the bot
// — and every decision about what to do with one is app.Chat's, including
// which chats the bot serves.
//
// Every connection is outbound. The bot long-polls api.telegram.org, so a
// backend with no public address needs an egress rule and nothing else.
//
// The bot token is part of every Bot API URL (https://api.telegram.org/bot<token>/<method>
// and /file/bot<token>/<path>). No URL is therefore ever logged or put into an
// error: transport errors are stripped of theirs.
//
// Telegram numbers a message within its chat, so every message identifier this
// package hands out is "<chat_id>:<message_id>". A thread is either a reply
// chain, named by its root message's identifier, or a forum topic, named
// "<chat_id>:t<message_thread_id>".
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/automagicops/haliphron/backend/app"
)

// Name is the platform's identifier: the chat_triggers key space and the
// created_via of the runs the bot starts.
const Name = app.ChatPlatformTelegram

// DefaultAPIURL is the Bot API's address. An installation behind a local Bot
// API server, or a proxy that forwards to Telegram, names its own.
const DefaultAPIURL = "https://api.telegram.org"

const (
	requestTimeout = 15 * time.Second
	// maxResponseBytes bounds what one Bot API answer may cost to read. A
	// getUpdates answer carries at most 100 updates.
	maxResponseBytes = 16 << 20
	// downloadTimeout bounds one file download, inside the minute the chat
	// handler has for the whole message.
	downloadTimeout = 40 * time.Second
	// maxDownloadBytes is the largest file the Bot API lets a bot download.
	maxDownloadBytes = 20 << 20
)

// Journal is where the adapter keeps what it was shown. *app.Service is one.
type Journal interface {
	RecordChatPost(ctx context.Context, p app.ChatJournalPost) error
	ChatJournalThreadOf(ctx context.Context, platform, messageID string) (string, bool, error)
	ChatJournalThread(ctx context.Context, platform, threadID string) ([]app.ChatThreadPost, error)
	ChatJournalRoots(ctx context.Context, platform, channelID string, since time.Time, limit int) (
		[]app.ChatThreadPost, error)
}

// Config is how to reach the Bot API.
type Config struct {
	// BaseURL is the Bot API's address; nil is DefaultAPIURL.
	BaseURL *url.URL
	// Token is the bot's token from @BotFather.
	Token string
	// HTTP is the client to use. Proxy settings and a custom CA arrive through
	// its transport; the default honours HTTPS_PROXY and SSL_CERT_FILE. Its
	// own Timeout, if any, must outlast a long poll.
	HTTP *http.Client
	// MaxPostRunes is the longest message posted.
	MaxPostRunes int
	// Journal records the bot's own posts and answers thread reads.
	Journal Journal
	Log     *slog.Logger
}

// Client is the bot's Bot API access.
type Client struct {
	base     *url.URL
	token    string
	http     *http.Client
	maxRunes int
	journal  Journal
	log      *slog.Logger

	mu   sync.Mutex
	self Identity
}

var _ app.ChatPlatform = (*Client)(nil)

// NewClient returns a client for the Bot API.
func NewClient(cfg Config) *Client {
	h := cfg.HTTP
	if h == nil {
		h = &http.Client{}
	}
	maxRunes := cfg.MaxPostRunes
	if maxRunes <= 0 || maxRunes > app.MaxTelegramPostRunes {
		maxRunes = app.DefaultTelegramPostRunes
	}
	var base url.URL
	if cfg.BaseURL != nil {
		base = *cfg.BaseURL
	} else {
		parsed, _ := url.Parse(DefaultAPIURL)
		base = *parsed
	}
	base.Path = strings.TrimSuffix(base.Path, "/")
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Client{
		base:     &base,
		token:    cfg.Token,
		http:     h,
		maxRunes: maxRunes,
		journal:  cfg.Journal,
		log:      log,
	}
}

// Identity is the bot as Telegram knows it.
type Identity struct {
	ID       int64
	Username string
	Name     string
}

// APIError is a request the Bot API refused.
type APIError struct {
	// Method is the Bot API method, e.g. sendMessage.
	Method string
	// Status is the HTTP status, and Code Telegram's error_code; they agree
	// whenever Telegram answered at all.
	Status int
	Code   int
	// Description is Telegram's explanation, e.g. "Bad Request: chat not
	// found". It never carries the token.
	Description string
	// RetryAfter is what a rate-limited answer asked for.
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("telegram: %s: %d %s", e.Method, e.code(), e.Description)
	}
	return fmt.Sprintf("telegram: %s: %d", e.Method, e.code())
}

func (e *APIError) code() int {
	if e.Code != 0 {
		return e.Code
	}
	return e.Status
}

// Permanent reports whether repeating the request can succeed. A refusal is
// final except for rate limiting, a conflict between consumers, and
// Telegram's own faults.
func (e *APIError) Permanent() bool {
	c := e.code()
	return c != http.StatusTooManyRequests && c != http.StatusConflict && c < 500
}

// Unauthorised reports whether the token itself was refused, which no retry
// fixes. Telegram answers a token it does not know with 401, and a malformed
// one with 404.
func (e *APIError) Unauthorised() bool {
	c := e.code()
	return c == http.StatusUnauthorized || (c == http.StatusNotFound && e.Method == "getMe")
}

// Conflict reports whether another consumer holds the bot's updates: a second
// long poll, or a webhook.
func (e *APIError) Conflict() bool { return e.code() == http.StatusConflict }

// Name implements app.ChatPlatform.
func (c *Client) Name() string { return Name }

// MaxPostRunes implements app.ChatPlatform.
func (c *Client) MaxPostRunes() int { return c.maxRunes }

// Me reads the bot's own identity, and remembers it: it is how the bot
// recognises its own messages and its own mentions.
func (c *Client) Me(ctx context.Context) (Identity, error) {
	var out wireUser
	if err := c.call(ctx, "getMe", nil, &out, requestTimeout); err != nil {
		return Identity{}, err
	}
	id := Identity{ID: out.ID, Username: out.Username, Name: strings.TrimSpace(out.FirstName + " " + out.LastName)}
	c.mu.Lock()
	c.self = id
	c.mu.Unlock()
	return id, nil
}

func (c *Client) me() Identity {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.self
}

// deleteWebhook removes a webhook, which would make every long poll fail. The
// token is the installation's own bot, and polling is its configured
// transport; pending updates are kept.
func (c *Client) deleteWebhook(ctx context.Context) error {
	return c.call(ctx, "deleteWebhook", map[string]any{"drop_pending_updates": false}, nil, requestTimeout)
}

// allowedUpdates are the update types the bot asks for. A message edit is
// journalled; a change of the bot's membership is logged.
var allowedUpdates = []string{"message", "edited_message", "my_chat_member"}

// getUpdates long-polls for updates from offset on, waiting up to wait
// seconds for the first one. Calling it with an offset confirms every update
// before it, which Telegram then never delivers again.
func (c *Client) getUpdates(ctx context.Context, offset int64, wait int) ([]wireUpdate, error) {
	body := map[string]any{"timeout": wait, "allowed_updates": allowedUpdates, "limit": 100}
	if offset != 0 {
		body["offset"] = offset
	}
	var out []wireUpdate
	if err := c.call(ctx, "getUpdates", body, &out, time.Duration(wait)*time.Second+requestTimeout); err != nil {
		return nil, err
	}
	return out, nil
}

// Thread implements app.ChatPlatform from the journal: the Bot API cannot
// read a thread back.
func (c *Client) Thread(ctx context.Context, rootID string) ([]app.ChatThreadPost, error) {
	if c.journal == nil {
		return nil, errors.New("telegram: no journal to read the thread from")
	}
	return c.journal.ChatJournalThread(ctx, Name, rootID)
}

// RecentPosts implements app.ChatPlatform from the journal.
func (c *Client) RecentPosts(ctx context.Context, channelID string, since time.Time, limit int) (
	[]app.ChatThreadPost, error) {

	if c.journal == nil {
		return nil, errors.New("telegram: no journal to read the channel from")
	}
	return c.journal.ChatJournalRoots(ctx, Name, channelID, since, limit)
}

// ChannelInfo implements app.ChatPlatform.
func (c *Client) ChannelInfo(ctx context.Context, channelID string) (app.ChatChannel, error) {
	chatID, err := strconv.ParseInt(channelID, 10, 64)
	if err != nil {
		return app.ChatChannel{}, app.ErrChatChannelNotFound
	}
	var chat wireChat
	err = c.call(ctx, "getChat", map[string]any{"chat_id": chatID}, &chat, requestTimeout)
	var apiErr *APIError
	if errors.As(err, &apiErr) && (apiErr.code() == http.StatusBadRequest || apiErr.code() == http.StatusForbidden) {
		return app.ChatChannel{}, app.ErrChatChannelNotFound
	}
	if err != nil {
		return app.ChatChannel{}, err
	}
	out := app.ChatChannel{ID: channelID, Name: chat.name()}
	var member struct {
		Status   string `json:"status"`
		IsMember bool   `json:"is_member"`
	}
	if err := c.call(ctx, "getChatMember", map[string]any{"chat_id": chatID, "user_id": c.me().ID},
		&member, requestTimeout); err != nil {
		return app.ChatChannel{}, err
	}
	switch member.Status {
	case "creator", "administrator", "member":
		out.Member = true
	case "restricted":
		out.Member = member.IsMember
	}
	return out, nil
}

// Post implements app.ChatPlatform. The text is rendered as Telegram's HTML;
// should Telegram refuse the markup, the same text is sent without it rather
// than not at all. The post is journalled, so the next read of its thread
// includes it.
func (c *Client) Post(ctx context.Context, p app.ChatPost) (string, error) {
	chatID, err := strconv.ParseInt(p.ChannelID, 10, 64)
	if err != nil {
		return "", fmt.Errorf("telegram: %q is not a chat id", p.ChannelID)
	}
	text := cutUTF16(validUTF8(p.Text), c.maxRunes)
	body := map[string]any{
		"chat_id":    chatID,
		"text":       toHTML(text),
		"parse_mode": "HTML",
		// A result that links a pull request is not the place for a preview
		// of it.
		"link_preview_options": map[string]any{"is_disabled": true},
	}
	thread := ""
	if p.RootID != "" {
		root, err := parseThread(p.RootID)
		if err != nil {
			return "", err
		}
		if root.chat != chatID {
			return "", fmt.Errorf("telegram: thread %s is not in chat %s", p.RootID, p.ChannelID)
		}
		if root.topic {
			body["message_thread_id"] = root.id
		} else {
			body["reply_parameters"] = map[string]any{"message_id": root.id, "allow_sending_without_reply": true}
		}
		thread = p.RootID
	}

	var sent wireMessage
	err = c.call(ctx, "sendMessage", body, &sent, requestTimeout)
	if badRequest(err, "parse entities") {
		body["text"] = text
		delete(body, "parse_mode")
		err = c.call(ctx, "sendMessage", body, &sent, requestTimeout)
	}
	if err != nil {
		return "", err
	}
	id := postID(chatID, sent.MessageID)
	if thread == "" {
		thread = id
	}
	c.remember(ctx, app.ChatJournalPost{
		Platform: Name, MessageID: id, ChannelID: p.ChannelID, ThreadID: thread,
		UserID: strconv.FormatInt(c.me().ID, 10), Username: c.me().Username,
		Text: text, FromSelf: true, FromBot: true, Kind: p.Kind, CreatedAt: sent.time(),
	})
	return id, nil
}

// Edit implements app.ChatPlatform.
func (c *Client) Edit(ctx context.Context, postID string, p app.ChatPost) error {
	ref, err := parseThread(postID)
	if err != nil || ref.topic {
		return fmt.Errorf("telegram: %q is not a message identifier", postID)
	}
	text := cutUTF16(validUTF8(p.Text), c.maxRunes)
	body := map[string]any{
		"chat_id":              ref.chat,
		"message_id":           ref.id,
		"text":                 toHTML(text),
		"parse_mode":           "HTML",
		"link_preview_options": map[string]any{"is_disabled": true},
	}
	err = c.call(ctx, "editMessageText", body, nil, requestTimeout)
	if badRequest(err, "parse entities") {
		body["text"] = text
		delete(body, "parse_mode")
		err = c.call(ctx, "editMessageText", body, nil, requestTimeout)
	}
	if badRequest(err, "message is not modified") {
		// The post already says this.
		err = nil
	}
	if err != nil {
		return err
	}
	c.remember(ctx, app.ChatJournalPost{
		Platform: Name, MessageID: postID, ChannelID: p.ChannelID, ThreadID: p.RootID,
		UserID: strconv.FormatInt(c.me().ID, 10), Username: c.me().Username,
		Text: text, FromSelf: true, FromBot: true, Kind: p.Kind, CreatedAt: time.Now(),
	})
	return nil
}

// badRequest reports whether Telegram refused a request saying this.
func badRequest(err error, saying string) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.code() == http.StatusBadRequest &&
		strings.Contains(strings.ToLower(apiErr.Description), saying)
}

// remember journals a post of the bot's own. A post that was sent and not
// journalled is still sent: the thread read misses it, and reporting the post
// as failed would only post it twice.
func (c *Client) remember(ctx context.Context, p app.ChatJournalPost) {
	if c.journal == nil {
		return
	}
	if err := c.journal.RecordChatPost(context.WithoutCancel(ctx), p); err != nil {
		c.log.Warn("could not journal the bot's own post", "message", p.MessageID, "error", err)
	}
}

// reactions maps the rules' reaction names to the emoji Telegram lets a bot
// set. Telegram accepts only a fixed list.
var reactions = map[string]string{"eyes": "👀"}

// React implements app.ChatPlatform.
func (c *Client) React(ctx context.Context, postID, emoji string) error {
	ref, err := parseThread(postID)
	if err != nil || ref.topic {
		return fmt.Errorf("telegram: %q is not a message identifier", postID)
	}
	e, ok := reactions[emoji]
	if !ok {
		return fmt.Errorf("telegram: no Telegram reaction for %q", emoji)
	}
	return c.call(ctx, "setMessageReaction", map[string]any{
		"chat_id": ref.chat, "message_id": ref.id,
		"reaction": []map[string]string{{"type": "emoji", "emoji": e}},
	}, nil, requestTimeout)
}

// Download implements app.ChatPlatform: getFile names the file's path, and
// the path is fetched with the token in the URL, from the configured Bot API
// host only.
func (c *Client) Download(ctx context.Context, f app.ChatFile, limit int64) ([]byte, error) {
	if f.ID == "" {
		return nil, &app.ChatFileError{Reason: "Telegram did not name the file"}
	}
	if f.SizeBytes > maxDownloadBytes {
		return nil, &app.ChatFileError{Reason: "Telegram lets a bot download files of at most 20 MB"}
	}
	var file struct {
		FilePath string `json:"file_path"`
	}
	err := c.call(ctx, "getFile", map[string]any{"file_id": f.ID}, &file, requestTimeout)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.code() == http.StatusBadRequest {
		if strings.Contains(strings.ToLower(apiErr.Description), "too big") {
			return nil, &app.ChatFileError{Reason: "Telegram lets a bot download files of at most 20 MB"}
		}
		return nil, &app.ChatFileError{Reason: "Telegram no longer has it"}
	}
	if err != nil {
		return nil, err
	}
	if file.FilePath == "" || strings.Contains(file.FilePath, "..") {
		return nil, &app.ChatFileError{Reason: "Telegram did not name a path for it"}
	}

	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	u := *c.base
	u.Path += "/file/bot" + c.token + "/" + strings.TrimPrefix(file.FilePath, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("telegram: download: the request could not be built")
	}
	h := *c.http
	h.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("redirected") }
	resp, err := h.Do(req)
	if err != nil {
		return nil, fmt.Errorf("telegram: download: %w", scrubURLError(err))
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, &app.ChatFileError{Reason: "Telegram no longer has it"}
	case resp.StatusCode >= 300:
		return nil, &APIError{Method: "file", Status: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("telegram: read a download: %w", scrubURLError(err))
	}
	return body, nil
}

// call makes one Bot API request with a JSON body. Errors name the method and
// Telegram's answer, never the URL.
func (c *Client) call(ctx context.Context, method string, body, out any, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	raw := []byte("{}")
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return fmt.Errorf("telegram: encode %s: %w", method, err)
		}
	}
	u := *c.base
	u.Path += "/bot" + c.token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("telegram: %s: the request could not be built", method)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("telegram: %s: %w", method, scrubURLError(err))
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("telegram: read %s: %w", method, scrubURLError(err))
	}

	var envelope struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(answer, &envelope); err != nil || (!envelope.OK && resp.StatusCode < 300) {
		if resp.StatusCode >= 300 {
			return &APIError{Method: method, Status: resp.StatusCode}
		}
		return fmt.Errorf("telegram: decode %s: the answer is not a Bot API response", method)
	}
	if !envelope.OK || resp.StatusCode >= 300 {
		return &APIError{
			Method: method, Status: resp.StatusCode, Code: envelope.ErrorCode,
			Description: envelope.Description,
			RetryAfter:  time.Duration(envelope.Parameters.RetryAfter) * time.Second,
		}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(envelope.Result, out); err != nil {
		return fmt.Errorf("telegram: decode %s: %w", method, err)
	}
	return nil
}

// scrubURLError drops the URL from a transport error: every Bot API URL
// carries the token.
func scrubURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// postID is the identifier the rules know a message by.
func postID(chat, message int64) string {
	return strconv.FormatInt(chat, 10) + ":" + strconv.FormatInt(message, 10)
}

// topicID is the identifier the rules know a forum topic's thread by.
func topicID(chat, thread int64) string {
	return strconv.FormatInt(chat, 10) + ":t" + strconv.FormatInt(thread, 10)
}

// threadRef is an identifier postID or topicID made, taken apart.
type threadRef struct {
	chat  int64
	id    int64
	topic bool
}

func parseThread(s string) (threadRef, error) {
	chat, rest, ok := strings.Cut(s, ":")
	if !ok {
		return threadRef{}, fmt.Errorf("telegram: %q is not a chat:message identifier", s)
	}
	var ref threadRef
	if strings.HasPrefix(rest, "t") {
		ref.topic, rest = true, rest[1:]
	}
	var err1, err2 error
	ref.chat, err1 = strconv.ParseInt(chat, 10, 64)
	ref.id, err2 = strconv.ParseInt(rest, 10, 64)
	if err1 != nil || err2 != nil || ref.id <= 0 {
		return threadRef{}, fmt.Errorf("telegram: %q is not a chat:message identifier", s)
	}
	return ref, nil
}
