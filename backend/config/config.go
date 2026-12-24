// Package config is the backend's configuration: what a deployment states and
// what the code refuses to guess.
//
// Everything here comes from the environment, because the chart's values become
// environment variables and a second configuration format would be a second
// place for an operator to look. Two rules shape what is in it: an operational
// parameter the clusters must agree on lives here and is handed out at
// registration, and a credential is a reference to a secret rather than a
// literal wherever the platform can manage one.
package config

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/artifacts"
	"github.com/automagicops/haliphron/backend/githubapp"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// Config is the whole of it.
type Config struct {
	Mode Mode

	PublicAddr  string
	MCPAddr     string
	ClusterAddr string
	MetricsAddr string

	Database store.Config
	// Artifacts is which half of the ArtifactStore port this installation runs
	// and what it needs.
	Artifacts ArtifactConfig

	// KEKID and KEK wrap the per-secret data keys. The key never enters the
	// database, which is the entire property: a dump is not a credential leak.
	KEKID string
	KEK   []byte

	// GitHubApp is a GitHub App given in the deployment rather than stored
	// through the API: HALIPHRON_GITHUB_APP_ID and the private key in
	// HALIPHRON_GITHUB_APP_PRIVATE_KEY_FILE (or _KEY), for an installation
	// that puts the key in place with a Vault agent or External Secrets. Nil
	// when no App id is set. When set it wins over a stored App, and the
	// stored one is not read.
	GitHubApp *githubapp.Config

	// BootstrapToken is the admin credential an installation starts with, and
	// the answer to a chicken-and-egg the API cannot solve on its own: every
	// endpoint needs a bearer token, and the endpoint that issues one is
	// itself admin-scoped. The chart generates it into a Secret and mounts it,
	// the process writes it to the token store at startup, and an operator
	// pastes it into the UI once and then mints a token of their own.
	//
	// Empty means the installation already has a token. Nothing is written and
	// nothing is said.
	BootstrapToken string
	// BootstrapTokenTTL puts a clock on it. Zero means it does not expire,
	// because an expiry nobody noticed is an installation nobody can log into;
	// ending the credential is a revocation, which is an act rather than a
	// date.
	BootstrapTokenTTL time.Duration

	Timings  clusterv1.Timings
	Versions clusterv1.VersionRange
	Defaults run.Defaults
	Limits   app.Limits

	SweepInterval time.Duration
	ReapInterval  time.Duration
	// ScheduleInterval is how often due schedules are looked for, and so how
	// late a fire may be.
	ScheduleInterval time.Duration

	LogLevel  string
	LogFormat string

	// Migrate applies the schema at startup. On by default, because every
	// replica calling it is safe — the advisory lock makes it so — and an
	// operator who wants to apply migrations by hand can say so.
	Migrate bool

	// Mattermost is the chat bot. Off unless a server is named.
	Mattermost MattermostConfig
	// Slack is the Slack bot. Off unless switched on.
	Slack SlackConfig
	// Telegram is the Telegram bot. Off unless switched on.
	Telegram TelegramConfig
}

// TelegramConfig is the installation's Telegram bot: one bot from @BotFather,
// long-polled by one API replica at a time, whose mentions in the allowed
// chats become runs under one role.
type TelegramConfig struct {
	On bool
	// APIURL is the Bot API's address; empty is api.telegram.org.
	APIURL string
	// BotToken is read from a file in a deployment. It is part of every Bot
	// API URL, so it is never logged.
	BotToken string
	// AllowedChats are the chat ids the bot serves. Required: anyone on
	// Telegram can message a bot.
	AllowedChats []string
	Role         string
	RepoURL      string
	BaseBranch   string

	MaxPostRunes        int
	MaxThreadBytes      int
	ThreadWindowMinutes int
}

// Enabled reports whether the bot is configured.
func (t TelegramConfig) Enabled() bool { return t.On }

// LogValue keeps the token out of any log line the configuration ends up in.
func (t TelegramConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Bool("enabled", t.On),
		slog.String("api_url", t.APIURL),
		slog.String("role", t.Role),
		slog.String("repo", t.RepoURL),
		slog.Int("allowed_chats", len(t.AllowedChats)),
		slog.Bool("bot_token_set", t.BotToken != ""),
	)
}

// Integration is the configuration as the app's rules validate and run it.
func (t TelegramConfig) Integration() store.ChatIntegration {
	return store.ChatIntegration{
		Platform:            app.ChatPlatformTelegram,
		Enabled:             true,
		Transport:           store.ChatTransportPolling,
		URL:                 t.APIURL,
		Role:                t.Role,
		RepoURL:             t.RepoURL,
		BaseBranch:          t.BaseBranch,
		MaxPostRunes:        t.MaxPostRunes,
		MaxThreadBytes:      t.MaxThreadBytes,
		ThreadWindowMinutes: t.ThreadWindowMinutes,
		AllowedChats:        t.AllowedChats,
	}
}

func (t TelegramConfig) validate() error {
	if !t.Enabled() {
		return nil
	}
	if err := app.ValidateChatIntegration(t.Integration(), app.ChatCredentials{Bot: t.BotToken != ""}); err != nil {
		var invalid *run.InvalidRequestError
		if errors.As(err, &invalid) {
			return fmt.Errorf("config: the Telegram bot (HALIPHRON_TELEGRAM_*): %s: %s", invalid.Field, invalid.Detail)
		}
		return fmt.Errorf("config: the Telegram bot: %w", err)
	}
	return nil
}

