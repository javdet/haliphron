// Package rolemanifest keeps the AgentRole manifests of the controller's own
// namespace and the installation's roles saying the same thing.
//
// The controller decides nothing about a role. It sends what a manifest says and
// the revision it last recorded for it; the control plane validates the spec,
// and where both sides changed it says which one stands (section 10c of
// docs/contracts/cluster-api.md). What is done here is the cluster's half:
// writing the role back into a manifest the API overtook, deleting a manifest
// whose role was deleted, holding a deleted manifest until its role is settled,
// and saying all of it in the status.
//
// Nothing is remembered between reconciliations. The recorded revision is in the
// status, and every sync may be repeated: an equal spec changes nothing.
//
// A spec is never logged, and neither is an error that quotes one: a role holds
// a system prompt and env values.
package rolemanifest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	agentrunv1alpha1 "github.com/automagicops/haliphron/api/agentrun/v1alpha1"
	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	"github.com/automagicops/haliphron/controller/clusterapi"
)

// +kubebuilder:rbac:groups=haliphron.io,resources=agentroles,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=haliphron.io,resources=agentroles/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=haliphron.io,resources=agentroles/finalizers,verbs=update

// retryRefused is how soon a manifest the control plane refused is sent again.
// Most refusals end with an edit of the manifest, which needs no timer; the
// timer is for the ones that end elsewhere — a secret stored, a cluster named as
// the role source.
const retryRefused = 5 * time.Minute

// retryConflict follows a write that lost to another writer of the manifest.
const retryConflict = time.Second

// API is the part of the Cluster API this package uses.
type API interface {
	SyncRole(ctx context.Context, name string, req clusterv1.RoleSyncRequest) (*clusterv1.RoleSyncResponse, error)
	WithdrawRole(ctx context.Context, name string, req clusterv1.RoleWithdrawRequest) (*clusterv1.RoleWithdrawResponse, error)
}

// Config is what a Reconciler needs from outside.
type Config struct {
	Client client.Client
	API    API
	// Namespace is the controller's own, the only one read. Not the agents':
	// whoever may write a manifest here is an admin as far as roles go.
	Namespace string
	Recorder  record.EventRecorder
	Log       *slog.Logger
}

// Reconciler reconciles AgentRole objects.
type Reconciler struct {
	cfg Config
	// changed carries the manifests a heartbeat found out of date.
	changed chan event.GenericEvent
}

// New builds a reconciler.
func New(cfg Config) *Reconciler {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Reconciler{cfg: cfg, changed: make(chan event.GenericEvent, 1024)}
}

// newObject is an AgentRole read as a document rather than as a struct: a role
// may carry keys this build does not know, and a typed round trip would drop
// them from what is sent up.
func newObject() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(agentrunv1alpha1.GroupVersion.WithKind("AgentRole"))
	return u
}

