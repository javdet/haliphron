package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"

	"github.com/automagicops/haliphron/controller/environments"
)

func goCatalog(t *testing.T) *environments.Catalog {
	t.Helper()
	c, err := environments.Parse(`[{"name": "go-1.24", "pvc": {"claimName": "env-go"}}]`, false)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// createClaim makes the environment's claim and, when bound, sets the phase a
// PV controller would: envtest runs none, so a claim stays Pending otherwise.
func (h *harness) createClaim(name string, bound bool) *corev1.PersistentVolumeClaim {
	h.t.Helper()
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.Namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadOnlyMany},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}
	if err := h.K8s.Create(h.ctx, pvc); err != nil {
		h.t.Fatalf("create claim: %v", err)
	}
	if bound {
		pvc.Status.Phase = corev1.ClaimBound
		if err := h.K8s.Status().Update(h.ctx, pvc); err != nil {
			h.t.Fatalf("bind claim: %v", err)
		}
	}
	return pvc
}

// TestARunGetsItsEnvironmentOnlyWhereTheClaimIsBound walks the whole path: the
// heartbeat reports what is bound, the backend issues only against that, and
// the Job mounts the claim read-only where the image looks for it.
func TestARunGetsItsEnvironmentOnlyWhereTheClaimIsBound(t *testing.T) {
	h := newHarness(t, withEnvironments(goCatalog(t)))
	pvc := h.createClaim("env-go", false)

	spec := sampleSpec()
	spec.Runtime.Environments = []runv1.EnvironmentRef{{Name: "go-1.24"}}
	id := h.Backend.Enqueue(spec)

	h.beat()
	if n := h.poll(); n != 0 {
		t.Fatalf("a run was issued to a cluster whose claim is not bound (%d leases)", n)
	}

	pvc.Status.Phase = corev1.ClaimBound
	if err := h.K8s.Status().Update(h.ctx, pvc); err != nil {
		t.Fatal(err)
	}
	h.beat()
	if n := h.poll(); n != 1 {
		t.Fatalf("the run was not issued once the claim was bound (%d leases)", n)
	}
	h.reconcile(id)

	job := h.job(id, 1)
	if job == nil {
		t.Fatal("no Job")
	}
	pod := job.Spec.Template.Spec
	var mount *corev1.VolumeMount
	for i, m := range pod.Containers[0].VolumeMounts {
		if m.MountPath == runv1.MountEnvironments+"/go-1.24" {
			mount = &pod.Containers[0].VolumeMounts[i]
		}
	}
	if mount == nil || !mount.ReadOnly {
		t.Fatalf("the environment is not mounted read-only: %+v", pod.Containers[0].VolumeMounts)
	}
	for _, v := range pod.Volumes {
		if v.Name == mount.Name && (v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != "env-go") {
			t.Errorf("the mount is not the catalogue's claim: %+v", v)
		}
	}
}

// TestAClaimGoneSinceTheHeartbeatIsRefusedNotLaunched: placement trusts the
// last heartbeat, and the claim can go in between. A Job created then waits in
// ContainerCreating for an hour; a refusal sends the run elsewhere now.
func TestAClaimGoneSinceTheHeartbeatIsRefusedNotLaunched(t *testing.T) {
	h := newHarness(t, withEnvironments(goCatalog(t)))
	pvc := h.createClaim("env-go", true)
	h.beat()

	if err := h.K8s.Delete(h.ctx, pvc); err != nil {
		t.Fatal(err)
	}
	spec := sampleSpec()
	spec.Runtime.Environments = []runv1.EnvironmentRef{{Name: "go-1.24"}}
	id := h.Backend.Enqueue(spec)
	h.poll()

	if _, err := h.runErr(id); err == nil {
		t.Fatal("an AgentRun was created for an environment whose claim is gone")
	}
	state, _ := h.Backend.RunState(id)
	if state.Status == clusterv1.StatusDispatched || len(state.Excluded) == 0 {
		t.Fatalf("the run was not refused and excluded: %+v", state)
	}
}