// SlackConfig is the installation's Slack bot: one Slack app in Socket Mode,
// whose mentions and direct messages become runs under one role.
type SlackConfig struct {
	// On turns the bot on. Slack needs no address, so unlike Mattermost
	// nothing else can stand for the switch.
	On bool
	// APIURL is the Web API's address; empty is slack.com.
	APIURL string
	// BotToken (xoxb-) reads threads and posts; AppToken (xapp-) opens the
	// Socket Mode connection. Both are read from files in a deployment.
	BotToken string
	AppToken string
	// Role is the role every run from the bot is admitted under. Anyone who
	// can reach the bot can use it, so it is the access boundary.
	Role       string
	RepoURL    string
	BaseBranch string

	MaxPostRunes   int
	MaxThreadBytes int
	// ThreadWindowMinutes is how long a thread keeps listening without a
	// mention; 0 is never.
	ThreadWindowMinutes int
}

// Enabled reports whether the bot is configured.
func (s SlackConfig) Enabled() bool { return s.On }

// LogValue keeps the tokens out of any log line the configuration ends up in.
func (s SlackConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Bool("enabled", s.On),
		slog.String("api_url", s.APIURL),
		slog.String("role", s.Role),
		slog.String("repo", s.RepoURL),
		slog.Bool("bot_token_set", s.BotToken != ""),
		slog.Bool("app_token_set", s.AppToken != ""),
	)
}

// MattermostConfig is the installation's Mattermost bot: one bot account,
// whose mentions become runs under one role.
type MattermostConfig struct {
	// URL is the server, as a browser opens it. Setting it is what turns the
	// bot on.
	URL string
	// Token is the bot account's access token. Read from a file in a
	// deployment, for the reason the bootstrap token is.
	Token string
	// Role is the role every run from the bot is admitted under. Anyone who
	// can reach the bot can use it, so it is the access boundary.
	Role       string
	RepoURL    string
	BaseBranch string

	MaxPostRunes   int
	MaxThreadBytes int
	// ThreadWindowMinutes is how long a thread keeps listening without a
	// mention; 0 is never.
	ThreadWindowMinutes int

	// Transport is websocket, webhook or both. WebhookTokens are the outgoing
	// webhooks' tokens, read from a file like the bot's own.
	Transport     string
	WebhookTokens []string
}

// Enabled reports whether the bot is configured.
func (m MattermostConfig) Enabled() bool { return m.URL != "" }

// LogValue keeps the token out of any log line the configuration ends up in.
func (m MattermostConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("url", m.URL),
		slog.String("role", m.Role),
		slog.String("repo", m.RepoURL),
		slog.String("transport", m.Transport),
		slog.Bool("token_set", m.Token != ""),
		slog.Int("webhook_tokens", len(m.WebhookTokens)),
	)
}

// ArtifactConfig is which half of the ArtifactStore port runs and what it
// needs.
//
// The default is relay, and the default needs nothing configured: a path with a
// sensible value and no credentials anywhere. That is the whole point of the
// split — an installation should be able to run its first agent without
// standing up MinIO, and a configuration format that makes object storage the
// path of least resistance would undo that on its own.
type ArtifactConfig struct {
	Mode runv1.ArtifactMode

	// VolumePath is the mount point in relay mode, normally a PVC.
	VolumePath string

	// MaxBytesPerRun is handed to controllers in every bundle and enforced
	// there, so the transfer is not paid for twice.
	MaxBytesPerRun int64

	// Retention, by what the object is. Three ages rather than one because the
	// three have different value: a log is worth thirty days, a result is
	// worth half a year, and an artifact is somewhere between.
	//
	// In relay mode the backend's own reaper walks the volume by prefix age.
	// Object-store mode gets ILM or S3 lifecycle rules generated by the chart
	// instead, and these values are what the chart renders them from.
	RetainLogs    time.Duration
	RetainResults time.Duration
	RetainOther   time.Duration

	// S3 is object-store mode only.
	S3 artifacts.S3Config
}

// Mode selects which listeners run.
//
// The default runs all of them in one process. The split exists for the
// deployment where MCP has to be exposed outward while REST stays inside the
// perimeter; it is a configuration decision rather than an architectural one,
// and the same binary serves either way.
type Mode string

const (
	ModeAll     Mode = "all"
	ModeAPI     Mode = "api"
	ModeMCP     Mode = "mcp"
	ModeCluster Mode = "cluster"
)

// Serves reports whether this mode runs a listener.
func (m Mode) Serves(what Mode) bool { return m == ModeAll || m == what }

