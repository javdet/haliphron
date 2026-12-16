package backend

import (
	"fmt"
	"slices"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// The rules from docs/contracts/cluster-api.md, sections 3 to 8. Every caller
// holds b.mu.

func (b *Backend) staleAfter() time.Duration {
	return time.Duration(b.timings.StaleAfterSeconds) * time.Second
}

// sweep applies whatever the passage of time made due. The real backend runs
// two scanners over two indexes; the fake runs both at the top of every request
// and control call, which is equivalent at this scale and removes the question
// of whether a test raced the scanner.
func (b *Backend) sweep() {
	now := b.now()
	for _, r := range b.runs {
		switch {
		// Before the ack the work is guaranteed not to have started: the
		// controller died without creating anything. Safe to hand to someone
		// else immediately, and the epoch rises so the dead controller's late
		// ack is fenced rather than accepted. Up to a ceiling: the assignment
		// is kept and nothing is excluded, so a controller whose acks never
		// arrive would otherwise be handed the same run forever.
		case r.status == clusterv1.StatusLeased && !r.acked && now.After(r.ackDeadline):
			r.ackExpiries++
			b.logf("ack deadline expired run=%s epoch=%d expiries=%d", r.id, r.epoch, r.ackExpiries)
			if r.ackExpiries >= b.maxAckExpiries {
				b.failAckExhausted(r)
			} else {
				b.requeue(r, "ack deadline expired")
			}

		// After the ack the Job may be running this second. Nobody can say
		// whether it is, so the run becomes Unknown and waits for a human or a
		// late report. Requeueing here would be the expensive mistake: two
		// agents on one repository, two PRs, two bills.
		case r.acked && !r.phase.IsTerminal() && now.After(r.leaseDeadline) &&
			r.status != clusterv1.StatusUnknown:
			b.logf("lease deadline expired run=%s epoch=%d", r.id, r.epoch)
			r.status = clusterv1.StatusUnknown

		// The result was in storage before the callback was made, so a
		// completion that never arrived is a read rather than a loss.
		case r.status == clusterv1.StatusCompletedWithoutResult:
			if report, ok := b.stored[r.id]; ok {
				b.applyCompletion(r, report)
				b.logf("recovered completion from storage run=%s", r.id)
			}
		}
	}
}

// requeue starts a new ownership: the epoch rises, the attempt resets to one,
// and the work goes back to the queue. The epoch is what makes this safe — the
// previous holder's next message carries the old one and is told to abandon.
func (b *Backend) requeue(r *run, reason string) {
	r.epoch++
	r.attempt = 1
	r.phase = ""
	r.rank = 0
	r.holder = ""
	r.acked = false
	r.ackDeadline = time.Time{}
	r.leaseDeadline = time.Time{}
	r.status = clusterv1.StatusQueued
	if !b.queued(r.id) {
		b.queue = append(b.queue, r.id)
	}
	b.logf("requeued run=%s epoch=%d reason=%q", r.id, r.epoch, reason)
}

// failAckExhausted ends a run whose leases kept expiring unacknowledged. The
// epoch still rises, so the controller holding the last lease is told to
// abandon it rather than acknowledge a run that has ended.
func (b *Backend) failAckExhausted(r *run) {
	r.epoch++
	r.attempt = 1
	r.status = clusterv1.StatusFailed
	r.holder = ""
	r.acked = false
	r.ackDeadline = time.Time{}
	r.leaseDeadline = time.Time{}
	r.failureClass = runv1.FailureInfra
	r.reason = "AckTimeoutExhausted"
	r.message = fmt.Sprintf("%d leases expired without an acknowledgement from the cluster", r.ackExpiries)
	r.terminalPhase = runv1.PhaseFailed
	b.settleSession(r)
	b.auditf(r.id, AuditAckTimeoutExhausted, "%s", r.message)
}

func (b *Backend) queued(id runv1.ULID) bool {
	for _, q := range b.queue {
		if q == id {
			return true
		}
	}
	return false
}

// issue hands work to a cluster. Called under the lock from the lease handler,
// which is what makes "two pollers never receive the same run" true here for
// the same reason FOR UPDATE SKIP LOCKED makes it true in the real backend.
// headroom is the declared capacity less what the cluster already holds. The
// per-poll cap bounds one answer; this bounds the total, because a controller
// re-polls at once after any poll that returned work. Unknown is not counted,
// and an undeclared capacity reads as the contract ceiling — as in the real
// backend.
func (b *Backend) headroom(c *cluster) int {
	capacity := int(c.capacitySlots)
	if capacity <= 0 || capacity > clusterv1.MaxCapacitySlots {
		capacity = clusterv1.MaxCapacitySlots
	}
	for _, r := range b.runs {
		if r.holder != c.id {
			continue
		}
		switch r.status {
		case clusterv1.StatusLeased, clusterv1.StatusDispatched,
			clusterv1.StatusStarting, clusterv1.StatusRunning:
			capacity--
		}
	}
	return capacity
}

// issue hands out queued work. features is what the poll declared: a run with
// extraRepos goes only to a poll that declared clusterv1.FeatureExtraRepos, as
// the real backend's lease statement has it, and a run with environments only
// to a poll that declared clusterv1.FeatureEnvironments from a cluster that
// reported every one of them — the real backend's placement and lease
// statement together. A run with a session goes only to a poll that declared
// clusterv1.FeatureSessions: a controller without it would run the agent once
// and leave the person's messages with nobody to fetch them.
func (b *Backend) issue(c *cluster, limit int, runtimes []runv1.AgentType, features []clusterv1.Feature) []clusterv1.Lease {
	extraRepos := clusterv1.LeaseRequest{Features: features}.HasFeature(clusterv1.FeatureExtraRepos)
	environments := clusterv1.LeaseRequest{Features: features}.HasFeature(clusterv1.FeatureEnvironments)
	sessions := clusterv1.LeaseRequest{Features: features}.HasFeature(clusterv1.FeatureSessions)
	if limit <= 0 || c.quotaExhausted {
		return nil
	}
	now := b.now()
	var out []clusterv1.Lease
	remaining := b.queue[:0:0]

	for _, id := range b.queue {
		r, ok := b.runs[id]
		if !ok || r.status != clusterv1.StatusQueued {
			continue
		}
		if len(out) >= limit || r.excluded[c.id] || !runtimeAllowed(r.spec.Agent, runtimes, c.runtimes) ||
			(len(r.spec.ExtraRepos) > 0 && !extraRepos) ||
			(r.spec.Session != nil && !sessions) ||
			!environmentsAvailable(r.spec.Runtime.Environments, environments, c.environments) {
			remaining = append(remaining, id)
			continue
		}

		if r.epoch == 0 {
			r.epoch = 1
		}
		r.holder = c.id
		r.status = clusterv1.StatusLeased
		r.acked = false
		r.ackDeadline = now.Add(time.Duration(b.timings.AckTimeoutSeconds) * time.Second)
		r.leaseDeadline = now.Add(time.Duration(b.timings.LeaseTTLSeconds) * time.Second)
		r.attempts = append(r.attempts, AttemptRecord{
			Attempt: r.attempt, Epoch: r.epoch, Cluster: c.id, StartedAt: now,
		})

		out = append(out, clusterv1.Lease{
			RunID:         r.id,
			Epoch:         r.epoch,
			Attempt:       r.attempt,
			AckDeadline:   r.ackDeadline,
			LeaseDeadline: r.leaseDeadline,
			Priority:      r.priority,
			Spec:          r.spec,
			Prompt:        r.prompt,
			PromptSHA256:  r.spec.PromptSHA256,
			Secrets:       copyMap(r.secrets),
			RoleConfig:    copyMap(r.role),
			Artifacts:     b.mintBundle(r),
			Inputs:        append([]runv1.InputRef(nil), r.inputs...),
		})
	}
	b.queue = remaining
	return out
}

// runtimeAllowed intersects what the poll asked for with what the cluster
// declared at registration. An empty list on either side means no restriction,
// which is the only reading that keeps a controller that declares nothing
// usable.
func runtimeAllowed(agent runv1.AgentType, requested, declared []runv1.AgentType) bool {
	return containsOrEmpty(requested, agent) && containsOrEmpty(declared, agent)
}

func containsOrEmpty(list []runv1.AgentType, want runv1.AgentType) bool {
	if len(list) == 0 {
		return true
	}
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// mintBundle says how this run's artifacts reach durable storage.
//
// In the default relay mode that is one field: the pod posts to its controller,
// and there is no bucket, no signature and no expiry anywhere in the lease. A
// test that wants the other half sets ArtifactMode on the Backend.
//
// In object-store mode the URLs are not signed and lead nowhere. What the
// controller must get right is the expiry arithmetic and keeping the bundle out
// of the CR, and neither needs a real signature; the image track gets real
// storage from FakeControlPlane instead.
func (b *Backend) mintBundle(r *run) clusterv1.ArtifactBundle {
	maxBytes := b.maxArtifactBytes
	if maxBytes <= 0 {
		maxBytes = clusterv1.DefaultMaxBytesPerRun
	}
	if b.artifactMode != runv1.ArtifactModeObjectStore {
		return clusterv1.ArtifactBundle{
			Mode:           runv1.ArtifactModeRelay,
			MaxBytesPerRun: maxBytes,
		}
	}

	multiplier := b.timings.ArtifactTTLMultiplier
	if multiplier <= 0 {
		multiplier = 2
	}
	// A session's later turns start up to its lifetime late, each with a
	// timeout of its own, so its links are sized for both (Cluster API §10a).
	seconds := r.spec.Runtime.TimeoutSeconds
	if r.spec.Session != nil {
		seconds += r.spec.Session.MaxLifetimeSeconds
	}
	ttl := time.Duration(float32(seconds)*multiplier) * time.Second
	expires := b.now().Add(ttl)
	prefix := "runs/" + string(r.id) + "/"

	put := map[string]clusterv1.PresignedURL{}
	for _, key := range []string{
		runv1.StorageKeyOutput, runv1.StorageKeyResult,
		runv1.StorageKeyCompletion, runv1.StorageKeyAgentLog,
	} {
		put[key] = clusterv1.PresignedURL{
			URL:       b.storage.endpoint + "/" + b.storage.bucket + "/" + prefix + key + "?sig=fake",
			Method:    methodPUT,
			ExpiresAt: expires,
		}
	}
	// No GETs. The two objects the pod used to read — prompt.txt and state.json
	// — are both gone from this store: the prompt travels in the lease and the
	// checkpoint is a column in the control plane.
	return clusterv1.ArtifactBundle{
		Mode:           runv1.ArtifactModeObjectStore,
		MaxBytesPerRun: maxBytes,
		Bucket:         b.storage.bucket,
		Endpoint:       b.storage.endpoint,
		KeyPrefix:      prefix,
		Put:            put,
		Post: []clusterv1.PresignedPostPolicy{{
			Prefix:    prefix + runv1.StoragePrefixChunks,
			URL:       b.storage.endpoint + "/" + b.storage.bucket,
			Fields:    map[string]string{"key": prefix + runv1.StoragePrefixChunks + "${filename}"},
			ExpiresAt: expires,
		}, {
			Prefix:    prefix + runv1.StoragePrefixArtifacts,
			URL:       b.storage.endpoint + "/" + b.storage.bucket,
			Fields:    map[string]string{"key": prefix + runv1.StoragePrefixArtifacts + "${filename}"},
			ExpiresAt: expires,
		}},
		ExpiresAt: expires,
	}
}

const (
	methodPUT = "PUT"
	methodGET = "GET"
)

// applyObservation is the monotonicity engine: the table in section 5 of the
// contract, and the single implementation behind both the heartbeat and
// /ingest/status. Two implementations would drift, and the way that drift
// presents is a periodic heartbeat quietly rolling back state the fast path
// delivered.
func (b *Backend) applyObservation(clusterID runv1.ULID, obs clusterv1.RunObservation) clusterv1.StatusIngestResult {
	res := clusterv1.StatusIngestResult{RunID: obs.RunID, Accepted: false}

	r, ok := b.runs[obs.RunID]
	if !ok {
		res.Code = clusterv1.CodeRunNotFound
		res.Action = clusterv1.ActionAbandon
		return res
	}
	res.CurrentEpoch = r.epoch
	res.AppliedStatus = r.status

	switch {
	case obs.Epoch < r.epoch:
		// A zombie: it was disconnected, its work was reassigned, and it has
		// come back with news about a run that is no longer its own.
		res.Code = clusterv1.CodeEpochMismatch
		res.Action = clusterv1.ActionAbandon
		return res
	case obs.Epoch > r.epoch:
		// The backend never issued this epoch. Not a race — a defect.
		res.Code = clusterv1.CodeInvalidRequest
		res.Action = clusterv1.ActionFatal
		return res
	case r.holder != "" && r.holder != clusterID:
		res.Code = clusterv1.CodeRunLeasedByAnotherCluster
		res.Action = clusterv1.ActionAbandon
		return res
	case obs.Attempt < r.attempt:
		res.Code = clusterv1.CodeAttemptRegression
		res.Action = clusterv1.ActionAbandon
		return res
	}

	if obs.Attempt > r.attempt {
		// A new attempt is a fresh lifecycle: the phase rank starts over, or a
		// Pending from attempt 2 would lose to the Succeeded of attempt 1.
		r.attempt = obs.Attempt
		r.rank = 0
		r.phase = ""
		r.terminalPhase = ""
		r.attempts = append(r.attempts, AttemptRecord{
			Attempt: obs.Attempt, Epoch: r.epoch, Cluster: clusterID, StartedAt: b.now(),
		})
	}

	rank := obs.Phase.Rank()
	switch {
	case rank == 0:
		// A phase this build has never heard of. Ignoring it is the
		// compatibility rule: a newer controller must not be able to move a
		// run into a state this backend cannot reason about, and must not be
		// crashed for trying.
		res.Code = clusterv1.CodeInvalidRequest
		res.Action = clusterv1.ActionFatal
		return res

	case rank > r.rank:
		b.acceptPhase(r, clusterID, obs)
		res.Accepted = true

	case rank == r.rank && obs.Phase == r.phase:
		// An idempotent repeat: the same observation delivered twice, which
		// at-least-once delivery guarantees will happen.
		res.Accepted = true

	case rank == r.rank && r.phase.IsTerminal():
		// Two different endings. The first stands — reversing a terminal state
		// on a late message is how a succeeded run becomes failed in the UI
		// after its work was delivered — and the disagreement is recorded.
		b.auditf(r.id, AuditTerminalConflict,
			"cluster %s reported %s after %s", clusterID, obs.Phase, r.terminalPhase)
		res.Code = clusterv1.CodeRunTerminal
		res.Action = clusterv1.ActionAbandon

	default:
		// Almost always reordering within a batch rather than lost ownership,
		// so the controller is told to retry: the next heartbeat carries the
		// current state and settles it.
		res.Code = clusterv1.CodePhaseRegression
		res.Action = clusterv1.ActionRetry
	}

	if res.Accepted {
		b.observeSession(r, obs)
	}
	res.AppliedStatus = r.status
	return res
}

func (b *Backend) acceptPhase(r *run, clusterID runv1.ULID, obs clusterv1.RunObservation) {
	r.phase = obs.Phase
	r.rank = obs.Phase.Rank()
	r.status = clusterv1.StatusForPhase(obs.Phase)
	r.holder = clusterID
	if obs.Reason != "" {
		r.reason = obs.Reason
	}
	if obs.Message != "" {
		r.message = obs.Message
	}
	if obs.FailureClass != "" {
		r.failureClass = obs.FailureClass
	}

	if !obs.Phase.IsTerminal() {
		return
	}
	r.terminalPhase = obs.Phase
	if r.completion == nil || r.completedAttempt != r.attempt {
		// The status arrived and the result did not. Not a failure: the pod
		// writes to storage before it calls back, so the contents exist and
		// this is a read the backend owes itself.
		r.status = clusterv1.StatusCompletedWithoutResult
		if report, ok := b.stored[r.id]; ok {
			b.applyCompletion(r, report)
		}
	}
	b.settleSession(r)
}

// applyCompletion charges the run once and resolves it to its terminal status.
func (b *Backend) applyCompletion(r *run, report *runv1.CompletionReport) {
	r.completion = report
	r.completedAttempt = report.Attempt
	if report.Usage != nil && report.Usage.TotalCostUSD != "" {
		r.charges = append(r.charges, report.Usage.TotalCostUSD)
	}
	if report.FailureClass != "" {
		r.failureClass = report.FailureClass
	}
	if report.Reason != "" {
		r.reason = report.Reason
	}
	if report.Message != "" {
		r.message = report.Message
	}
	if r.terminalPhase != "" {
		r.status = clusterv1.StatusForPhase(r.terminalPhase)
	}
	b.endSession(r, report.Session)
	b.settleSession(r)
	delete(b.stored, r.id)
}

// pendingCommands is what the cluster holding this run should be told to do.
//
// Commands carry no acknowledgement on purpose: an acknowledgement would have
// to be stored and expired, and re-sending cancel to an already cancelled run
// costs nothing. So cancel is regenerated on every call until the phase is
// terminal, and the observed state is the acknowledgement.
func (b *Backend) pendingCommands(r *run) []clusterv1.Command {
	var out []clusterv1.Command
	if r.cancelRequested && !r.phase.IsTerminal() {
		issued := b.now()
		out = append(out, clusterv1.Command{
			Type:               clusterv1.CommandCancel,
			RunID:              r.id,
			Epoch:              r.epoch,
			Reason:             "cancelled by operator",
			IssuedAt:           &issued,
			GracePeriodSeconds: 30,
		})
	}
	// The session's commands, rebuilt from its state like cancel: messages
	// while one is unanswered, closeSession while a close is requested.
	out = append(out, b.sessionCommands(r)...)
	out = append(out, r.injected...)
	r.injected = nil
	return out
}

func copyMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// environmentsAvailable is whether a cluster can take a run's environments: a
// run with none goes anywhere, one with some only to a poll that declared the
// feature from a cluster that reported every one.
func environmentsAvailable(needs []runv1.EnvironmentRef, declared bool, have []string) bool {
	if len(needs) == 0 {
		return true
	}
	if !declared {
		return false
	}
	for _, n := range needs {
		if !slices.Contains(have, n.Name) {
			return false
		}
	}
	return true
}
