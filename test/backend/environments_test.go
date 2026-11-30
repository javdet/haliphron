package backend

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/run"
)

// Environments: a role names prepared toolchains, the controller reports which
// it can mount, and a run goes only where all of its are.

// heartbeatEnvironments sends a heartbeat whose facts say what this cluster can
// mount. nil leaves the field out, which is "unchanged".
func (p *probe) heartbeatEnvironments(names *[]string) {
	p.t.Helper()
	var out clusterv1.HeartbeatResponse
	_, problem := p.post("/clusters/"+string(p.clusterID)+"/heartbeat", p.token(),
		clusterv1.HeartbeatRequest{
			FreeSlots: 10, CapacitySlots: 10, ReportComplete: true,
			Controller: &clusterv1.ControllerHealth{Version: p.version},
			Cluster:    &clusterv1.ClusterFacts{Environments: names},
		}, &out)
	if problem != nil {
		p.t.Fatalf("heartbeat: %+v", problem)
	}
}

// names is a reported list. Never nil, even empty: a nil slice is JSON null,
// which is "unchanged", and the point of [] is that it is not.
func names(n ...string) *[]string {
	out := append([]string{}, n...)
	return &out
}

func (h *harness) putGoRole() {
	h.t.Helper()
	if _, err := h.App.PutRole(context.Background(), "gopher",
		json.RawMessage(`{"environments": ["go-1.24", "terraform-1.9"]}`), "test"); err != nil {
		h.t.Fatalf("put role: %v", err)
	}
}

func withRole(name string) func(*run.SubmitRequest) {
	return func(req *run.SubmitRequest) { req.Role = name }
}

func (h *harness) clusterEnvironments(name string) []string {
	h.t.Helper()
	clusters, err := h.Store.ListClusters(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	for _, c := range clusters {
		if c.Name == name {
			return c.Environments
		}
	}
	h.t.Fatalf("no cluster %s", name)
	return nil
}

func TestARoleCarriesItsEnvironmentsIntoTheSpec(t *testing.T) {
	h := newHarness(t)
	h.putGoRole()
	p := newProbe(t, h, "east")
	p.heartbeatEnvironments(names("go-1.24", "terraform-1.9", "node-22"))
	admitted := h.Submit(withRole("gopher"))

	leases := p.leaseDeclaring(clusterv1.ControllerFeatures)
	if len(leases) != 1 || leases[0].RunID != admitted.ID {
		t.Fatalf("got %d lease(s)", len(leases))
	}
	got := runv1.EnvironmentNames(leases[0].Spec.Runtime.Environments)
	if len(got) != 2 || got[0] != "go-1.24" || got[1] != "terraform-1.9" {
		t.Errorf("the spec's environments are %v, want the role's in its order", got)
	}
}

// TestARunWaitsForAClusterThatHasEveryEnvironment: placed anywhere else, the
// run would be refused by the controller at best, and at worst — an older one
// — started without its toolchain.
func TestARunWaitsForAClusterThatHasEveryEnvironment(t *testing.T) {
	h := newHarness(t)
	h.putGoRole()
	partial := newProbe(t, h, "partial")
	partial.heartbeatEnvironments(names("go-1.24"))
	admitted := h.Submit(withRole("gopher"))

	if leases := partial.leaseDeclaring(clusterv1.ControllerFeatures); len(leases) != 0 {
		t.Fatalf("a cluster without terraform-1.9 was leased the run")
	}
	if r := h.Run(admitted.ID); r.Status != clusterv1.StatusQueued || r.ClusterID != "" {
		t.Fatalf("the run is %s on %q, want Queued and unplaced", r.Status, r.ClusterID)
	}

	full := newProbe(t, h, "full")
	full.heartbeatEnvironments(names("terraform-1.9", "go-1.24"))
	h.Sweep()
	if r := h.Run(admitted.ID); r.ClusterID != full.clusterID {
		t.Fatalf("the run was placed on %q, want the cluster that has both", r.ClusterID)
	}
	if leases := full.leaseDeclaring(clusterv1.ControllerFeatures); len(leases) != 1 {
		t.Fatalf("the cluster with both environments got %d lease(s)", len(leases))
	}
}

// TestAControllerThatDoesNotDeclareTheFeatureIsNotLeasedTheRun: a controller
// rolled back to a build without environments, while the backend still holds
// the list the newer one reported.
func TestAControllerThatDoesNotDeclareTheFeatureIsNotLeasedTheRun(t *testing.T) {
	h := newHarness(t)
	h.putGoRole()
	p := newProbe(t, h, "east")
	p.heartbeatEnvironments(names("go-1.24", "terraform-1.9"))
	h.Submit(withRole("gopher"))

	if leases := p.leaseDeclaring([]clusterv1.Feature{clusterv1.FeatureExtraRepos}); len(leases) != 0 {
		t.Fatal("a controller that does not mount environments was leased a run that needs them")
	}
	if leases := p.leaseDeclaring(clusterv1.ControllerFeatures); len(leases) != 1 {
		t.Fatal("the run was not leased once the feature was declared")
	}
}

// TestAnEmptyListIsAStatementAndAnAbsentOneIsNot: the last environment going
// away has to be reportable, and a controller that never heard of them must
// not erase what a newer one said.
func TestAnEmptyListIsAStatementAndAnAbsentOneIsNot(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "east")

	p.heartbeatEnvironments(names("go-1.24"))
	if got := h.clusterEnvironments("east"); len(got) != 1 || got[0] != "go-1.24" {
		t.Fatalf("after reporting go-1.24: %v", got)
	}
	p.heartbeatEnvironments(nil)
	if got := h.clusterEnvironments("east"); len(got) != 1 {
		t.Fatalf("a heartbeat without the field erased the list: %v", got)
	}
	p.heartbeatEnvironments(names())
	if got := h.clusterEnvironments("east"); len(got) != 0 {
		t.Fatalf("an empty list did not clear it: %v", got)
	}
}

// TestAMalformedListIsIgnoredAndTheHeartbeatStillCounts: the heartbeat renews
// every lease the cluster holds, and refusing it over a name would stop that.
func TestAMalformedListIsIgnoredAndTheHeartbeatStillCounts(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "east")
	p.heartbeatEnvironments(names("go-1.24"))
	p.heartbeatEnvironments(names("Go 1.24", "../etc"))
	if got := h.clusterEnvironments("east"); len(got) != 1 || got[0] != "go-1.24" {
		t.Fatalf("a malformed report replaced the list: %v", got)
	}
}

func TestARoleWithAnUnusableEnvironmentListIsRefused(t *testing.T) {
	h := newHarness(t)
	for name, spec := range map[string]string{
		"capital":  `{"environments": ["Go"]}`,
		"path":     `{"environments": ["../usr"]}`,
		"repeated": `{"environments": ["go", "go"]}`,
		"too-many": `{"environments": ["a","b","c","d","e","f","g","h","i"]}`,
	} {
		var invalid *run.InvalidRequestError
		if _, err := h.App.PutRole(context.Background(), "r-"+name, json.RawMessage(spec), "test"); !errors.As(err, &invalid) {
			t.Errorf("%s: %v", name, err)
		} else if !strings.HasPrefix(invalid.Field, "environments") {
			t.Errorf("%s: the refusal names %q", name, invalid.Field)
		}
	}
}