// Load reads the environment and fills in what a deployment did not state.
func Load() (Config, error) {
	cfg := Config{
		Mode:        Mode(env("HALIPHRON_MODE", string(ModeAll))),
		PublicAddr:  env("HALIPHRON_PUBLIC_ADDR", ":8080"),
		MCPAddr:     env("HALIPHRON_MCP_ADDR", ":8081"),
		ClusterAddr: env("HALIPHRON_CLUSTER_ADDR", ":8082"),
		MetricsAddr: env("HALIPHRON_METRICS_ADDR", ":9090"),

		Database: store.Config{
			DSN:             os.Getenv("HALIPHRON_DSN"),
			MaxOpenConns:    intEnv("HALIPHRON_DB_MAX_CONNS", 16),
			MaxIdleConns:    intEnv("HALIPHRON_DB_IDLE_CONNS", 4),
			ConnMaxLifetime: durationEnv("HALIPHRON_DB_CONN_LIFETIME", time.Hour),
		},

		Artifacts: ArtifactConfig{
			Mode:           runv1.ArtifactMode(env("HALIPHRON_ARTIFACT_MODE", string(runv1.ArtifactModeRelay))),
			VolumePath:     env("HALIPHRON_ARTIFACT_PATH", "/var/lib/haliphron/artifacts"),
			MaxBytesPerRun: int64(intEnv("HALIPHRON_ARTIFACT_MAX_BYTES_PER_RUN", clusterv1.DefaultMaxBytesPerRun)),
			RetainLogs:     durationEnv("HALIPHRON_ARTIFACT_RETAIN_LOGS", 30*24*time.Hour),
			RetainResults:  durationEnv("HALIPHRON_ARTIFACT_RETAIN_RESULTS", 180*24*time.Hour),
			RetainOther:    durationEnv("HALIPHRON_ARTIFACT_RETAIN_ARTIFACTS", 90*24*time.Hour),
			S3: artifacts.S3Config{
				Bucket:       env("HALIPHRON_S3_BUCKET", "haliphron"),
				Region:       env("HALIPHRON_S3_REGION", "us-east-1"),
				Endpoint:     os.Getenv("HALIPHRON_S3_ENDPOINT"),
				AccessKey:    os.Getenv("HALIPHRON_S3_ACCESS_KEY"),
				SecretKey:    os.Getenv("HALIPHRON_S3_SECRET_KEY"),
				SessionToken: os.Getenv("HALIPHRON_S3_SESSION_TOKEN"),
				PathStyle:    boolEnv("HALIPHRON_S3_PATH_STYLE", false),
			},
		},

		KEKID: env("HALIPHRON_KEK_ID", "default"),

		BootstrapTokenTTL: durationEnv("HALIPHRON_BOOTSTRAP_TOKEN_TTL", 0),

		Timings: clusterv1.Timings{
			HeartbeatIntervalSeconds: int32Env("HALIPHRON_HEARTBEAT_INTERVAL_SECONDS",
				clusterv1.DefaultTimings().HeartbeatIntervalSeconds),
			StaleAfterSeconds: int32Env("HALIPHRON_STALE_AFTER_SECONDS",
				clusterv1.DefaultTimings().StaleAfterSeconds),
			LeaseTTLSeconds: int32Env("HALIPHRON_LEASE_TTL_SECONDS",
				clusterv1.DefaultTimings().LeaseTTLSeconds),
			AckTimeoutSeconds: int32Env("HALIPHRON_ACK_TIMEOUT_SECONDS",
				clusterv1.DefaultTimings().AckTimeoutSeconds),
			MaxWaitSeconds: int32Env("HALIPHRON_MAX_WAIT_SECONDS",
				clusterv1.DefaultTimings().MaxWaitSeconds),
			MaxLeasesPerPoll: int32Env("HALIPHRON_MAX_LEASES_PER_POLL",
				clusterv1.DefaultTimings().MaxLeasesPerPoll),
			ArtifactTTLMultiplier: floatEnv("HALIPHRON_ARTIFACT_TTL_MULTIPLIER",
				clusterv1.DefaultTimings().ArtifactTTLMultiplier),
		},
		Versions: clusterv1.VersionRange{
			Min: env("HALIPHRON_MIN_CONTROLLER_VERSION", "0.1.0"),
			Max: env("HALIPHRON_MAX_CONTROLLER_VERSION", "99.0.0"),
		},

		Defaults: run.Defaults{
			Images:                  agentImages(),
			ImagePullPolicy:         env("HALIPHRON_AGENT_IMAGE_PULL_POLICY", "IfNotPresent"),
			Model:                   env("HALIPHRON_DEFAULT_MODEL", "anthropic/claude-opus-5"),
			Agent:                   runv1.AgentType(env("HALIPHRON_DEFAULT_AGENT", string(runv1.AgentClaudeCode))),
			TimeoutSeconds:          int32Env("HALIPHRON_DEFAULT_TIMEOUT_SECONDS", 3600),
			TTLSeconds:              int32Env("HALIPHRON_RUN_TTL_SECONDS", 86400),
			MaxInfraRetries:         int32Env("HALIPHRON_MAX_INFRA_RETRIES", 3),
			OTLPEndpoint:            os.Getenv("HALIPHRON_OTLP_ENDPOINT"),
			LogChunkIntervalSeconds: int32Env("HALIPHRON_LOG_CHUNK_INTERVAL_SECONDS", 5),
			MaxPromptBytes:          intEnv("HALIPHRON_MAX_PROMPT_BYTES", run.MaxPromptBytes),
			MaxDepth:                int16(intEnv("HALIPHRON_MAX_RUN_DEPTH", run.MaxDepth)),
			MaxChildren:             int32(intEnv("HALIPHRON_MAX_RUN_CHILDREN", run.MaxChildren)),
			// The installation's limits on sessions: no role or request goes
			// above them, and admission refuses a run with a session once
			// MaxOpen are open. Bounded in validate.
			Session: run.SessionLimits{
				MaxIdleSeconds: int32Env("HALIPHRON_SESSION_MAX_IDLE_SECONDS", run.DefaultSessionMaxIdleSeconds),
				MaxLifetimeSeconds: int32Env("HALIPHRON_SESSION_MAX_LIFETIME_SECONDS",
					run.DefaultSessionMaxLifetimeSeconds),
				MaxTurns: int32Env("HALIPHRON_SESSION_MAX_TURNS", run.DefaultSessionMaxTurns),
				MaxOpen:  intEnv("HALIPHRON_SESSION_MAX_OPEN", run.DefaultSessionMaxOpen),
			},
		},

		Limits: app.Limits{
			LLMAPIKeySecret:       env("HALIPHRON_LLM_SECRET", "llm-api-key"),
			GitTokenSecret:        env("HALIPHRON_GIT_SECRET", "git-token"),
			MCPEndpoint:           os.Getenv("HALIPHRON_MCP_ENDPOINT"),
			RunTokenTTLMultiplier: floatEnv("HALIPHRON_RUN_TOKEN_TTL_MULTIPLIER", 2),
			IdempotencyTTL:        durationEnv("HALIPHRON_IDEMPOTENCY_TTL", 24*time.Hour),
			MaxArtifactBytesPerRun: int64(intEnv("HALIPHRON_ARTIFACT_MAX_BYTES_PER_RUN",
				clusterv1.DefaultMaxBytesPerRun)),
			MaxAckExpiries: intEnv("HALIPHRON_MAX_ACK_EXPIRIES", clusterv1.DefaultMaxAckExpiries),
			// RunRetention (HALIPHRON_RUN_RETENTION) and AuditRetention
			// (HALIPHRON_AUDIT_RETENTION) are read below, by retentionEnv,
			// because a value that does not parse is an error there.
			// How long a run's notes stay readable by the runs below it,
			// counted from the run's admission. Bounded in validate.
			NoteRetention: durationEnv("HALIPHRON_NOTE_RETENTION", app.DefaultNoteRetention),
			// The files a person attaches to a chat request. Fetched by the
			// controller before it acknowledges, so the per-run total is
			// bounded by the contract's MaxInputBytesPerLease in validate.
			MaxInputFiles:       intEnv("HALIPHRON_INPUT_MAX_FILES", app.DefaultMaxInputFiles),
			MaxInputFileBytes:   int64(intEnv("HALIPHRON_INPUT_MAX_FILE_BYTES", app.DefaultMaxInputFileBytes)),
			MaxInputBytesPerRun: int64(intEnv("HALIPHRON_INPUT_MAX_BYTES_PER_RUN", app.DefaultMaxInputBytesPerRun)),
		},

		SweepInterval:    durationEnv("HALIPHRON_SWEEP_INTERVAL", 5*time.Second),
		ReapInterval:     durationEnv("HALIPHRON_REAP_INTERVAL", time.Hour),
		ScheduleInterval: durationEnv("HALIPHRON_SCHEDULE_INTERVAL", 10*time.Second),

		LogLevel:  env("HALIPHRON_LOG_LEVEL", "info"),
		LogFormat: env("HALIPHRON_LOG_FORMAT", "json"),
		Migrate:   boolEnv("HALIPHRON_MIGRATE", true),

		Mattermost: MattermostConfig{
			URL:            strings.TrimSpace(os.Getenv("HALIPHRON_MATTERMOST_URL")),
			Role:           os.Getenv("HALIPHRON_MATTERMOST_ROLE"),
			RepoURL:        os.Getenv("HALIPHRON_MATTERMOST_REPO"),
			BaseBranch:     os.Getenv("HALIPHRON_MATTERMOST_BASE_BRANCH"),
			MaxPostRunes:   intEnv("HALIPHRON_MATTERMOST_MAX_POST_RUNES", app.DefaultChatPostRunes),
			MaxThreadBytes: intEnv("HALIPHRON_MATTERMOST_MAX_THREAD_BYTES", app.DefaultChatThreadBytes),
			ThreadWindowMinutes: intEnv("HALIPHRON_MATTERMOST_THREAD_WINDOW_MINUTES",
				app.DefaultChatThreadWindowMinutes),
			Transport: env("HALIPHRON_MATTERMOST_TRANSPORT", store.ChatTransportWebSocket),
		},

		Slack: SlackConfig{
			On:             boolEnv("HALIPHRON_SLACK_ENABLED", false),
			APIURL:         strings.TrimRight(strings.TrimSpace(os.Getenv("HALIPHRON_SLACK_API_URL")), "/"),
			Role:           os.Getenv("HALIPHRON_SLACK_ROLE"),
			RepoURL:        os.Getenv("HALIPHRON_SLACK_REPO"),
			BaseBranch:     os.Getenv("HALIPHRON_SLACK_BASE_BRANCH"),
			MaxPostRunes:   intEnv("HALIPHRON_SLACK_MAX_POST_RUNES", app.DefaultSlackPostRunes),
			MaxThreadBytes: intEnv("HALIPHRON_SLACK_MAX_THREAD_BYTES", app.DefaultChatThreadBytes),
			ThreadWindowMinutes: intEnv("HALIPHRON_SLACK_THREAD_WINDOW_MINUTES",
				app.DefaultChatThreadWindowMinutes),
		},

		Telegram: TelegramConfig{
			On:             boolEnv("HALIPHRON_TELEGRAM_ENABLED", false),
			APIURL:         strings.TrimRight(strings.TrimSpace(os.Getenv("HALIPHRON_TELEGRAM_API_URL")), "/"),
			AllowedChats:   app.SplitChatAllowList(os.Getenv("HALIPHRON_TELEGRAM_ALLOWED_CHATS")),
			Role:           os.Getenv("HALIPHRON_TELEGRAM_ROLE"),
			RepoURL:        os.Getenv("HALIPHRON_TELEGRAM_REPO"),
			BaseBranch:     os.Getenv("HALIPHRON_TELEGRAM_BASE_BRANCH"),
			MaxPostRunes:   intEnv("HALIPHRON_TELEGRAM_MAX_POST_RUNES", app.DefaultTelegramPostRunes),
			MaxThreadBytes: intEnv("HALIPHRON_TELEGRAM_MAX_THREAD_BYTES", app.DefaultChatThreadBytes),
			ThreadWindowMinutes: intEnv("HALIPHRON_TELEGRAM_THREAD_WINDOW_MINUTES",
				app.DefaultChatThreadWindowMinutes),
		},
	}

	if raw := os.Getenv("HALIPHRON_TOOL_DENY"); raw != "" {
		// The policy ceiling. A deny here cannot be lifted by a role, which is
		// what makes it a ceiling rather than a default.
		cfg.Defaults.ToolPolicyCeiling = &runv1.ToolPolicy{Deny: splitList(raw)}
	}
	if raw := os.Getenv("HALIPHRON_TOOL_ALLOW"); raw != "" {
		if cfg.Defaults.ToolPolicyCeiling == nil {
			cfg.Defaults.ToolPolicyCeiling = &runv1.ToolPolicy{}
		}
		cfg.Defaults.ToolPolicyCeiling.Allow = splitList(raw)
	}

	if err := loadJSON("HALIPHRON_AGENT_NODE_SELECTOR", &cfg.Defaults.NodeSelector); err != nil {
		return Config{}, err
	}
	if err := loadJSON("HALIPHRON_AGENT_TOLERATIONS", &cfg.Defaults.Tolerations); err != nil {
		return Config{}, err
	}

	kek, err := loadKEK()
	if err != nil {
		return Config{}, err
	}
	cfg.KEK = kek

	// Deletes a run this long after it finished, together with its attempts
	// and its stored objects. Zero keeps runs forever and is the default:
	// history is deleted because somebody chose a number, not because a value
	// was left unset. Failed runs have a shorter age of their own, set from
	// the UI.
	if cfg.Limits.RunRetention, err = retentionEnv("HALIPHRON_RUN_RETENTION"); err != nil {
		return Config{}, err
	}
	// Drops the audit log's month partitions once a whole month is older than
	// this. Zero keeps every record for ever and is the default, for the same
	// reason.
	if cfg.Limits.AuditRetention, err = retentionEnv("HALIPHRON_AUDIT_RETENTION"); err != nil {
		return Config{}, err
	}

	if appID := strings.TrimSpace(os.Getenv("HALIPHRON_GITHUB_APP_ID")); appID != "" {
		key, err := loadSecret("HALIPHRON_GITHUB_APP_PRIVATE_KEY")
		if err != nil {
			return Config{}, err
		}
		app := githubapp.Config{
			AppID: appID, PrivateKey: key,
			Host:           strings.TrimSpace(os.Getenv("HALIPHRON_GITHUB_APP_HOST")),
			AllowWorkflows: boolEnv("HALIPHRON_GITHUB_APP_ALLOW_WORKFLOWS", false),
		}
		if err := app.Validate(); err != nil {
			return Config{}, fmt.Errorf("config: HALIPHRON_GITHUB_APP_*: %w", err)
		}
		if len(kek) == 0 {
			// A minted token is kept, sealed, until it is revoked: without a
			// key every lease of a GitHub repository would fail.
			return Config{}, errors.New("config: a GitHub App needs a key encryption key " +
				"(HALIPHRON_KEK or HALIPHRON_KEK_FILE) to hold the tokens it mints until they are revoked")
		}
		cfg.GitHubApp = &app
	}

	bootstrap, err := loadSecret("HALIPHRON_BOOTSTRAP_TOKEN")
	if err != nil {
		return Config{}, err
	}
	cfg.BootstrapToken = bootstrap

	if cfg.Mattermost.Enabled() {
		token, err := loadSecret("HALIPHRON_MATTERMOST_TOKEN")
		if err != nil {
			return Config{}, err
		}
		cfg.Mattermost.Token = token
		webhook, err := loadSecret("HALIPHRON_MATTERMOST_WEBHOOK_TOKEN")
		if err != nil {
			return Config{}, err
		}
		cfg.Mattermost.WebhookTokens = app.SplitChatWebhookTokens(webhook)
	}
	if cfg.Slack.Enabled() {
		if cfg.Slack.BotToken, err = loadSecret("HALIPHRON_SLACK_BOT_TOKEN"); err != nil {
			return Config{}, err
		}
		if cfg.Slack.AppToken, err = loadSecret("HALIPHRON_SLACK_APP_TOKEN"); err != nil {
			return Config{}, err
		}
	}
	if cfg.Telegram.Enabled() {
		if cfg.Telegram.BotToken, err = loadSecret("HALIPHRON_TELEGRAM_BOT_TOKEN"); err != nil {
			return Config{}, err
		}
	}

	return cfg, cfg.validate()
}

