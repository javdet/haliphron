package telegram

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/store"
)

// The bot's lifecycle, driven by its configuration.
//
// As with the other platforms, each replica polls the configuration's version
// and, when it moves, stops the running bot — poller, reply loop and all — and
// starts it again from what is stored now. Every replica runs the reply loop;
// the poller inside decides by the store's lock whether this replica is the
// one asking Telegram for updates.

// DefaultPollInterval is how often a replica looks for a changed configuration.
const DefaultPollInterval = 15 * time.Second

// Supervisor runs the Telegram bot as its configuration says.
type Supervisor struct {
	svc  *app.Service
	log  *slog.Logger
	http *http.Client
	poll time.Duration

	// standby and pollSeconds are passed to the poller; zero keeps its own.
	standby     time.Duration
	pollSeconds int

	current atomic.Pointer[running]
}

type running struct {
	chat   *app.Chat
	poller *Poller
	stop   context.CancelFunc
	done   sync.WaitGroup
}

// NewSupervisor returns a supervisor over the use cases. httpClient may be nil.
func NewSupervisor(svc *app.Service, log *slog.Logger, httpClient *http.Client) *Supervisor {
	return &Supervisor{
		svc:         svc,
		log:         log.With("platform", Name),
		http:        httpClient,
		poll:        DefaultPollInterval,
		pollSeconds: -1,
	}
}

// WithPollInterval changes how often the configuration is checked, for tests.
func (s *Supervisor) WithPollInterval(d time.Duration) *Supervisor {
	if d > 0 {
		s.poll = d
	}
	return s
}

// WithPollerTimings shortens the poller's waits, for tests.
func (s *Supervisor) WithPollerTimings(standby time.Duration, pollSeconds int) *Supervisor {
	s.standby, s.pollSeconds = standby, pollSeconds
	return s
}

// Poller is the running poller, nil when the bot is not running. For tests.
func (s *Supervisor) Poller() *Poller {
	if rt := s.current.Load(); rt != nil {
		return rt.poller
	}
	return nil
}

// Run keeps the bot in step with its configuration until the context ends,
// and returns once everything it started has stopped.
func (s *Supervisor) Run(ctx context.Context) {
	defer s.stop()

	var (
		version time.Time
		known   bool
	)
	ticker := time.NewTicker(s.poll)
	defer ticker.Stop()
	for {
		v, err := s.svc.ChatIntegrationVersion(ctx, Name)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				s.log.Warn("could not read the Telegram configuration's version", "error", err)
			}
		case !known || !v.Equal(version):
			if s.reload(ctx) {
				version, known = v, true
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Supervisor) reload(ctx context.Context) bool {
	cfg, enabled, err := s.svc.ResolveChatIntegration(ctx, Name)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Error("could not read the Telegram configuration; the bot is left as it was", "error", err)
		}
		return false
	}
	s.stop()
	if !enabled {
		s.log.Info("the Telegram bot is not enabled")
		return true
	}
	if err := s.start(ctx, cfg); err != nil {
		s.log.Error("the Telegram bot could not be started", "error", err)
	}
	return true
}

func (s *Supervisor) start(ctx context.Context, cfg app.ResolvedChatIntegration) error {
	if len(cfg.AllowedChats) == 0 {
		// Validated at save; refused here too, because the list is the only
		// thing between the bot and everyone on Telegram.
		return errors.New("telegram: no allowed chats are configured")
	}
	var base *url.URL
	if cfg.URL != "" {
		parsed, err := url.Parse(cfg.URL)
		if err != nil {
			return err
		}
		base = parsed
	}
	client := NewClient(Config{
		BaseURL:      base,
		Token:        cfg.BotToken,
		HTTP:         s.http,
		MaxPostRunes: cfg.MaxPostRunes,
		Journal:      s.svc,
		Log:          s.log,
	})
	chat := s.svc.NewChat(client, app.ChatConfig{
		Role:           cfg.Role,
		RepoURL:        cfg.RepoURL,
		BaseBranch:     cfg.BaseBranch,
		MaxThreadBytes: cfg.MaxThreadBytes,
		ThreadWindow:   time.Duration(cfg.ThreadWindowMinutes) * time.Minute,
		AllowedChats:   cfg.AllowedChats,
	})
	if err := chat.CheckRole(ctx); errors.Is(err, store.ErrNotFound) {
		s.log.Warn("the Telegram bot's role does not exist; every request is refused until it is created",
			"role", cfg.Role)
	} else if err != nil {
		s.log.Warn("could not check the Telegram bot's role", "role", cfg.Role, "error", err)
	}
	// The bot needs to know who it is before the reply loop posts: its own
	// posts are journalled under its identity. The poller reads it again.
	if _, err := client.Me(ctx); err != nil {
		s.log.Warn("could not read the Telegram bot's identity; retrying in the poller", "error", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	poller := NewPoller(client, chat, s.svc, s.svc, s.log).WithTimings(s.standby, s.pollSeconds)
	rt := &running{chat: chat, poller: poller, stop: cancel}
	rt.done.Add(2)
	go func() { defer rt.done.Done(); poller.Run(runCtx) }()
	go func() { defer rt.done.Done(); chat.RunReplier(runCtx, 5*time.Second) }()

	s.current.Store(rt)
	s.svc.RegisterChat(chat)
	api := cfg.URL
	if api == "" {
		api = DefaultAPIURL
	}
	s.log.Info("the Telegram bot is running", "api", api, "role", cfg.Role,
		"allowed_chats", len(cfg.AllowedChats), "configured_by", cfg.UpdatedBy)
	return nil
}

// stop ends the running bot, if any, and waits for it.
func (s *Supervisor) stop() {
	rt := s.current.Swap(nil)
	if rt == nil {
		return
	}
	s.svc.UnregisterChat(rt.chat)
	rt.stop()
	rt.done.Wait()
}
