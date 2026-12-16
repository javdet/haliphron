// Package app is the backend's use cases: the layer between the three
// listeners and the store, where the Cluster API's semantics live.
//
// The listeners are transport. The store is SQL. Everything that the contract
// calls a rule — how a lease is assembled, what a heartbeat means, which
// commands are owed to a cluster, what happens when a deadline passes — is
// here, once, so that the REST path and the MCP path cannot admit runs by
// different rules and the ingest path and the heartbeat path cannot apply
// reports by different ones.
package app

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	"github.com/automagicops/haliphron/backend/artifacts"
	"github.com/automagicops/haliphron/backend/forge"
	"github.com/automagicops/haliphron/backend/githubapp"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// Service is the use cases. One per process; safe for concurrent use.
type Service struct {
	store     *store.Store
	artifacts artifacts.Store
	git       GitTokenMinter
	repoFiles RepoFiles
	log       *slog.Logger

	// githubApp is the GitHub App runs on its host get their git tokens from.
	// See gitapp.go.
	githubApp githubAppSource

	timings  clusterv1.Timings
	versions clusterv1.VersionRange
	defaults run.Defaults
	limits   Limits

	// work releases every waiting long poll at once. A condition variable
	// would do as well, but a channel composes with the request context and
	// the poll deadline in one select.
	work *notifier

	// chatEnv is the chat integration the deployment's environment
	// configures, which overrides chat_integrations while it is set.
	chatEnv chatEnvironment
	// chats is the running bot of each platform in this replica, which a
	// receiver's chat channel is checked through when it is saved.
	chats chatRegistry

	// modelCredentialsAdopted is set once model credentials are known to
	// exist, after which adoptModelCredential stops looking.
	modelCredentialsAdopted atomic.Bool

	now func() time.Time
}

// Limits are the operational values that are neither contract constants nor
// per-run settings.
type Limits struct {
	// LLMAPIKeySecret and GitTokenSecret name the secrets the lease resolves
	// its material from. Named rather than hard-coded because an installation
	// with two model providers rotates them independently.
	LLMAPIKeySecret string
	GitTokenSecret  string

	// MCPEndpoint is the URL an agent's per-run MCP token is used against. It
	// is the control plane's own address as reached from a cluster, so the
	// backend cannot derive it and the deployment states it.
	MCPEndpoint string

	// RunTokenTTLMultiplier sizes a per-run MCP token against the run's own
	// timeout. A token that outlives its run is a way to start work charged to
	// a budget nobody is watching.
	RunTokenTTLMultiplier float32

	IdempotencyTTL time.Duration

	// MaxArtifactBytesPerRun is artifacts.maxBytesPerRun, handed to the
	// controller in every bundle. It is enforced there rather than here so the
	// transfer is not paid for twice — once into the controller's spool and
	// once into a refusal by the backend that already received it.
	//
	// The backend still bounds one object at clusterv1.MaxArtifactBytes: the
	// per-run budget is an agreement with a controller, and a control plane
	// does not stake its volume on an agreement.
	MaxArtifactBytesPerRun int64

	// MaxAckExpiries is how many leases of one run may expire unacknowledged
	// before the run is failed with AckTimeoutExhausted instead of requeued.
	// See clusterv1.DefaultMaxAckExpiries for why there is a ceiling and why
	// it is five.
	MaxAckExpiries int

	// RunRetention deletes every finished run this long after it finished;
	// zero keeps them for ever. The shorter age for failed runs is not here:
	// it is set from the UI and read from the store on every pass.
	RunRetention time.Duration

	// AuditRetention drops the audit log's month partitions once the whole
	// month is older than this; zero keeps every record for ever. Config
	// bounds a non-zero value to at least MinAuditRetention.
	AuditRetention time.Duration

	// NoteRetention is how long a run's notes stay visible, counted from the
	// run's admission, and so how long their partition is kept. Zero is
	// DefaultNoteRetention; config bounds it to MinNoteRetention ...
	// MaxNoteRetention.
	NoteRetention time.Duration

	// MaxInputFiles, MaxInputFileBytes and MaxInputBytesPerRun cap the files
	// a person attaches to a request; zero is the default. See InputLimits.
	MaxInputFiles       int
	MaxInputFileBytes   int64
	MaxInputBytesPerRun int64
}