// loadSecret reads a credential from name+"_FILE" or, failing that, from name,
// for the same reason and in the same order as the key encryption key: a
// variable is visible in `kubectl describe pod` and in every crash dump. The
// bootstrap token is an admin credential reachable over the network, and the
// Mattermost token speaks as the bot to everyone it can reach.
func loadSecret(name string) (string, error) {
	if path := os.Getenv(name + "_FILE"); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("config: read %s: %w", path, err)
		}
		// Trimmed, because a token typed into a Secret with `kubectl create
		// secret --from-file` carries the newline the editor added, and a
		// credential that fails only when it was created that way is a bad
		// afternoon.
		return strings.TrimSpace(string(raw)), nil
	}
	return strings.TrimSpace(os.Getenv(name)), nil
}

// loadKEK reads the key encryption key from a variable or a file.
//
// A file is the better of the two and is checked first: an environment
// variable is visible in `kubectl describe pod` and in every crash dump, while
// a mounted file is readable by the process and nothing else.
func loadKEK() ([]byte, error) {
	if path := os.Getenv("HALIPHRON_KEK_FILE"); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("config: read %s: %w", path, err)
		}
		return decodeKEK(strings.TrimSpace(string(raw)))
	}
	if raw := os.Getenv("HALIPHRON_KEK"); raw != "" {
		return decodeKEK(raw)
	}
	// No key: managed secrets are unavailable and referenced ones still work.
	// Refusing to start would make the key mandatory for an installation whose
	// secrets all live in Vault.
	return nil, nil
}