// SetupWithManager wires the watch and the heartbeat's channel. Status writes
// do not come back as work: only a change of the generation, of the deletion
// mark or of the deletion policy does.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	own := predicate.NewPredicateFuncs(func(o client.Object) bool { return o.GetNamespace() == r.cfg.Namespace })
	return ctrl.NewControllerManagedBy(mgr).
		Named("agentrole").
		For(newObject(), builder.WithPredicates(own, predicate.Or(
			predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		WatchesRawSource(source.Channel(r.changed, &handler.EnqueueRequestForObject{})).
		Complete(r)
}

// ObserveRevisions takes the revisions a heartbeat carried and queues every
// manifest whose recorded one differs: the role was changed or deleted through
// the API. It decides nothing itself — the sync does — so a stale heartbeat
// costs a request and no more.
func (r *Reconciler) ObserveRevisions(ctx context.Context, revisions map[string]int64) {
	for _, obj := range r.outdated(ctx, revisions) {
		select {
		case r.changed <- event.GenericEvent{Object: obj}:
		default:
			// The next heartbeat says it again.
			return
		}
	}
}

func (r *Reconciler) outdated(ctx context.Context, revisions map[string]int64) []client.Object {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(agentrunv1alpha1.GroupVersion.WithKind("AgentRoleList"))
	if err := r.cfg.Client.List(ctx, list, client.InNamespace(r.cfg.Namespace)); err != nil {
		r.cfg.Log.Warn("list role manifests", "error", err)
		return nil
	}
	var out []client.Object
	for i := range list.Items {
		obj := &list.Items[i]
		status := statusOf(obj)
		synced := meta.FindStatusCondition(status.Conditions, agentrunv1alpha1.ConditionSynced)
		reason := ""
		if synced != nil {
			reason = synced.Reason
		}
		switch {
		case reason == agentrunv1alpha1.ReasonNotRoleSource:
			// Revisions come only to the role source, so it is one now.
			out = append(out, obj)
		case reason == agentrunv1alpha1.ReasonRoleNotRepresentable:
			// Known to differ, and left to the timer.
		case status.Revision != revisions[obj.GetName()]:
			out = append(out, obj)
		}
	}
	return out
}

// Reconcile settles one manifest.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Namespace != r.cfg.Namespace {
		return ctrl.Result{}, nil
	}
	obj := newObject()
	if err := r.cfg.Client.Get(ctx, req.NamespacedName, obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	var (
		result ctrl.Result
		err    error
	)
	if !obj.GetDeletionTimestamp().IsZero() {
		err = r.withdraw(ctx, obj)
	} else {
		result, err = r.sync(ctx, obj)
	}
	if apierrors.IsConflict(err) {
		// Somebody wrote the manifest meanwhile. What was decided was about
		// the object before that.
		return ctrl.Result{RequeueAfter: retryConflict}, nil
	}
	return result, client.IgnoreNotFound(err)
}

func (r *Reconciler) sync(ctx context.Context, obj *unstructured.Unstructured) (ctrl.Result, error) {
	// Before the first sync, not after: from then on the role may be this
	// manifest's, and a deletion has to be told.
	if !controllerutil.ContainsFinalizer(obj, agentrunv1alpha1.FinalizerRole) {
		before := obj.DeepCopy()
		controllerutil.AddFinalizer(obj, agentrunv1alpha1.FinalizerRole)
		if err := r.patch(ctx, obj, before); err != nil {
			return ctrl.Result{}, err
		}
	}
	spec, err := json.Marshal(obj.Object["spec"])
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("rolemanifest: encode %s: %w", obj.GetName(), err)
	}
	status := statusOf(obj)

	resp, err := r.cfg.API.SyncRole(ctx, obj.GetName(),
		clusterv1.RoleSyncRequest{Spec: spec, BaseRevision: status.Revision})
	if err != nil {
		return r.syncFailed(ctx, obj, err)
	}

	switch resp.Outcome {
	case clusterv1.RoleApplied, clusterv1.RoleUnchanged:
		reason, message := agentrunv1alpha1.ReasonRoleApplied, "the role says what this manifest says"
		if held := meta.FindStatusCondition(status.Conditions, agentrunv1alpha1.ConditionSynced); held != nil &&
			resp.Outcome == clusterv1.RoleUnchanged && resp.Revision == status.Revision &&
			held.Status == metav1.ConditionTrue {
			// The pass that follows the rewrite of a manifest finds the two
			// equal. Why they are is still the rewrite, until something changes.
			reason, message = held.Reason, held.Message
		}
		return ctrl.Result{}, r.settle(ctx, obj, resp.Revision, metav1.ConditionTrue, reason, message)

	case clusterv1.RoleSuperseded:
		return r.rewrite(ctx, obj, resp)

	case clusterv1.RoleDeleted:
		r.event(obj, corev1.EventTypeNormal, "RoleDeleted", "the role was deleted through the API; deleting its manifest")
		uid, version := obj.GetUID(), obj.GetResourceVersion()
		return ctrl.Result{}, r.cfg.Client.Delete(ctx, obj,
			client.Preconditions{UID: &uid, ResourceVersion: &version})
	}
	r.cfg.Log.Warn("the control plane answered a role sync with an outcome this controller does not know",
		"role", obj.GetName(), "outcome", resp.Outcome)
	return ctrl.Result{RequeueAfter: retryRefused}, nil
}

