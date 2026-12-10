package app

import (
	"context"
	"errors"
	"time"

	"github.com/automagicops/haliphron/backend/store"
)

// The chat journal, for a platform whose API cannot read a chat's history.
//
// Telegram's Bot API delivers each message once and has no call that reads
// one back, while the rules read the thread of every message they act on. Its
// adapter records what it is shown — each message from an allowed chat, each
// edit, each post of its own — and reads threads from the record. Which chats
// are recorded is the rules' to say (Chat.Allows); what a message is, is the
// adapter's.
//
// A journalled text is what a person wrote. It is never logged here, and it
// reaches a prompt only the way a thread read from Mattermost or Slack does.

// ChatJournalRetention is how long a journalled message is kept. A thread
// older than this is quoted without its beginning: long past any thread
// window, and long enough for a person to come back to last week's thread.
const ChatJournalRetention = 14 * 24 * time.Hour

// chatJournalThreadPosts bounds a thread read from the journal. The prompt
// quotes at most a few tens of kilobytes of a thread, from its end.
const chatJournalThreadPosts = 500

// ChatJournalPost is one journalled message.
type ChatJournalPost = store.ChatJournalPost

// ChatJournalFile is a file a journalled message carried.
type ChatJournalFile = store.ChatJournalFile

// RecordChatPost writes a message into the journal; a message recorded before
// takes the new text and keeps its thread.
func (s *Service) RecordChatPost(ctx context.Context, p ChatJournalPost) error {
	return s.store.RecordChatPost(ctx, p)
}

// ChatJournalThreadOf is the thread a journalled message belongs to. ok is
// false when the journal does not have the message.
func (s *Service) ChatJournalThreadOf(ctx context.Context, platform, messageID string) (string, bool, error) {
	thread, err := s.store.ChatJournalThreadOf(ctx, platform, messageID)
	if errors.Is(err, store.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return thread, true, nil
}

// ChatJournalThread returns a thread as the rules read one, oldest first.
func (s *Service) ChatJournalThread(ctx context.Context, platform, threadID string) ([]ChatThreadPost, error) {
	rows, err := s.store.ChatJournalThread(ctx, platform, threadID, chatJournalThreadPosts)
	if err != nil {
		return nil, err
	}
	return journalPosts(rows), nil
}

// ChatJournalRoots returns a channel's thread-starting messages at or after
// since, oldest first, at most limit.
func (s *Service) ChatJournalRoots(ctx context.Context, platform, channelID string, since time.Time,
	limit int) ([]ChatThreadPost, error) {

	rows, err := s.store.ChatJournalRoots(ctx, platform, channelID, since, limit)
	if err != nil {
		return nil, err
	}
	return journalPosts(rows), nil
}

// PruneChatJournal deletes a platform's messages older than the retention.
func (s *Service) PruneChatJournal(ctx context.Context, platform string) (int64, error) {
	return s.store.PruneChatJournal(ctx, platform, time.Now().Add(-ChatJournalRetention))
}

func journalPosts(rows []store.ChatJournalPost) []ChatThreadPost {
	out := make([]ChatThreadPost, 0, len(rows))
	for _, r := range rows {
		p := ChatThreadPost{
			ID:        r.MessageID,
			UserID:    r.UserID,
			Username:  r.Username,
			Text:      r.Text,
			CreatedAt: r.CreatedAt,
			FromSelf:  r.FromSelf,
			FromBot:   r.FromBot || r.FromSelf,
			System:    r.System,
		}
		if r.ThreadID != r.MessageID {
			p.RootID = r.ThreadID
		}
		// Only this process's own posts are believed about what they are.
		if r.FromSelf {
			p.Kind = r.Kind
		}
		for _, f := range r.Files {
			p.Files = append(p.Files, ChatFile{ID: f.ID, Name: f.Name, MediaType: f.MediaType, SizeBytes: f.SizeBytes})
		}
		out = append(out, p)
	}
	return out
}

// chatPollerKeys are the advisory locks that make one replica a platform's
// poller. Chosen once; they must not collide with the store's own.
var chatPollerKeys = map[string]int64{
	ChatPlatformTelegram: 5093716284401937221,
}

// ChatPollerLock is the right to be a platform's one consumer of updates.
type ChatPollerLock interface {
	// Alive reports an error once the right has been lost.
	Alive(ctx context.Context) error
	// Release gives the right up.
	Release()
}

// HoldChatPoller makes this replica the platform's poller, if no other is.
// ok is false, with no error, when another replica holds it.
//
// A platform that hands its updates to one consumer at a time needs one
// replica to ask for them. Nothing depends on there being exactly one: a
// message delivered to two is claimed once. Two would only make the platform
// refuse one of them, over and over.
func (s *Service) HoldChatPoller(ctx context.Context, platform string) (ChatPollerLock, bool, error) {
	key, known := chatPollerKeys[platform]
	if !known {
		return nil, false, errors.New("app: " + platform + " has no poller")
	}
	l, ok, err := s.store.TryHoldSessionLock(ctx, key)
	if err != nil || !ok {
		return nil, ok, err
	}
	return l, true, nil
}
