// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get

// Package environments is this cluster's catalogue of agent environments:
// prepared toolchains a role names, mounted read-only into the agent pod at
// runv1.MountEnvironments/<name>.
//
// A role holds only the name. What the name is here — a PersistentVolumeClaim
// in the agent namespace, an OCI image mounted as an image volume — is this
// cluster's fact, set by the operator in the chart, in the same way the agent
// namespace and the ServiceAccount are. Two consequences follow, and both are
// deliberate. The same role runs on clusters with different storage. And the
// control plane can never ask for a volume the operator did not list: the
// lease carries a name, the name is looked up here, and a name that is not
// here is a refused lease, never a guess at a claim.
package environments

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Entry is one environment as the chart declares it. Exactly one of PVC and
// Image is set.
type Entry struct {
	Name  string       `json:"name"`
	PVC   *PVCSource   `json:"pvc,omitempty"`
	Image *ImageSource `json:"image,omitempty"`
}

// PVCSource is a claim in the agent namespace. It is mounted read-only by
// every agent pod that names the environment, on whichever node it lands, so
// in a cluster of more than one node it has to be ReadOnlyMany or
// ReadWriteMany. That is the operator's to provide; this side checks only
// that the claim exists and is bound.
type PVCSource struct {
	ClaimName string `json:"claimName"`
}

// ImageSource is an OCI image mounted as a Kubernetes image volume. It needs
// the ImageVolume feature on the API server and the kubelet, and a container
// runtime that implements it; see Catalog.ImageVolumes.
type ImageSource struct {
	// Reference should be pinned by digest. A moving tag is an environment
	// that changes between two attempts of one run.
	Reference string `json:"reference"`
	// PullPolicy is Always, IfNotPresent or Never; empty is the cluster's
	// default for the reference.
	PullPolicy string `json:"pullPolicy,omitempty"`
	// PullSecrets are added to the pod's imagePullSecrets. An image volume is
	// pulled with the pod's secrets; there is no per-volume secret.
	PullSecrets []string `json:"pullSecrets,omitempty"`
}

// Catalog is the parsed, validated list. The zero value and nil are an empty
// catalogue.
type Catalog struct {
	byName map[string]Entry
	names  []string
}

// Parse reads the chart's JSON list. It refuses the whole list on the first
// defect — an invalid or repeated name, no source or two, an image entry when
// image volumes are not enabled — because a controller that starts with part
// of its catalogue is one that reports environments it was not configured
// with, or quietly lacks one it was.
//
// imageVolumes is the operator's statement that this cluster mounts image
// volumes. It cannot be detected: an API server with the feature gate off
// drops the field from a pod without an error, and the pod starts without the
// toolchain. An explicit switch is what keeps that from being the default.
func Parse(raw string, imageVolumes bool) (*Catalog, error) {
	c := &Catalog{byName: map[string]Entry{}}
	if strings.TrimSpace(raw) == "" {
		return c, nil
	}
	var entries []Entry
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&entries); err != nil {
		return nil, fmt.Errorf("environments: not a JSON list of {name, pvc | image}: %w", err)
	}
	for i, e := range entries {
		if err := runv1.EnvironmentName(e.Name); err != nil {
			return nil, fmt.Errorf("environments[%d]: %w", i, err)
		}
		if _, dup := c.byName[e.Name]; dup {
			return nil, fmt.Errorf("environments[%d]: %q is listed twice", i, e.Name)
		}
		switch {
		case e.PVC != nil && e.Image != nil:
			return nil, fmt.Errorf("environments[%d] %q: pvc and image are exclusive", i, e.Name)
		case e.PVC != nil:
			if e.PVC.ClaimName == "" {
				return nil, fmt.Errorf("environments[%d] %q: pvc.claimName is empty", i, e.Name)
			}
		case e.Image != nil:
			if !imageVolumes {
				return nil, fmt.Errorf("environments[%d] %q: an image environment needs image volumes enabled "+
					"(the cluster's ImageVolume feature); without it the API server drops the volume silently", i, e.Name)
			}
			if e.Image.Reference == "" {
				return nil, fmt.Errorf("environments[%d] %q: image.reference is empty", i, e.Name)
			}
			switch corev1.PullPolicy(e.Image.PullPolicy) {
			case "", corev1.PullAlways, corev1.PullIfNotPresent, corev1.PullNever:
			default:
				return nil, fmt.Errorf("environments[%d] %q: image.pullPolicy %q is not Always, IfNotPresent or Never",
					i, e.Name, e.Image.PullPolicy)
			}
		default:
			return nil, fmt.Errorf("environments[%d] %q: names no source; set pvc or image", i, e.Name)
		}
		c.byName[e.Name] = e
		c.names = append(c.names, e.Name)
	}
	sort.Strings(c.names)
	return c, nil
}