// decodeKEK accepts the two shapes a key arrives in, and derives one from a
// passphrase rather than refusing it: an operator who supplies 20 characters
// gets a usable key instead of a start-up failure they will work around by
// pasting 32.
func decodeKEK(raw string) ([]byte, error) {
	if decoded, err := base64.StdEncoding.DecodeString(raw); err == nil && len(decoded) == 32 {
		return decoded, nil
	}
	if decoded, err := hex.DecodeString(raw); err == nil && len(decoded) == 32 {
		return decoded, nil
	}
	if len(raw) < 16 {
		return nil, fmt.Errorf("config: the key encryption key is too short to derive from")
	}
	sum := sha256.Sum256([]byte(raw))
	return sum[:], nil
}

func (c Config) validate() error {
	switch c.Mode {
	case ModeAll, ModeAPI, ModeMCP, ModeCluster:
	default:
		return fmt.Errorf("config: unknown mode %q", c.Mode)
	}
	if r := c.Limits.NoteRetention; r < app.MinNoteRetention || r > app.MaxNoteRetention {
		// Below the minimum a run could see its own notes expire while it
		// is still running; above the maximum the notes table holds a month
		// of every run's notes for a feature meant to hand work on.
		return fmt.Errorf("config: HALIPHRON_NOTE_RETENTION is %s; it is between %s and %s",
			r, app.MinNoteRetention, app.MaxNoteRetention)
	}
	if err := validateSessionLimits(c.Defaults.Session); err != nil {
		return err
	}
	if r := c.Limits.AuditRetention; r != 0 && r < app.MinAuditRetention {
		// Partitions are a month wide, so a shorter age would keep a month
		// anyway, and a value this small is more likely a wrong unit than a
		// decision to discard the record of what happened to runs.
		return fmt.Errorf("config: HALIPHRON_AUDIT_RETENTION is %s; it is 0, which keeps every record, or at least %s",
			r, app.MinAuditRetention)
	}
	if n := c.Limits.MaxInputFiles; n < 0 || n > clusterv1.MaxInputsPerLease {
		return fmt.Errorf("config: HALIPHRON_INPUT_MAX_FILES is %d; it is between 0 and %d",
			n, clusterv1.MaxInputsPerLease)
	}
	if b := c.Limits.MaxInputBytesPerRun; b < 0 || b > clusterv1.MaxInputBytesPerLease {
		// The controller refuses a lease above the contract's ceiling, so a
		// larger number here would be a promise to the person that every
		// controller then breaks.
		return fmt.Errorf("config: HALIPHRON_INPUT_MAX_BYTES_PER_RUN is %d; it is at most %d",
			b, int64(clusterv1.MaxInputBytesPerLease))
	}
	if b := c.Limits.MaxInputFileBytes; b < 0 || b > clusterv1.MaxInputBytesPerLease {
		return fmt.Errorf("config: HALIPHRON_INPUT_MAX_FILE_BYTES is %d; it is at most %d",
			b, int64(clusterv1.MaxInputBytesPerLease))
	}
	if c.Database.DSN == "" {
		return fmt.Errorf("config: HALIPHRON_DSN is required")
	}
	if os.Getenv("HALIPHRON_AGENT_IMAGE") != "" {
		// Refused rather than ignored: whoever set it pinned what every run
		// executes, and the runs would now execute something else.
		return fmt.Errorf("config: HALIPHRON_AGENT_IMAGE is gone, because each agent has an image of its own; "+
			"set %s and the like instead", AgentImageEnv(runv1.AgentClaudeCode))
	}
	if c.Defaults.Images[c.Defaults.Agent] == "" {
		// There is no sensible default: the image is pinned by digest, and a
		// tag chosen here would silently decide what every run executes. Only
		// the default agent's is required: an installation that runs one agent
		// need not name four images, and admission refuses a run of another.
		return fmt.Errorf("config: %s is required: %s is the default agent",
			AgentImageEnv(c.Defaults.Agent), c.Defaults.Agent)
	}
	switch c.Artifacts.Mode {
	case runv1.ArtifactModeRelay:
		if c.Artifacts.VolumePath == "" {
			return fmt.Errorf("config: HALIPHRON_ARTIFACT_PATH is required in relay mode")
		}
	case runv1.ArtifactModeObjectStore:
		// Refused here rather than discovered as an empty bundle. A run that
		// starts, works for an hour and then cannot upload anything is the
		// expensive way to learn that a bucket was not configured.
		if c.Artifacts.S3.AccessKey == "" || c.Artifacts.S3.SecretKey == "" {
			return fmt.Errorf(
				"config: object-store mode needs HALIPHRON_S3_ACCESS_KEY and HALIPHRON_S3_SECRET_KEY; " +
					"unset HALIPHRON_ARTIFACT_MODE to use the default relay mode, which needs no object store")
		}
	default:
		return fmt.Errorf("config: unknown artifact mode %q; it is %q or %q",
			c.Artifacts.Mode, runv1.ArtifactModeRelay, runv1.ArtifactModeObjectStore)
	}
	// Placement is checked here and not where it is used, because the schema
	// that would reject it belongs to the API server in another cluster: an
	// unsatisfiable label value is otherwise found as a failed AgentRun create,
	// once per run, hours after the install.
	for key, value := range c.Defaults.NodeSelector {
		if key == "" {
			return fmt.Errorf("config: HALIPHRON_AGENT_NODE_SELECTOR has an empty label key")
		}
		if !labelValuePattern.MatchString(string(value)) {
			return fmt.Errorf("config: HALIPHRON_AGENT_NODE_SELECTOR[%s]=%q is not a Kubernetes label value",
				key, value)
		}
	}
	for _, t := range c.Defaults.Tolerations {
		switch t.Operator {
		case "", "Exists", "Equal":
		default:
			return fmt.Errorf("config: HALIPHRON_AGENT_TOLERATIONS has operator %q; it is Exists or Equal", t.Operator)
		}
		switch t.Effect {
		case "", "NoSchedule", "PreferNoSchedule", "NoExecute":
		default:
			return fmt.Errorf("config: HALIPHRON_AGENT_TOLERATIONS has effect %q; it is NoSchedule, "+
				"PreferNoSchedule or NoExecute", t.Effect)
		}
	}
	if r := c.Defaults.MaxInfraRetries; r < 0 || r > 10 {
		// The CRD's own bounds. Past them every lease fails to materialise in
		// the cluster, which is a long way from the variable that caused it.
		return fmt.Errorf("config: HALIPHRON_MAX_INFRA_RETRIES is %d; it is between 0 and 10", r)
	}
	if err := c.Mattermost.validate(); err != nil {
		return err
	}
	if err := c.Slack.validate(); err != nil {
		return err
	}
	if err := c.Telegram.validate(); err != nil {
		return err
	}
	if c.Timings.MaxWaitSeconds > 30 {
		// The ingress's proxy_read_timeout must be greater than this, and 30
		// is what the contract states. A longer wait turns expired polls into
		// dropped connections, which reads as network instability.
		return fmt.Errorf("config: max wait is %ds, the contract's ceiling is 30s",
			c.Timings.MaxWaitSeconds)
	}
	return nil
}

