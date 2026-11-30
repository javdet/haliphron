package environments

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestTheCatalogueIsRefusedWholeOnItsFirstDefect(t *testing.T) {
	cases := map[string]struct {
		raw          string
		imageVolumes bool
		want         string
	}{
		"not json":           {`go-1.24`, false, "not a JSON list"},
		"an unknown key":     {`[{"name":"go","hostPath":{"path":"/opt"}}]`, false, "unknown field"},
		"an invalid name":    {`[{"name":"Go","pvc":{"claimName":"c"}}]`, false, "lower-case"},
		"a path for a name":  {`[{"name":"../etc","pvc":{"claimName":"c"}}]`, false, "must start"},
		"a repeated name":    {`[{"name":"go","pvc":{"claimName":"a"}},{"name":"go","pvc":{"claimName":"b"}}]`, false, "twice"},
		"no source":          {`[{"name":"go"}]`, false, "no source"},
		"two sources":        {`[{"name":"go","pvc":{"claimName":"c"},"image":{"reference":"r"}}]`, true, "exclusive"},
		"an empty claim":     {`[{"name":"go","pvc":{"claimName":""}}]`, false, "claimName is empty"},
		"an image unenabled": {`[{"name":"go","image":{"reference":"r@sha256:x"}}]`, false, "image volumes enabled"},
		"an empty reference": {`[{"name":"go","image":{"reference":""}}]`, true, "reference is empty"},
		"a bad pull policy":  {`[{"name":"go","image":{"reference":"r","pullPolicy":"Sometimes"}}]`, true, "pullPolicy"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(tc.raw, tc.imageVolumes)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error mentioning %q", err, tc.want)
			}
		})
	}
}

func TestAnEmptyCatalogueIsNotAnError(t *testing.T) {
	for _, raw := range []string{"", "  ", "[]"} {
		c, err := Parse(raw, false)
		if err != nil || c.Len() != 0 {
			t.Fatalf("%q: %v %d", raw, err, c.Len())
		}
	}
	var nilCatalog *Catalog
	if _, ok := nilCatalog.Lookup("go"); ok || nilCatalog.Len() != 0 || nilCatalog.Names() != nil {
		t.Fatal("a nil catalogue is not empty")
	}
}

// TestOnlyABoundClaimIsReported: the heartbeat's list is what placement sends
// runs by, and a run sent to a claim that is not there waits in
// ContainerCreating until it is reported as an infrastructure failure.
func TestOnlyABoundClaimIsReported(t *testing.T) {
	c, err := Parse(`[
		{"name": "bound", "pvc": {"claimName": "env-bound"}},
		{"name": "pending", "pvc": {"claimName": "env-pending"}},
		{"name": "missing", "pvc": {"claimName": "env-missing"}},
		{"name": "image", "image": {"reference": "registry.example.com/env@sha256:abc"}}
	]`, true)
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	claim := func(name string, phase corev1.PersistentVolumeClaimPhase) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "agents"},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: phase},
		}
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(claim("env-bound", corev1.ClaimBound), claim("env-pending", corev1.ClaimPending)).
		WithStatusSubresource(&corev1.PersistentVolumeClaim{}).Build()

	ready, problems := Lister{Catalog: c, Reader: reader, Namespace: "agents"}.ReadyEnvironments(context.Background())
	if strings.Join(ready, ",") != "bound,image" {
		t.Errorf("ready %v, want bound and image", ready)
	}
	if len(problems) != 2 {
		t.Fatalf("problems %v, want the pending and the missing claim", problems)
	}
	joined := problems[0].Error() + " " + problems[1].Error()
	if !strings.Contains(joined, "not Bound") || !strings.Contains(joined, "does not exist") {
		t.Errorf("the problems do not say why: %s", joined)
	}

	why, err := c.Unusable(context.Background(), reader, "agents", "rust")
	if err != nil || !strings.Contains(why, "not configured") {
		t.Errorf("an unknown name: %q %v", why, err)
	}
}
