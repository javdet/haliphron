package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	agentrunv1alpha1 "github.com/automagicops/haliphron/api/agentrun/v1alpha1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/controller/rolemanifest"
)

// AgentRole manifests, from the cluster's side: against a real API server, which
// is the only thing that prunes, validates and merges, and the fake control
// plane, which decides who wins.

// roles is the manifest half of a controller.
type roles struct {
	*harness
	rec *rolemanifest.Reconciler
}

func newRoles(t *testing.T) *roles {
	t.Helper()
	h := newHarness(t)
	h.Backend.SetRoleSource(h.ClusterID)
	return &roles{harness: h, rec: rolemanifest.New(rolemanifest.Config{
		Client: h.K8s, API: h.API, Namespace: h.Namespace,
	})}
}

// manifest is an AgentRole as a repository holds it: a document, whose keys the
// Go type may not know.
func (r *roles) manifest(name, spec string) *unstructured.Unstructured {
	r.t.Helper()
	var parsed map[string]any
	if err := json.Unmarshal([]byte(spec), &parsed); err != nil {
		r.t.Fatal(err)
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "haliphron.io/v1alpha1", "kind": "AgentRole",
		"metadata": map[string]any{"name": name, "namespace": r.Namespace},
		"spec":     parsed,
	}}
	return u
}

// apply is kubectl apply --server-side --force-conflicts, which is how a GitOps
// tool applies.
func (r *roles) apply(name, spec string) {
	r.t.Helper()
	err := r.K8s.Patch(r.ctx, r.manifest(name, spec), client.Apply, client.FieldOwner("gitops"), client.ForceOwnership)
	if err != nil {
		r.t.Fatalf("apply %s: %v", name, err)
	}
}

func (r *roles) reconcile(name string) {
	r.t.Helper()
	if _, err := r.rec.Reconcile(r.ctx, r.request(name)); err != nil {
		r.t.Fatalf("reconcile %s: %v", name, err)
	}
}

func (r *roles) request(name string) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Namespace: r.Namespace, Name: name}}
}

func (r *roles) get(name string) (*agentrunv1alpha1.AgentRole, bool) {
	r.t.Helper()
	var out agentrunv1alpha1.AgentRole
	err := r.K8s.Get(r.ctx, client.ObjectKey{Namespace: r.Namespace, Name: name}, &out)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return &out, true
}

func (r *roles) expect(name string, status metav1.ConditionStatus, reason string) *agentrunv1alpha1.AgentRole {
	r.t.Helper()
	cr, ok := r.get(name)
	if !ok {
		r.t.Fatalf("the manifest %s is gone", name)
	}
	synced := meta.FindStatusCondition(cr.Status.Conditions, agentrunv1alpha1.ConditionSynced)
	if synced == nil || synced.Status != status || synced.Reason != reason {
		r.t.Fatalf("Synced is %+v, want %s %s", synced, status, reason)
	}
	if cr.Status.ObservedGeneration != cr.Generation {
		r.t.Errorf("the status speaks of generation %d, the manifest is at %d", cr.Status.ObservedGeneration, cr.Generation)
	}
	return cr
}

func (r *roles) model(name string) string {
	r.t.Helper()
	raw, _, ok := r.Backend.Role(name)
	if !ok {
		return ""
	}
	var spec runv1.RoleSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		r.t.Fatal(err)
	}
	return spec.Model
}

func (r *roles) delete(name string) {
	r.t.Helper()
	if err := r.K8s.Delete(r.ctx, r.manifest(name, `{}`)); err != nil {
		r.t.Fatal(err)
	}
}

func TestAManifestBecomesTheRoleAndAChangeOfItFollows(t *testing.T) {
	r := newRoles(t)
	r.apply("coder", `{"agent":"claude-code","model":"m1","fromTheFuture":{"a":1},
		"plugins":{"trustRepositorySources":true,"alsoNew":"x"}}`)
	r.reconcile("coder")
	r.expect("coder", metav1.ConditionTrue, agentrunv1alpha1.ReasonRoleApplied)
	raw, revision, _ := r.Backend.Role("coder")
	for _, want := range []string{"fromTheFuture", "alsoNew"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("a key this build does not know was lost on the way up: %s", raw)
		}
	}
	if strings.Count(string(raw), ":") != 7 {
		t.Errorf("the role holds something the manifest does not say: %s", raw)
	}
	if cr, _ := r.get("coder"); cr.Status.Revision != revision {
		t.Errorf("recorded revision %d, want %d", cr.Status.Revision, revision)
	}

	r.reconcile("coder")
	if _, again, _ := r.Backend.Role("coder"); again != revision {
		t.Errorf("an unchanged manifest wrote the role again: revision %d, then %d", revision, again)
	}

	r.apply("coder", `{"model":"m2"}`)
	r.reconcile("coder")
	r.expect("coder", metav1.ConditionTrue, agentrunv1alpha1.ReasonRoleApplied)
	if got := r.model("coder"); got != "m2" {
		t.Errorf("the role's model is %q, want m2", got)
	}
}