func (m MattermostConfig) validate() error {
	if !m.Enabled() {
		return nil
	}
	u, err := url.Parse(m.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("config: HALIPHRON_MATTERMOST_URL is %q; it is the server's http(s) address", m.URL)
	}
	if m.Token == "" {
		return fmt.Errorf("config: the Mattermost bot needs HALIPHRON_MATTERMOST_TOKEN_FILE " +
			"or HALIPHRON_MATTERMOST_TOKEN")
	}
	if m.Role == "" {
		// Required rather than defaulted: the role is what anyone who can
		// reach the bot may do, and that is a decision, not a fallback.
		return fmt.Errorf("config: the Mattermost bot needs HALIPHRON_MATTERMOST_ROLE")
	}
	switch m.Transport {
	case store.ChatTransportWebSocket, store.ChatTransportWebhook, store.ChatTransportBoth:
	default:
		return fmt.Errorf("config: HALIPHRON_MATTERMOST_TRANSPORT is %q; it is websocket, webhook or both",
			m.Transport)
	}
	if m.Transport != store.ChatTransportWebSocket && len(m.WebhookTokens) == 0 {
		return fmt.Errorf("config: the Mattermost %s transport needs HALIPHRON_MATTERMOST_WEBHOOK_TOKEN_FILE "+
			"or HALIPHRON_MATTERMOST_WEBHOOK_TOKEN", m.Transport)
	}
	if m.BaseBranch != "" && m.RepoURL == "" {
		return fmt.Errorf("config: HALIPHRON_MATTERMOST_BASE_BRANCH is set without HALIPHRON_MATTERMOST_REPO")
	}
	if m.MaxPostRunes < 1000 || m.MaxPostRunes > 65535 {
		return fmt.Errorf("config: HALIPHRON_MATTERMOST_MAX_POST_RUNES is %d; it is between 1000 and 65535",
			m.MaxPostRunes)
	}
	if m.MaxThreadBytes < 0 {
		return fmt.Errorf("config: HALIPHRON_MATTERMOST_MAX_THREAD_BYTES cannot be negative")
	}
	if m.ThreadWindowMinutes < 0 || m.ThreadWindowMinutes > app.MaxChatThreadWindowMinutes {
		return fmt.Errorf("config: HALIPHRON_MATTERMOST_THREAD_WINDOW_MINUTES is %d; it is between 0 and %d",
			m.ThreadWindowMinutes, app.MaxChatThreadWindowMinutes)
	}
	return nil
}