// Lookup returns the entry for a name.
func (c *Catalog) Lookup(name string) (Entry, bool) {
	if c == nil {
		return Entry{}, false
	}
	e, ok := c.byName[name]
	return e, ok
}

// Names lists every configured environment, sorted.
func (c *Catalog) Names() []string {
	if c == nil {
		return nil
	}
	return append([]string(nil), c.names...)
}

// Len is how many environments are configured.
func (c *Catalog) Len() int {
	if c == nil {
		return 0
	}
	return len(c.names)
}

// Unusable explains why one environment cannot be mounted now. Empty means it
// can: an image entry always can, as far as this side can know; a claim can
// when it exists and is bound.
func (c *Catalog) Unusable(ctx context.Context, reader client.Reader, namespace, name string) (string, error) {
	e, ok := c.Lookup(name)
	if !ok {
		return fmt.Sprintf("environment %q is not configured on this cluster", name), nil
	}
	if e.PVC == nil {
		return "", nil
	}
	var pvc corev1.PersistentVolumeClaim
	err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: e.PVC.ClaimName}, &pvc)
	switch {
	case apierrors.IsNotFound(err):
		return fmt.Sprintf("environment %q: claim %s/%s does not exist", name, namespace, e.PVC.ClaimName), nil
	case err != nil:
		return "", fmt.Errorf("environments: read claim %s/%s: %w", namespace, e.PVC.ClaimName, err)
	case pvc.DeletionTimestamp != nil:
		// Still Bound while its protection finalizer holds it, and a pod that
		// names it is refused by the scheduler all the same.
		return fmt.Sprintf("environment %q: claim %s/%s is being deleted", name, namespace, e.PVC.ClaimName), nil
	case pvc.Status.Phase != corev1.ClaimBound:
		return fmt.Sprintf("environment %q: claim %s/%s is %s, not Bound",
			name, namespace, e.PVC.ClaimName, pvc.Status.Phase), nil
	}
	return "", nil
}

// Ready lists the environments that can be mounted now, sorted. It is what the
// heartbeat reports, and so what placement sends runs by. A claim that could
// not be read is left out rather than failing the list: the heartbeat renews
// every lease this cluster holds, and one unreadable claim is not a reason to
// skip it.
func (c *Catalog) Ready(ctx context.Context, reader client.Reader, namespace string) ([]string, []error) {
	out := make([]string, 0, c.Len())
	var problems []error
	for _, name := range c.Names() {
		why, err := c.Unusable(ctx, reader, namespace, name)
		switch {
		case err != nil:
			problems = append(problems, err)
		case why != "":
			problems = append(problems, fmt.Errorf("%s", why))
		default:
			out = append(out, name)
		}
	}
	return out, problems
}

// Lister answers the heartbeat's question for one namespace.
type Lister struct {
	Catalog   *Catalog
	Reader    client.Reader
	Namespace string
}

// ReadyEnvironments implements report.EnvironmentLister.
func (l Lister) ReadyEnvironments(ctx context.Context) ([]string, []error) {
	return l.Catalog.Ready(ctx, l.Reader, l.Namespace)
}
