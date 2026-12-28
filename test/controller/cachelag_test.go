package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// The manager's client reads through one informer per kind, and the informers
// do not move together: a status that names a Job can be visible before the Job
// is. The rest of the suite reads the API server directly and cannot see that.

// laggingJobs is a cache that has not heard of any Job yet, for as long as it
// is told to lag. Writes and every other kind go straight through.
type laggingJobs struct {
	client.Client
	mu  sync.Mutex
	lag bool
}

func (c *laggingJobs) Lag(on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lag = on
}

func (c *laggingJobs) lagging() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lag
}

func (c *laggingJobs) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*batchv1.Job); ok && c.lagging() {
		return apierrors.NewNotFound(schema.GroupResource{Group: "batch", Resource: "jobs"}, key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *laggingJobs) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if jobs, ok := list.(*batchv1.JobList); ok && c.lagging() {
		jobs.Items = nil
		return nil
	}
	return c.Client.List(ctx, list, opts...)
}

func withLaggingJobs() (*laggingJobs, harnessOption) {
	lagging := &laggingJobs{lag: true}
	return lagging, withCache(func(c client.Client) client.Client {
		lagging.Client = c
		return lagging
	})
}

// TestAJobTheCacheHasNotSeenYetIsNotADisappearance. The controller records the
// Job's name in the status right after creating it, and that write is what wakes
// the next reconcile — before the Job itself has reached the cache. Reading that
// as somebody's kubectl delete fails a live attempt in the second it was
// created, and a second agent starts beside the first.
func TestAJobTheCacheHasNotSeenYetIsNotADisappearance(t *testing.T) {
	lagging, opt := withLaggingJobs()
	h := newHarness(t, opt)
	id := h.Backend.Enqueue(sampleSpec())
	h.poll()
	h.reconcile(id)
	if h.job(id, 1) == nil {
		t.Fatal("the first attempt has no Job")
	}
	h.reconcileOnce(id)

	cr := h.run(id)
	if cr.Status.Phase != runv1.PhaseStarting {
		t.Fatalf("want Starting while the cache catches up, got %s/%s", cr.Status.Phase, cr.Status.Reason)
	}
	if cr.Status.Retry.InfraRetries != 0 || cr.Status.Retry.NextAttemptAt != nil {
		t.Fatalf("a live attempt was booked for a retry: %+v", cr.Status.Retry)
	}

	lagging.Lag(false)
	h.podRunning(h.startPod(id, 1))
	h.reconcile(id)
	if cr := h.run(id); cr.Status.Phase != runv1.PhaseRunning || cr.Status.Attempt != 1 {
		t.Fatalf("want attempt 1 Running, got attempt %d %s", cr.Status.Attempt, cr.Status.Phase)
	}
}

// TestACancelDeletesAJobTheCacheHasNotSeenYet. A cancellation that looked for
// the Job in the cache would find nothing to delete, report the run Cancelled
// and leave the agent working.
func TestACancelDeletesAJobTheCacheHasNotSeenYet(t *testing.T) {
	_, opt := withLaggingJobs()
	h := newHarness(t, opt)
	id := h.Backend.Enqueue(sampleSpec())
	h.poll()
	h.reconcile(id)
	h.flush()

	h.Backend.Cancel(id)
	h.beat()
	h.reconcile(id)

	if job := h.job(id, 1); job != nil && job.DeletionTimestamp == nil {
		t.Fatal("the Job outlived the cancellation")
	}
	if cr := h.run(id); cr.Status.Phase != runv1.PhaseCancelled {
		t.Fatalf("want Cancelled, got %s", cr.Status.Phase)
	}
}

// TestARetryRemovesAJobThatCouldStillStartItsAgent. A pod that missed the
// startup deadline is not a pod that will never start: the image can appear and
// a node can join. Its Job goes when the attempt is given up, and the next
// attempt waits until the pod has gone too.
func TestARetryRemovesAJobThatCouldStillStartItsAgent(t *testing.T) {
	h := newHarness(t)
	id := h.Backend.Enqueue(sampleSpec())
	h.poll()
	h.reconcile(id)
	pod := h.startPod(id, 1)
	h.podWaiting(pod, "ImagePullBackOff")
	h.Clock.Advance(11 * time.Minute)
	h.reconcile(id)

	if cr := h.run(id); cr.Status.Phase != runv1.PhaseFailed || cr.Status.Retry.NextAttemptAt == nil {
		t.Fatalf("no retry was scheduled: %s %+v", cr.Status.Phase, cr.Status.Retry)
	}
	if job := h.job(id, 1); job != nil && job.DeletionTimestamp == nil {
		t.Fatal("the Job of the attempt that was given up is still there")
	}

	// Past the backoff, with the pod still in the cluster.
	h.Clock.Advance(40 * time.Second)
	h.reconcile(id)
	if cr := h.run(id); cr.Status.Attempt != 1 || h.job(id, 2) != nil {
		t.Fatalf("attempt %d started beside a live pod of attempt 1", cr.Status.Attempt)
	}

	h.deletePod(pod)
	h.reconcile(id)
	if cr := h.run(id); cr.Status.Attempt != 2 || h.job(id, 2) == nil {
		t.Fatalf("the retry did not start once the pod was gone: attempt %d", cr.Status.Attempt)
	}
}

// TestARetryDoesNotWaitForeverForAPodThatWillNotGo. A pod on a node that died
// stays Terminating until somebody removes the node, and a run must not wait
// for that.
func TestARetryDoesNotWaitForeverForAPodThatWillNotGo(t *testing.T) {
	h := newHarness(t)
	id := h.Backend.Enqueue(sampleSpec())
	h.poll()
	h.reconcile(id)
	h.podWaiting(h.startPod(id, 1), "ImagePullBackOff")
	h.Clock.Advance(11 * time.Minute)
	h.reconcile(id)

	h.Clock.Advance(5 * time.Minute)
	h.reconcile(id)
	if cr := h.run(id); cr.Status.Attempt != 2 || h.job(id, 2) == nil {
		t.Fatalf("the retry is still waiting for a pod that will not go: attempt %d", cr.Status.Attempt)
	}
}