func TestARoleSavedThroughTheAPIRewritesItsManifestUntilTheRepositoryPutsItBack(t *testing.T) {
	r := newRoles(t)
	r.apply("coder", `{"model":"m1"}`)
	r.reconcile("coder")

	// An explicit null is what a client sends for "none"; the API server would
	// refuse it.
	r.Backend.PutRole("coder", `{"model":"by-admin","maxTurns":7,"image":null,"toolPolicy":{"deny":["WebFetch"]}}`)
	r.reconcile("coder")
	cr := r.expect("coder", metav1.ConditionTrue, agentrunv1alpha1.ReasonRoleOverridden)
	if cr.Spec.Model != "by-admin" || cr.Spec.MaxTurns != 7 || cr.Spec.ToolPolicy == nil {
		t.Errorf("the manifest says %+v, want the role as the admin saved it", cr.Spec)
	}
	// The pass its own write brings changes neither the role nor the reason.
	r.reconcile("coder")
	r.expect("coder", metav1.ConditionTrue, agentrunv1alpha1.ReasonRoleOverridden)
	if got := r.model("coder"); got != "by-admin" {
		t.Errorf("the role's model is %q after the rewrite, want by-admin", got)
	}

	// Applied from the repository again, the old spec replaces the new one
	// whole: the spec is atomic, so a field only the admin added goes too.
	r.apply("coder", `{"model":"m1"}`)
	r.reconcile("coder")
	cr = r.expect("coder", metav1.ConditionTrue, agentrunv1alpha1.ReasonRoleApplied)
	if cr.Spec.ToolPolicy != nil || cr.Spec.MaxTurns != 0 {
		t.Errorf("fields added through the API outlived the apply: %+v", cr.Spec)
	}
	if raw, _, _ := r.Backend.Role("coder"); strings.Contains(string(raw), "WebFetch") || r.model("coder") != "m1" {
		t.Errorf("the role is %s, want the repository's", raw)
	}
}

// An empty canStart starts nothing and an absent one starts anything, so the
// empty list has to come through the API server and back.
func TestAnEmptyCanStartIsNotLostBetweenTheManifestAndTheRole(t *testing.T) {
	r := newRoles(t)
	r.apply("reviewer", `{"canStart":[]}`)
	r.reconcile("reviewer")
	if raw, _, _ := r.Backend.Role("reviewer"); !strings.Contains(strings.ReplaceAll(string(raw), " ", ""), `"canStart":[]`) {
		t.Errorf("the role is %s", raw)
	}

	r.Backend.PutRole("reviewer", `{"model":"by-admin","canStart":[]}`)
	r.reconcile("reviewer")
	if cr := r.expect("reviewer", metav1.ConditionTrue, agentrunv1alpha1.ReasonRoleOverridden); cr.Spec.CanStart == nil {
		t.Errorf("the manifest lost the empty list: %+v", cr.Spec)
	}
}

func TestWhenBothChangedTheAPIWins(t *testing.T) {
	r := newRoles(t)
	r.apply("coder", `{"model":"m1"}`)
	r.reconcile("coder")
	r.Backend.PutRole("coder", `{"model":"by-admin"}`)
	r.apply("coder", `{"model":"m2"}`)
	r.reconcile("coder")
	if cr := r.expect("coder", metav1.ConditionTrue, agentrunv1alpha1.ReasonRoleOverridden); cr.Spec.Model != "by-admin" {
		t.Errorf("the manifest says %q", cr.Spec.Model)
	}
}

func TestARefusedManifestSaysWhyAndLeavesTheRole(t *testing.T) {
	r := newRoles(t)
	r.apply("coder", `{"model":"m1"}`)
	r.reconcile("coder")
	r.apply("coder", `{"model":"refused"}`)
	r.reconcile("coder")
	cr := r.expect("coder", metav1.ConditionFalse, agentrunv1alpha1.ReasonRoleInvalid)
	if message := cr.Status.Conditions[0].Message; !strings.Contains(message, "model:") {
		t.Errorf("the refusal does not name the field: %q", message)
	}
	if got := r.model("coder"); got != "m1" {
		t.Errorf("the role's model is %q, want the last good one", got)
	}
	// And an admin's save still reaches it.
	r.Backend.PutRole("coder", `{"model":"by-admin"}`)
	r.reconcile("coder")
	r.expect("coder", metav1.ConditionTrue, agentrunv1alpha1.ReasonRoleOverridden)
}

