// Command haliphron-backend is the control plane: the REST API, the MCP
// server, the Cluster API and the expiry scanners, in one binary.
//
// They are one process because they are one set of use cases over one
// database. The listeners are separate ports rather than paths, because their
// authentication models and their reasons to be reachable differ: the Cluster
// API need not be exposed outward when the clusters sit inside the perimeter,
// and MCP may have to be exposed when REST does not.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
	// The scheduler resolves IANA timezones. Embedded so a fire's local time
	// does not depend on whether the runtime image ships zoneinfo.
	_ "time/tzdata"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/artifacts"
	"github.com/automagicops/haliphron/backend/clusterapi"
	"github.com/automagicops/haliphron/backend/config"
	"github.com/automagicops/haliphron/backend/mattermost"
	"github.com/automagicops/haliphron/backend/mcp"
	"github.com/automagicops/haliphron/backend/metrics"
	"github.com/automagicops/haliphron/backend/restapi"
	"github.com/automagicops/haliphron/backend/slack"
	"github.com/automagicops/haliphron/backend/store"
	"github.com/automagicops/haliphron/backend/telegram"
	"github.com/automagicops/haliphron/backend/version"
)

// openArtifacts builds whichever half of the ArtifactStore port this
// installation runs.
//
// The default needs no credentials and no external service, which is the point:
// `helm install` with nothing set produces a control plane that can run an
// agent end to end. Choosing object-store mode is a deliberate act, and the
// configuration refuses the halfway state — that mode without a bucket — at
// startup rather than as a run that works for an hour and cannot upload.
func openArtifacts(cfg config.Config, log *slog.Logger) (artifacts.Store, error) {
	if cfg.Artifacts.Mode == runv1.ArtifactModeObjectStore {
		store, err := artifacts.NewS3(cfg.Artifacts.S3)
		if err != nil {
			return nil, err
		}
		log.Info("artifacts: object-store mode",
			"bucket", store.Bucket(), "endpoint", store.Endpoint())
		return store, nil
	}

	store, err := artifacts.NewDisk(artifacts.DiskConfig{Root: cfg.Artifacts.VolumePath})
	if err != nil {
		return nil, err
	}
	log.Info("artifacts: relay mode; results are written to this volume",
		"path", store.Root())
	return store, nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "haliphron-backend: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := newLogger(cfg)
	log.Info("starting", "version", version.Version, "mode", cfg.Mode)

	// The signal context is taken before anything is opened, so a shutdown
	// during a slow migration is a shutdown rather than a kill.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer db.Close()

	if len(cfg.KEK) > 0 {
		if err := db.SetKEK(cfg.KEKID, cfg.KEK); err != nil {
			return err
		}
	} else {
		// Said once, at startup, rather than discovered when the first managed
		// secret is written.
		log.Warn("no key encryption key is configured; managed secrets are unavailable")
	}

	if cfg.Migrate {
		// Every replica calls this. The advisory lock inside makes a rollout
		// wait for its schema instead of starting against half of one.
		start := time.Now()
		if err := db.Migrate(ctx); err != nil {
			return err
		}
		log.Info("schema applied", "took", time.Since(start))
	}

	// The first admin credential, if a chart handed one over.
	//
	// It has to be installed from outside the API, because every endpoint of
	// the API needs a bearer token and the endpoint that issues tokens is
	// itself admin-scoped. This runs after the migration for the obvious
	// reason and on every replica for the same reason the migration does: it
	// is idempotent, and the alternative is a rollout whose outcome depends on
	// which pod came up first.
	if cfg.BootstrapToken != "" {
		outcome, err := db.EnsureBootstrapToken(ctx, cfg.BootstrapToken, cfg.BootstrapTokenTTL)
		if err != nil {
			return err
		}
		switch outcome {
		case store.BootstrapCreated:
			// Warn rather than Info: this is an admin credential that anyone
			// who can read Secrets in the namespace can read, and the line
			// that says so is the one that gets it replaced.
			log.Warn("a bootstrap admin token was installed; it grants admin over this control plane — "+
				"sign in with it, mint a token of your own, and revoke it",
				"name", store.BootstrapTokenName, "expires_in", cfg.BootstrapTokenTTL)
		case store.BootstrapPresent:
			log.Info("the bootstrap admin token is in place", "name", store.BootstrapTokenName)
		case store.BootstrapSpent:
			// Said, and not undone. Reinstating a revoked credential on every
			// restart would be a back door that reopens on a node drain.
			log.Info("the bootstrap admin token has been revoked or has expired and was left alone; "+
				"change it in the Secret to install a new one",
				"name", store.BootstrapTokenName)
		}
	}

	objects, err := openArtifacts(cfg, log)
	if err != nil {
		return err
	}

	service := app.New(app.Options{
		Store:     db,
		Artifacts: objects,
		Git:       app.StoredGitToken{Store: db, Name: cfg.Limits.GitTokenSecret},
		GitHubApp: cfg.GitHubApp,
		Logger:    log,
		Timings:   cfg.Timings,
		Versions:  cfg.Versions,
		Defaults:  cfg.Defaults,
		Limits:    cfg.Limits,
	})

	// The chat bot's configuration: the environment's when it names a server,
	// the stored one otherwise. Recorded before any listener starts, so the UI
	// never shows the stored row while the environment is what runs.
	if cfg.Mattermost.Enabled() {
		service.UseEnvironmentChat(app.ResolvedChatIntegration{
			ChatIntegration: store.ChatIntegration{
				Platform:            mattermost.Name,
				Enabled:             true,
				Transport:           cfg.Mattermost.Transport,
				URL:                 cfg.Mattermost.URL,
				Role:                cfg.Mattermost.Role,
				RepoURL:             cfg.Mattermost.RepoURL,
				BaseBranch:          cfg.Mattermost.BaseBranch,
				MaxPostRunes:        cfg.Mattermost.MaxPostRunes,
				MaxThreadBytes:      cfg.Mattermost.MaxThreadBytes,
				ThreadWindowMinutes: cfg.Mattermost.ThreadWindowMinutes,
			},
			BotToken:      cfg.Mattermost.Token,
			WebhookTokens: cfg.Mattermost.WebhookTokens,
		})
	}
	if cfg.Slack.Enabled() {
		service.UseEnvironmentChat(app.ResolvedChatIntegration{
			ChatIntegration: store.ChatIntegration{
				Platform:            slack.Name,
				Enabled:             true,
				Transport:           store.ChatTransportWebSocket,
				URL:                 cfg.Slack.APIURL,
				Role:                cfg.Slack.Role,
				RepoURL:             cfg.Slack.RepoURL,
				BaseBranch:          cfg.Slack.BaseBranch,
				MaxPostRunes:        cfg.Slack.MaxPostRunes,
				MaxThreadBytes:      cfg.Slack.MaxThreadBytes,
				ThreadWindowMinutes: cfg.Slack.ThreadWindowMinutes,
			},
			BotToken: cfg.Slack.BotToken,
			AppToken: cfg.Slack.AppToken,
		})
	}
	if cfg.Telegram.Enabled() {
		service.UseEnvironmentChat(app.ResolvedChatIntegration{
			ChatIntegration: cfg.Telegram.Integration(),
			BotToken:        cfg.Telegram.BotToken,
		})
	}

	var wg sync.WaitGroup
	serve := func(name, addr string, handler http.Handler) {
		server := &http.Server{
			Addr:    addr,
			Handler: handler,
			// The long poll runs for up to maxWaitSeconds, so a read timeout
			// shorter than it would cut every idle cluster's poll and look
			// like network instability from inside the cluster.
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
		wg.Add(2)
		go func() {
			defer wg.Done()
			log.Info("listening", "listener", name, "addr", addr)
			if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("listener failed", "listener", name, "addr", addr, "error", err)
				stop()
			}
		}()
		go func() {
			defer wg.Done()
			<-ctx.Done()
			// A grace period longer than one long poll, so a rollout does not
			// hand every cluster a dropped connection on the way out.
			shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 40*time.Second)
			defer cancel()
			if err := server.Shutdown(shutdown); err != nil {
				log.Error("listener did not shut down cleanly", "listener", name, "error", err)
			}
		}()
	}

	// The audit log's months ahead, made before any listener serves: every
	// mode appends audit records, inside the transaction of what they record.
	// A failure is logged and not fatal.
	service.PrepareAuditLog(ctx)

	// The chat bot runs beside the public API: it is another way in for a
	// person, and it belongs with the listener a person reaches rather than
	// with the Cluster API, which may face remote clusters and has no reason
	// to reach a chat server. Every API replica runs it; the claim in the
	// store makes that one run per message. Its webhook is served on the
	// public listener, because that is the one a chat server can reach.
	//
	// The Slack and Telegram bots need nothing served: Socket Mode and the
	// long poll are connections the backend opens, and neither calls in.
	// Telegram hands its updates to one consumer, so one API replica at a
	// time polls; every replica runs its reply loop.
	var (
		bot         *mattermost.Supervisor
		slackBot    *slack.Supervisor
		telegramBot *telegram.Supervisor
	)
	if cfg.Mode.Serves(config.ModeAPI) {
		bot = mattermost.NewSupervisor(service, log, nil)
		slackBot = slack.NewSupervisor(service, log, nil)
		telegramBot = telegram.NewSupervisor(service, log, nil)
		serve("public", cfg.PublicAddr, restapi.New(service, log).
			Mount("POST "+restapi.BasePath+"/integrations/mattermost/webhook", bot).
			Handler())
	} else {
		if cfg.Mattermost.Enabled() {
			log.Warn("the Mattermost bot is configured but this process does not serve the public API; "+
				"it is not started here", "mode", cfg.Mode)
		}
		if cfg.Slack.Enabled() {
			log.Warn("the Slack bot is configured but this process does not serve the public API; "+
				"it is not started here", "mode", cfg.Mode)
		}
		if cfg.Telegram.Enabled() {
			log.Warn("the Telegram bot is configured but this process does not serve the public API; "+
				"it is not started here", "mode", cfg.Mode)
		}
	}
	if cfg.Mode.Serves(config.ModeMCP) {
		// The note partitions this listener's put_note will write into, made
		// before it serves. A failure is logged and not fatal: a write that
		// meets a missing partition creates it.
		service.PrepareNotes(ctx)
		serve("mcp", cfg.MCPAddr, mcp.New(service, log).Handler())
	}
	if cfg.Mode.Serves(config.ModeCluster) {
		serve("cluster-api", cfg.ClusterAddr, clusterapi.New(service, log).Handler())
	}
	serve("health", cfg.MetricsAddr, healthHandler(db, metrics.Handler(service, log)))

	// The scanners run wherever the Cluster API does: they are the other half
	// of the same deadlines. In a split deployment the api and mcp processes do
	// not sweep, so two replicas do not both expire the same lease — which
	// would be harmless, since both statements are idempotent, but doubles the
	// scan for nothing.
	//
	// The scheduler is the one loop here whose duplicate would not be harmless
	// by idempotence alone — two replicas firing one slot would be two runs —
	// and it is safe for a different reason: each fire is fenced on the
	// schedule's next_run_at inside the transaction that inserts its run, so
	// the replica that loses has its run rolled back.
	if cfg.Mode.Serves(config.ModeCluster) {
		wg.Add(9)
		go func() { defer wg.Done(); service.RunSweeper(ctx, cfg.SweepInterval) }()
		go func() { defer wg.Done(); service.RunGitTokenRevoker(ctx, 30*time.Second) }()
		go func() { defer wg.Done(); service.RunScheduler(ctx, cfg.ScheduleInterval) }()
		go func() { defer wg.Done(); service.RunReaper(ctx, cfg.ReapInterval) }()
		// Retention for runs: failed runs after the age set in the UI, three
		// days unless changed, and every run after HALIPHRON_RUN_RETENTION;
		// then ended per-run tokens, two weeks unless changed in the UI.
		go func() { defer wg.Done(); service.ReapRuns(ctx, cfg.ReapInterval) }()
		// Run notes: create the day partitions ahead of need and drop the
		// expired ones whole, which is what gives their space back. Every
		// replica may run it; each create and drop is serialised in the store.
		go func() { defer wg.Done(); service.RunNoteMaintenance(ctx, cfg.ReapInterval) }()
		// The audit log: create its months ahead of need, and drop the months
		// older than HALIPHRON_AUDIT_RETENTION whole, if it is set.
		go func() { defer wg.Done(); service.RunAuditMaintenance(ctx, cfg.ReapInterval) }()
		// Run analytics: copy ended runs, count ended attempts, drop old weeks.
		go func() { defer wg.Done(); service.RunAnalytics(ctx, cfg.ReapInterval) }()
		// Retention for the artifact volume. A no-op in object-store mode,
		// where the chart generated lifecycle rules and the store applies them
		// itself.
		go func() {
			defer wg.Done()
			service.ReapArtifacts(ctx, cfg.ReapInterval, app.Retention{
				Logs:    cfg.Artifacts.RetainLogs,
				Results: cfg.Artifacts.RetainResults,
				Other:   cfg.Artifacts.RetainOther,
			})
		}()
	}

	if bot != nil {
		// The default roles are seeded where the bot runs, because the bot is
		// what needs one: a stored integration defaults to the classificator.
		if created, err := service.EnsureDefaultRoles(ctx); err != nil {
			log.Error("could not seed the default roles", "error", err)
		} else if len(created) > 0 {
			log.Info("seeded default roles", "roles", created)
		}
		wg.Add(3)
		go func() { defer wg.Done(); bot.Run(ctx) }()
		go func() { defer wg.Done(); slackBot.Run(ctx) }()
		go func() { defer wg.Done(); telegramBot.Run(ctx) }()
	}

	<-ctx.Done()
	log.Info("shutting down")
	wg.Wait()
	return nil
}

// healthHandler answers the two probes, and serves /metrics beside them.
//
// They are deliberately different: liveness says the process is running, and
// readiness says it can serve, which here means the database answers. A
// liveness probe that checks the database restarts every replica during a
// failover, turning a database blip into an outage.
//
// /metrics is here rather than on a listener of its own because this is the one
// listener every mode runs, and the port the chart's ServiceMonitor scrapes.
func healthHandler(db *store.Store, metricsHandler http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", metricsHandler)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := db.DB().PingContext(ctx); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("database unreachable\n"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready\n"))
	})
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "%s\n", version.Version)
	})
	return mux
}

func newLogger(cfg config.Config) *slog.Logger {
	level := slog.LevelInfo
	switch cfg.LogLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.LogFormat == "text" {
		return slog.New(slog.NewTextHandler(os.Stderr, opts))
	}
	// JSON by default: these lines are read by a log pipeline far more often
	// than by a person, and a request id that is a field is greppable where one
	// inside a sentence is not.
	return slog.New(slog.NewJSONHandler(os.Stderr, opts))
}