// Options assembles a Service.
type Options struct {
	Store     *store.Store
	Artifacts artifacts.Store
	Git       GitTokenMinter
	// RepoFiles reads marketplace manifests for the role form. Nil means the
	// forge APIs, reached directly.
	RepoFiles RepoFiles
	Logger    *slog.Logger

	// GitHubApp is an App the deployment configures; nil means one stored
	// through the API, if any. GitHubAppOptions are handed to every App
	// built, for tests that point it at a fake GitHub.
	GitHubApp        *githubapp.Config
	GitHubAppOptions []githubapp.Option

	Timings  clusterv1.Timings
	Versions clusterv1.VersionRange
	Defaults run.Defaults
	Limits   Limits
}

// New builds the service, filling in the contract's stated defaults for
// anything the deployment did not set.
//
// The defaults are the contract's own numbers rather than fresh choices: a
// controller tested against one set of timings and deployed against another
// has its entire expiry arithmetic silently rescaled.
func New(opts Options) *Service {
	timings := opts.Timings
	if timings.HeartbeatIntervalSeconds == 0 {
		timings = clusterv1.DefaultTimings()
	}
	if opts.Versions.Min == "" {
		opts.Versions = clusterv1.VersionRange{Min: "0.1.0", Max: "99.0.0"}
	}
	limits := opts.Limits
	if limits.RunTokenTTLMultiplier <= 0 {
		limits.RunTokenTTLMultiplier = 2
	}
	if limits.IdempotencyTTL <= 0 {
		limits.IdempotencyTTL = 24 * time.Hour
	}
	if limits.MaxArtifactBytesPerRun <= 0 {
		limits.MaxArtifactBytesPerRun = clusterv1.DefaultMaxBytesPerRun
	}
	if limits.MaxAckExpiries <= 0 {
		limits.MaxAckExpiries = clusterv1.DefaultMaxAckExpiries
	}
	if limits.NoteRetention <= 0 {
		limits.NoteRetention = DefaultNoteRetention
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	repoFiles := opts.RepoFiles
	if repoFiles == nil {
		repoFiles = &forge.Client{}
	}

	return &Service{
		store:     opts.Store,
		artifacts: opts.Artifacts,
		git:       opts.Git,
		repoFiles: repoFiles,
		log:       logger,
		githubApp: githubAppSource{env: opts.GitHubApp, opts: opts.GitHubAppOptions},
		timings:   timings,
		versions:  opts.Versions,
		defaults:  opts.Defaults,
		limits:    limits,
		work:      newNotifier(),
		now:       time.Now,
	}
}

// Timings are the operational parameters handed out at registration. They come
// from the control plane rather than each cluster's values.yaml, so that
// staleAfter means the same thing in every installation.
func (s *Service) Timings() clusterv1.Timings { return s.timings }

// Versions is the controller SemVer window this control plane speaks.
func (s *Service) Versions() clusterv1.VersionRange { return s.versions }

// Store exposes the store for the listeners' own reads — authentication, the
// run list, the operator endpoints — which have no use case to go through.
func (s *Service) Store() *store.Store { return s.store }

// Artifacts exposes the object store for the endpoints that hand out a
// presigned link instead of proxying bytes through the control plane.
func (s *Service) Artifacts() artifacts.Store { return s.artifacts }

func (s *Service) ackTimeout() time.Duration {
	return time.Duration(s.timings.AckTimeoutSeconds) * time.Second
}

func (s *Service) leaseTTL() time.Duration {
	return time.Duration(s.timings.LeaseTTLSeconds) * time.Second
}

func (s *Service) staleAfter() time.Duration {
	return time.Duration(s.timings.StaleAfterSeconds) * time.Second
}

// notifier releases every waiting long poll.
type notifier struct {
	mu sync.Mutex
	ch chan struct{}
}

func newNotifier() *notifier { return &notifier{ch: make(chan struct{})} }

// wait returns the channel to select on. It must be taken under the same lock
// as the check for work that follows it: fetching it afterwards loses a
// broadcast that lands in between, and the symptom is a poll that sits out its
// full wait while work is queued — which reads as latency rather than as a bug.
func (n *notifier) wait() <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.ch
}

func (n *notifier) broadcast() {
	n.mu.Lock()
	defer n.mu.Unlock()
	close(n.ch)
	n.ch = make(chan struct{})
}

// Notify releases waiting polls. Exported for the paths outside this package
// that produce work — the scheduler, once there is one.
func (s *Service) Notify() { s.work.broadcast() }

// ctxDone is a small helper for the several loops that wait on three things.
func ctxDone(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	default:
		return false
	}
}