func (s SlackConfig) validate() error {
	if !s.Enabled() {
		return nil
	}
	if s.APIURL != "" {
		u, err := url.Parse(s.APIURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("config: HALIPHRON_SLACK_API_URL is %q; it is the Web API's http(s) address", s.APIURL)
		}
	}
	if s.BotToken == "" {
		return fmt.Errorf("config: the Slack bot needs HALIPHRON_SLACK_BOT_TOKEN_FILE or HALIPHRON_SLACK_BOT_TOKEN")
	}
	if s.AppToken == "" {
		return fmt.Errorf("config: the Slack bot needs HALIPHRON_SLACK_APP_TOKEN_FILE or HALIPHRON_SLACK_APP_TOKEN, " +
			"the app-level token that opens its Socket Mode connection")
	}
	if s.Role == "" {
		// Required rather than defaulted, for the reason Mattermost's is.
		return fmt.Errorf("config: the Slack bot needs HALIPHRON_SLACK_ROLE")
	}
	if s.BaseBranch != "" && s.RepoURL == "" {
		return fmt.Errorf("config: HALIPHRON_SLACK_BASE_BRANCH is set without HALIPHRON_SLACK_REPO")
	}
	if s.MaxPostRunes < 1000 || s.MaxPostRunes > 65535 {
		return fmt.Errorf("config: HALIPHRON_SLACK_MAX_POST_RUNES is %d; it is between 1000 and 65535", s.MaxPostRunes)
	}
	if s.MaxThreadBytes < 0 {
		return fmt.Errorf("config: HALIPHRON_SLACK_MAX_THREAD_BYTES cannot be negative")
	}
	if s.ThreadWindowMinutes < 0 || s.ThreadWindowMinutes > app.MaxChatThreadWindowMinutes {
		return fmt.Errorf("config: HALIPHRON_SLACK_THREAD_WINDOW_MINUTES is %d; it is between 0 and %d",
			s.ThreadWindowMinutes, app.MaxChatThreadWindowMinutes)
	}
	return nil
}

