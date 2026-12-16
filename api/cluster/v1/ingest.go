package v1

import (
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Wire limits. Exceeding one is a 413 rather than a truncation: a silently
// dropped tail of a batch is a report that never arrives and is never missed.
const (
	MaxRequestBytes  = 1 << 20 // 1 MiB
	MaxStatusReports = 100     // one ingest batch
	MaxHeartbeatRuns = 500     // the cluster capacity ceiling, with room
	MaxSummaryBytes  = 64 << 10

	// MaxCapacitySlots bounds what a cluster may declare. capacitySlots is
	// the backend's only ceiling on how much of the queue one cluster holds —
	// freeSlots is the controller's word and is re-sent on every poll — so an
	// unbounded declaration is an unbounded drain. Below MaxHeartbeatRuns, so
	// a full cluster still fits in one heartbeat.
	MaxCapacitySlots = 256

	// MaxArtifactBytes bounds one relayed object, and is the one limit here
	// that is not about a JSON body: an artifact is the body. Generous against
	// any single log or result, and finite, because relay mode puts the
	// backend in the artifact data path and an unbounded POST is a way to fill
	// a control plane's volume from inside an agent.
	//
	// The per-run total is a separate and smaller budget, enforced by the
	// controller from ArtifactBundle.MaxBytesPerRun so the transfer is not
	// paid for twice.
	MaxArtifactBytes = 256 << 20 // 256 MiB

	// DefaultMaxBytesPerRun is artifacts.maxBytesPerRun's default.
	DefaultMaxBytesPerRun = 1 << 30 // 1 GiB

	// MaxInputsPerLease and MaxInputBytesPerLease bound Lease.Inputs. They
	// are ceilings on what a controller agrees to fetch before it
	// acknowledges, not the admission defaults (10 files, 10 MiB each, 25 MiB
	// in all), which the backend may lower or raise up to these. A lease past
	// either is refused with InvalidSpec: the fetch happens inside the ack
	// deadline, and a backend configured to send a gigabyte would turn every
	// such lease into an expiry.
	MaxInputsPerLease     = 32
	MaxInputBytesPerLease = 100 << 20 // 100 MiB
)

// StatusIngestRequest is the low-latency path for a phase change. It duplicates
// what the heartbeat would have carried an interval later and obeys exactly the
// same rules — the two paths share one implementation on the backend side, or
// the periodic one starts rolling back state the fast one delivered.
//
// Batched because a reconcile burst produces dozens of events per second, and N
// requests for N events is both extra traffic and N chances of a partial
// failure.
type StatusIngestRequest struct {
	ClusterID runv1.ULID       `json:"clusterID"`
	Reports   []RunObservation `json:"reports"`
}

// StatusIngestResponse answers per row. Partial success is the normal case.
type StatusIngestResponse struct {
	Results []StatusIngestResult `json:"results"`
}

// StatusIngestResult is the outcome for one observation. A row with Accepted
// false is not resent unless its Action says retry.
type StatusIngestResult struct {
	RunID    runv1.ULID `json:"runID"`
	Accepted bool       `json:"accepted"`
	// +optional
	AppliedStatus string `json:"appliedStatus,omitempty"`
	// +optional
	Code ProblemCode `json:"code,omitempty"`
	// +optional
	Action Action `json:"action,omitempty"`
	// +optional
	CurrentEpoch int64 `json:"currentEpoch,omitempty"`
}

// CompletionIngestRequest wraps the pod's webhook in an envelope carrying the
// cluster identity and the epoch. The controller forwards the report unchanged;
// it does not get to edit what the pod said.
type CompletionIngestRequest struct {
	ClusterID runv1.ULID `json:"clusterID"`
	RunID     runv1.ULID `json:"runID"`
	Epoch     int64      `json:"epoch"`
	Attempt   int32      `json:"attempt"`
	// ReceivedAt is when the controller accepted the webhook from the pod.
	// +optional
	ReceivedAt *time.Time `json:"receivedAt,omitempty"`

	Completion runv1.CompletionReport `json:"completion"`
}

// CompletionIngestResponse confirms the report.
//
// The call is an optimisation, not a correctness condition: the result is in
// storage before the callback is made (ADR 15), so a completion that never
// arrives costs a read of runs/{runID}/ and not the result.
type CompletionIngestResponse struct {
	RunID    runv1.ULID `json:"runID"`
	Accepted bool       `json:"accepted"`
	// Duplicate means a report for this (runID, attempt) was already applied
	// and this one changed nothing. The cost is charged once.
	// +optional
	Duplicate bool `json:"duplicate,omitempty"`
	// +optional
	AppliedStatus string `json:"appliedStatus,omitempty"`
	// Commands carries anything incidental, e.g. an abandon for a run that has
	// since been reassigned.
	// +optional
	Commands []Command `json:"commands,omitempty"`
}

// TurnIngestRequest is one finished turn of a session, forwarded by the
// controller as the pod posted it. Idempotent on (runID, turn): the first report
// of a turn stands, whichever attempt or epoch repeats it. The controller holds
// it on its volume and repeats it until the backend has answered.
type TurnIngestRequest struct {
	ClusterID runv1.ULID       `json:"clusterID"`
	RunID     runv1.ULID       `json:"runID"`
	Epoch     int64            `json:"epoch"`
	Attempt   int32            `json:"attempt"`
	Turn      runv1.TurnReport `json:"turn"`
}

// TurnIngestResponse confirms a turn.
type TurnIngestResponse struct {
	RunID runv1.ULID `json:"runID"`
	// Duplicate means the turn was already recorded and this changed nothing.
	// +optional
	Duplicate bool `json:"duplicate,omitempty"`
	// +optional
	Commands []Command `json:"commands,omitempty"`
}

// LeaseMessagesResponse answers GET /leases/{runID}/messages: the session's
// messages above the controller's `after`, in seq order, at most
// runv1.MaxMessagesPerFetch. Fetching marks them delivered.
type LeaseMessagesResponse struct {
	RunID    runv1.ULID             `json:"runID"`
	Messages []runv1.SessionMessage `json:"messages"`
}

// ArtifactIngestRequest is one relayed object. The metadata is here and the
// bytes are the request body, for the reason the pod's own upload puts them
// there: base64 in a JSON field costs a third of the size on the one path in
// this system that carries gigabytes.
//
// The fields travel as query parameters and headers; this type is the shape
// they parse into, so that the controller and the backend agree on the names
// without either of them holding a second copy of the list.
type ArtifactIngestRequest struct {
	ClusterID runv1.ULID `json:"clusterID"`
	RunID     runv1.ULID `json:"runID"`
	Epoch     int64      `json:"epoch"`
	Attempt   int32      `json:"attempt"`

	// Key is relative to the run's prefix — "result.md", "logs/chunks/7.log".
	// The backend stamps runs/{runID}/ onto it from the envelope it
	// authenticated, exactly as the controller did from the CR: neither side
	// lets the producer of the bytes choose the prefix they land under.
	Key string `json:"key"`
	// +optional
	ContentType string `json:"contentType,omitempty"`
	// SHA256 is verified against the body before anything is written. A
	// truncated relay is refused rather than stored, because a half-written
	// result.md under the right key is worse than none: the recovery path
	// would read it and believe it.
	// +optional
	SHA256 string `json:"sha256,omitempty"`
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`
}

// ArtifactIngestResponse confirms one object is on the backend's volume.
//
// The controller does not delete its spooled copy until this arrives, which is
// what keeps the relay at-least-once across a backend outage. A Duplicate is a
// success for the same reason it is on the completion path: the call is retried
// on any network error, and the second write of identical bytes under an
// identical key changed nothing.
type ArtifactIngestResponse struct {
	RunID runv1.ULID      `json:"runID"`
	Ref   runv1.ObjectRef `json:"ref"`
	// +optional
	Duplicate bool `json:"duplicate,omitempty"`
}

// Query parameter and header names on /ingest/artifacts. Constants because the
// controller writes them and the backend reads them.
const (
	QueryRunID   = "runID"
	QueryEpoch   = "epoch"
	QueryAttempt = "attempt"
	QueryKey     = "key"

	HeaderArtifactSHA256 = "X-Haliphron-SHA256"
)

// Backend run statuses. The controller never names these — it reports the CR
// phases from run/v1 — but it reads them out of AckResponse.Status and
// StatusIngestResult.AppliedStatus, so the spellings belong in the shared
// package rather than in the backend alone.
const (
	// StatusQueued is admitted, not yet assigned.
	StatusQueued = "Queued"
	// StatusLeased is handed to a cluster, not yet acknowledged.
	StatusLeased = "Leased"
	// StatusDispatched is acknowledged: the CR exists in the cluster.
	StatusDispatched = "Dispatched"
	StatusStarting   = "Starting"
	StatusRunning    = "Running"
	StatusSucceeded  = "Succeeded"
	StatusFailed     = "Failed"
	StatusTimedOut   = "TimedOut"
	StatusCancelled  = "Cancelled"
	// StatusUnknown is set only by the backend, on lease expiry or from
	// unknownRuns. It means the work may or may not be running and no one can
	// say which — a state that needs a human, and is therefore worth naming
	// rather than guessing at with Failed.
	StatusUnknown = "Unknown"
	// StatusCompletedWithoutResult is a terminal phase observed with no
	// completion report. The contents are recoverable from the artifact store,
	// so this is a reconciliation task and not a failure.
	StatusCompletedWithoutResult = "CompletedWithoutResult"
)

// StatusForPhase maps an observed CR phase to the backend status it implies.
// The backend-only statuses have no phase and are never produced here.
func StatusForPhase(p runv1.Phase) string {
	switch p {
	case runv1.PhasePending:
		return StatusDispatched
	case runv1.PhaseStarting:
		return StatusStarting
	case runv1.PhaseRunning:
		return StatusRunning
	case runv1.PhaseSucceeded:
		return StatusSucceeded
	case runv1.PhaseFailed:
		return StatusFailed
	case runv1.PhaseTimedOut:
		return StatusTimedOut
	case runv1.PhaseCancelled:
		return StatusCancelled
	default:
		return ""
	}
}

// LeaseGitCredentialRequest is the body of POST /leases/{runID}/git-credential:
// the scope a pod asked its controller to refresh, a key of the run's
// SecretKeyGitTokens.
type LeaseGitCredentialRequest struct {
	Scope string `json:"scope"`
}

// LeaseGitCredentialResponse is a token for that scope. It is the second
// message of this API that carries secret material in the clear, after the
// lease body, and like it is never logged by either side.
type LeaseGitCredentialResponse struct {
	RunID runv1.ULID `json:"runID"`
	runv1.GitCredential
}