// rewrite puts the role, as it was saved through the API, into the manifest.
//
// The write is tried dry first. A CRD older than the role, or stricter than the
// API, would refuse the spec or silently drop a key of it — and a manifest
// missing the key would be sent up as a change and take it from the role too.
func (r *Reconciler) rewrite(ctx context.Context, obj *unstructured.Unstructured,
	resp *clusterv1.RoleSyncResponse) (ctrl.Result, error) {

	var spec map[string]any
	if err := utiljson.Unmarshal(resp.Spec, &spec); err != nil {
		return ctrl.Result{}, fmt.Errorf("rolemanifest: the control plane sent no usable spec for %s", obj.GetName())
	}
	// The API server refuses a null where the schema has a type, and to the
	// role a null and an absent key are the same.
	dropNulls(spec)

	target := obj.DeepCopy()
	target.Object["spec"] = runtime.DeepCopyJSONValue(spec)
	trial := target.DeepCopy()
	err := r.cfg.Client.Update(ctx, trial, client.DryRunAll)
	switch {
	case apierrors.IsInvalid(err):
		return r.notRepresentable(ctx, obj, "the AgentRole schema does not admit it")
	case err != nil:
		return ctrl.Result{}, err
	case !reflect.DeepEqual(normal(trial.Object["spec"]), normal(spec)):
		return r.notRepresentable(ctx, obj, "it has fields the AgentRole schema does not know; upgrade the CRD")
	}
	if err := r.cfg.Client.Update(ctx, target); err != nil {
		return ctrl.Result{}, err
	}
	r.cfg.Log.Info("role manifest rewritten from the API", "role", obj.GetName(), "revision", resp.Revision)
	r.event(obj, corev1.EventTypeNormal, agentrunv1alpha1.ReasonRoleOverridden,
		"the role was changed through the API; the manifest was rewritten to match")
	return ctrl.Result{}, r.settle(ctx, target, resp.Revision, metav1.ConditionTrue,
		agentrunv1alpha1.ReasonRoleOverridden,
		"the role was changed through the API and this manifest was rewritten to match; "+
			"change it in its repository too, or the next apply puts the old spec back")
}

func (r *Reconciler) notRepresentable(ctx context.Context, obj *unstructured.Unstructured, why string) (ctrl.Result, error) {
	return ctrl.Result{RequeueAfter: retryRefused}, r.settle(ctx, obj, -1, metav1.ConditionFalse,
		agentrunv1alpha1.ReasonRoleNotRepresentable,
		"the role was changed through the API to a spec this manifest cannot hold: "+why+
			". The role stands; to go back to the manifest, change the role through the API, or delete the "+
			"manifest with the orphan deletion policy and create it again")
}

// syncFailed says in the status why the manifest is not in effect. The API's
// Problem carries an action, and the refusals that need a person are told from
// the failures that need time by it.
func (r *Reconciler) syncFailed(ctx context.Context, obj *unstructured.Unstructured, err error) (ctrl.Result, error) {
	if p, ok := clusterapi.ProblemOf(err); ok && p.Action == clusterv1.ActionFatal {
		reason, message := agentrunv1alpha1.ReasonControlPlane, p.Error()
		switch p.Code {
		case clusterv1.CodeInvalidRole:
			reason, message = agentrunv1alpha1.ReasonRoleInvalid, p.Detail
		case clusterv1.CodeNotRoleSource:
			reason, message = agentrunv1alpha1.ReasonNotRoleSource,
				"an admin has to name this cluster as the role source: Clusters in the UI, or "+
					"PATCH /api/v1/clusters/{id} with role_source"
		}
		// The reason and not the message, which may quote the spec.
		r.cfg.Log.Warn("a role manifest is not in effect", "role", obj.GetName(), "reason", reason)
		return ctrl.Result{RequeueAfter: retryRefused},
			r.settle(ctx, obj, -1, metav1.ConditionFalse, reason, message)
	}
	// Returned whatever the status write does: it is what brings the retry,
	// with backoff.
	return ctrl.Result{}, errors.Join(err, r.settle(ctx, obj, -1, metav1.ConditionUnknown,
		agentrunv1alpha1.ReasonControlPlane, "the control plane could not be asked; retrying"))
}