// labelValuePattern is the CRD's own bound on a node selector value, repeated
// here so that the refusal happens at startup rather than at materialisation.
var labelValuePattern = regexp.MustCompile(`^(|[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?)$`)

// AgentImageEnv is the variable that names one agent's image:
// HALIPHRON_AGENT_IMAGE_CLAUDE_CODE for claude-code.
func AgentImageEnv(agent runv1.AgentType) string {
	return "HALIPHRON_AGENT_IMAGE_" + strings.ToUpper(strings.ReplaceAll(string(agent), "-", "_"))
}

// agentImages reads the image of every agent that has one.
func agentImages() map[runv1.AgentType]string {
	images := map[runv1.AgentType]string{}
	for _, agent := range runv1.AgentTypes {
		if image := os.Getenv(AgentImageEnv(agent)); image != "" {
			images[agent] = image
		}
	}
	return images
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func intEnv(name string, fallback int) int {
	v, err := strconv.Atoi(os.Getenv(name))
	if err != nil {
		return fallback
	}
	return v
}

func int32Env(name string, fallback int32) int32 { return int32(intEnv(name, int(fallback))) }

func floatEnv(name string, fallback float32) float32 {
	v, err := strconv.ParseFloat(os.Getenv(name), 32)
	if err != nil {
		return fallback
	}
	return float32(v)
}

func boolEnv(name string, fallback bool) bool {
	v, err := strconv.ParseBool(os.Getenv(name))
	if err != nil {
		return fallback
	}
	return v
}

// validateSessionLimits keeps the installation's limits inside the schema's
// bounds, so that a role held under them always renders a valid spec.
func validateSessionLimits(l run.SessionLimits) error {
	for _, b := range []struct {
		name     string
		v        int64
		min, max int64
	}{
		{"HALIPHRON_SESSION_MAX_IDLE_SECONDS", int64(l.MaxIdleSeconds), runv1.MinSessionIdleSeconds, runv1.MaxSessionSeconds},
		{"HALIPHRON_SESSION_MAX_LIFETIME_SECONDS", int64(l.MaxLifetimeSeconds), runv1.MinSessionLifetimeSeconds, runv1.MaxSessionSeconds},
		{"HALIPHRON_SESSION_MAX_TURNS", int64(l.MaxTurns), runv1.MinSessionTurns, runv1.MaxSessionTurns},
		{"HALIPHRON_SESSION_MAX_OPEN", int64(l.MaxOpen), 1, 1000},
	} {
		if b.v < b.min || b.v > b.max {
			return fmt.Errorf("config: %s is %d; it is between %d and %d", b.name, b.v, b.min, b.max)
		}
	}
	return nil
}

// retentionEnv reads an age after which something is deleted: a Go duration
// ("2160h") or a whole number of days ("90d"). Unset, empty or zero is zero,
// which keeps for ever. Anything else is an error rather than durationEnv's
// silent fallback: "90d" used to read as unset, so a retention somebody chose
// was quietly not applied.
func retentionEnv(name string) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, nil
	}
	if days, ok := strings.CutSuffix(raw, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("config: %s is %q; it is a Go duration such as 2160h or a number of days such as 90d", name, raw)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("config: %s is %q; it is a Go duration such as 2160h or a number of days such as 90d", name, raw)
	}
	return d, nil
}

func durationEnv(name string, fallback time.Duration) time.Duration {
	v, err := time.ParseDuration(os.Getenv(name))
	if err != nil {
		return fallback
	}
	return v
}

// loadJSON reads a structured value out of the environment.
//
// Placement is the one thing a deployment states that is not flat: a
// toleration has five fields and a node selector is a map. Encoding them as
// JSON rather than as another k=v dialect means the chart hands over exactly
// what the CRD will carry, and a malformed value is a container that does not
// start rather than a run placed somewhere nobody chose.
func loadJSON(name string, into any) error {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(raw), into); err != nil {
		return fmt.Errorf("config: %s is not valid JSON: %w", name, err)
	}
	return nil
}

func splitList(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