// A role the schema refuses or would prune is left standing, and the manifest
// is left alone: written back short, it would be sent up as a change and take
// the missing key from the role.
func TestARoleTheSchemaCannotHoldIsReportedAndNotTruncated(t *testing.T) {
	for name, saved := range map[string]string{
		"refused": `{"model":"by-admin","permissionMode":"whatever"}`,
		"pruned":  `{"model":"by-admin","mcpServers":[{"name":"x","transport":"http","url":"http://x","newKey":1}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newRoles(t)
			r.apply("coder", `{"model":"m1"}`)
			r.reconcile("coder")
			r.Backend.PutRole("coder", saved)
			r.reconcile("coder")
			r.reconcile("coder")
			if cr := r.expect("coder", metav1.ConditionFalse, agentrunv1alpha1.ReasonRoleNotRepresentable); cr.Spec.Model != "m1" {
				t.Errorf("the manifest was half rewritten: %+v", cr.Spec)
			}
			if raw, _, _ := r.Backend.Role("coder"); string(raw) != saved {
				t.Errorf("the role became %s", raw)
			}
		})
	}
}

func TestDeletingAManifestSettlesItsRole(t *testing.T) {
	r := newRoles(t)
	for _, name := range []string{"goes", "stays"} {
		r.apply(name, `{"model":"m1"}`)
		r.reconcile(name)
	}
	stays, _ := r.get("stays")
	stays.Annotations = map[string]string{agentrunv1alpha1.AnnotationRoleDeletionPolicy: agentrunv1alpha1.RoleDeletionOrphan}
	if err := r.K8s.Update(r.ctx, stays); err != nil {
		t.Fatal(err)
	}

	// A control plane that does not answer keeps the manifest, and so the role.
	r.delete("goes")
	r.Backend.SetUnavailable(true)
	if _, err := r.rec.Reconcile(r.ctx, r.request("goes")); err == nil {
		t.Error("a withdrawal nobody answered was taken for done")
	}
	if _, held := r.get("goes"); !held {
		t.Fatal("the manifest went before its role was settled")
	}
	r.Backend.SetUnavailable(false)

	r.reconcile("goes")
	r.delete("stays")
	r.reconcile("stays")
	for _, name := range []string{"goes", "stays"} {
		if _, held := r.get(name); held {
			t.Errorf("the manifest %s is still held", name)
		}
	}
	if r.model("goes") != "" {
		t.Error("the role outlived its manifest")
	}
	if r.model("stays") == "" {
		t.Error("the orphan policy did not keep the role")
	}
}

func TestARoleDeletedThroughTheAPIDeletesItsManifest(t *testing.T) {
	r := newRoles(t)
	r.apply("coder", `{"model":"m1"}`)
	r.reconcile("coder")
	r.Backend.DeleteRole("coder")
	r.reconcile("coder") // deletes the object, which its finalizer holds
	r.reconcile("coder")
	if _, held := r.get("coder"); held {
		t.Error("the manifest outlived its role")
	}
	if r.model("coder") != "" {
		t.Error("the role came back")
	}
}

func TestAClusterThatIsNotTheRoleSourceWritesNothingAndHoldsNothing(t *testing.T) {
	r := newRoles(t)
	r.Backend.SetRoleSource("")
	r.apply("coder", `{"model":"m1"}`)
	r.reconcile("coder")
	r.expect("coder", metav1.ConditionFalse, agentrunv1alpha1.ReasonNotRoleSource)
	if r.model("coder") != "" {
		t.Error("the role was written")
	}
	r.delete("coder")
	r.reconcile("coder")
	if _, held := r.get("coder"); held {
		t.Error("a manifest with no role to settle cannot be deleted")
	}

	// Elsewhere than in the controller's namespace it is not read at all.
	if _, err := r.rec.Reconcile(r.ctx, ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: "default", Name: "coder"}}); err != nil {
		t.Errorf("a manifest in another namespace: %v", err)
	}
}

// The wiring: a manager, its watch and the heartbeat, with nobody calling
// Reconcile by hand.
func TestTheWatchAndTheHeartbeatCarryChangesBothWays(t *testing.T) {
	r := newRoles(t)
	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:  scheme,
		Cache:   cache.Options{DefaultNamespaces: map[string]cache.Config{r.Namespace: {}}},
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := rolemanifest.New(rolemanifest.Config{Client: mgr.GetClient(), API: r.API, Namespace: r.Namespace})
	if err := rec.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	r.Reporter.Roles = rec
	ctx, stop := context.WithCancel(r.ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = mgr.Start(ctx) }()
	t.Cleanup(func() { stop(); <-done })

	eventually := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if ok() {
				return
			}
		}
		t.Fatalf("never happened: %s", what)
	}
	beat := func() {
		if err := r.Reporter.Beat(ctx); err != nil {
			t.Fatalf("heartbeat: %v", err)
		}
	}

	r.apply("coder", `{"model":"m1"}`)
	eventually("the manifest became a role", func() bool { return r.model("coder") == "m1" })
	eventually("its revision was recorded", func() bool { cr, _ := r.get("coder"); return cr.Status.Revision != 0 })

	r.Backend.PutRole("coder", `{"model":"by-admin"}`)
	eventually("the API's change reached the manifest", func() bool {
		beat()
		cr, _ := r.get("coder")
		return cr.Spec.Model == "by-admin"
	})
	r.apply("coder", `{"model":"m2"}`)
	eventually("the repository's version came back", func() bool { return r.model("coder") == "m2" })

	r.Backend.DeleteRole("coder")
	eventually("the role's deletion took the manifest", func() bool {
		beat()
		_, held := r.get("coder")
		return !held
	})
}