// withdraw settles the deletion of a manifest and lets the object go. While the
// control plane is unreachable the object stays, which keeps the role.
func (r *Reconciler) withdraw(ctx context.Context, obj *unstructured.Unstructured) error {
	if !controllerutil.ContainsFinalizer(obj, agentrunv1alpha1.FinalizerRole) {
		return nil
	}
	spec, err := json.Marshal(obj.Object["spec"])
	if err != nil {
		return fmt.Errorf("rolemanifest: encode %s: %w", obj.GetName(), err)
	}
	resp, err := r.cfg.API.WithdrawRole(ctx, obj.GetName(), clusterv1.RoleWithdrawRequest{
		Spec: spec, BaseRevision: statusOf(obj).Revision,
		Orphan: obj.GetAnnotations()[agentrunv1alpha1.AnnotationRoleDeletionPolicy] == agentrunv1alpha1.RoleDeletionOrphan,
	})
	if err != nil {
		p, ok := clusterapi.ProblemOf(err)
		if !ok || p.Code != clusterv1.CodeNotRoleSource && p.Code != clusterv1.CodeClusterRevoked {
			return err
		}
		// A cluster that is not the role source holds no role to settle.
	} else {
		r.cfg.Log.Info("role manifest withdrawn", "role", obj.GetName(), "outcome", resp.Outcome)
	}
	before := obj.DeepCopy()
	controllerutil.RemoveFinalizer(obj, agentrunv1alpha1.FinalizerRole)
	return r.patch(ctx, obj, before)
}

// patch writes metadata under an optimistic lock: a list of finalizers is
// replaced whole.
func (r *Reconciler) patch(ctx context.Context, obj, before *unstructured.Unstructured) error {
	return r.cfg.Client.Patch(ctx, obj, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

// settle records what came of a sync. A negative revision keeps the recorded
// one: nothing was agreed.
func (r *Reconciler) settle(ctx context.Context, obj *unstructured.Unstructured, revision int64,
	state metav1.ConditionStatus, reason, message string) error {

	status := statusOf(obj)
	before := obj.DeepCopy()
	if revision >= 0 {
		status.Revision = revision
	}
	status.ObservedGeneration = obj.GetGeneration()
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type: agentrunv1alpha1.ConditionSynced, Status: state, Reason: reason, Message: bounded(message),
		ObservedGeneration: obj.GetGeneration(),
	})
	encoded, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&status)
	if err != nil {
		return fmt.Errorf("rolemanifest: encode the status of %s: %w", obj.GetName(), err)
	}
	obj.Object["status"] = encoded
	if reflect.DeepEqual(before.Object["status"], obj.Object["status"]) {
		return nil
	}
	return r.cfg.Client.Status().Patch(ctx, obj, client.MergeFrom(before))
}

func statusOf(obj *unstructured.Unstructured) agentrunv1alpha1.AgentRoleStatus {
	var status agentrunv1alpha1.AgentRoleStatus
	raw, _, _ := unstructured.NestedMap(obj.Object, "status")
	// A status this build cannot read is an object never synced: the sync that
	// follows writes it again.
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &status); err != nil {
		return agentrunv1alpha1.AgentRoleStatus{}
	}
	return status
}

func (r *Reconciler) event(obj client.Object, kind, reason, message string) {
	if r.cfg.Recorder != nil {
		r.cfg.Recorder.Event(obj, kind, reason, message)
	}
}

// bounded keeps a message inside metav1.Condition's limit.
func bounded(message string) string {
	const max = 1024
	if len(message) <= max {
		return message
	}
	return string([]rune(message[:max-4])) + "…"
}

func dropNulls(m map[string]any) {
	for k, v := range m {
		switch v := v.(type) {
		case nil:
			delete(m, k)
		case map[string]any:
			dropNulls(v)
		case []any:
			for _, item := range v {
				if nested, ok := item.(map[string]any); ok {
					dropNulls(nested)
				}
			}
		}
	}
}

// normal is a document as JSON reads it back, so that an int64 and a float64 of
// one value compare equal.
func normal(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out any
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}
