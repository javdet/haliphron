// Package launcher turns an AgentRun into the Job that executes it.
//
// Section 11 of the CRD contract is a table of values with a reason attached to
// each, and the reasons are not stylistic: backoffLimit zero is what makes an
// exit code mean what the failure-class table says it means, the absent
// ttlSecondsAfterFinished is what stops Kubernetes deleting the evidence before
// the controller has read it, and requests equal to limits is what keeps an
// agent from being evicted an hour and one model bill into its work. This
// package is that table, executable.
package launcher

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentrunv1alpha1 "github.com/automagicops/haliphron/api/agentrun/v1alpha1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/controller/environments"

	"github.com/automagicops/haliphron/controller/kmeta"
)

const (
	// ContainerName is what the controller looks for in the pod status, so it
	// is a constant and not a convention.
	ContainerName = "agent"

	// DefaultDeadlineSlackSeconds separates the agent's own budget from the
	// Job's backstop. The entrypoint stops the agent at timeoutSeconds and then
	// still has to upload the partial result, commit, push and report; if the
	// Job's deadline fired at the same moment, a normal timeout would lose
	// everything the run had already produced.
	DefaultDeadlineSlackSeconds int64 = 600

	// DefaultGraceSeconds is how long the pod gets between SIGTERM and SIGKILL.
	// It is passed to the entrypoint as well, so that the shutdown budget is a
	// number both sides know rather than one of them guesses.
	DefaultGraceSeconds int64 = 60

	// agentUID is the uid the image's USER line sets. The pod must agree with
	// it: run the container as anyone else and the CLI caches that were moved
	// into $HOME to make readOnlyRootFilesystem possible land in a directory
	// that user does not own.
	agentUID int64 = 1000
	agentGID int64 = 1000

	// secretMode is 0400: readable by the agent user and nobody else. The
	// files here are an hour-long git token, a model key and bearer
	// capabilities on a bucket prefix.
	secretMode int32 = 0400
)

// Volume names, shared between the mounts and the volumes so that a rename
// cannot desynchronise the two halves. An environment's volume is
// volEnvironmentPrefix and its index: the environment's own name may hold a
// dot or an underscore, and a volume name may not.
const (
	volWorkspace  = "workspace"
	volRepos      = "repos"
	volRunPrivate = "run-private"
	volHome       = "home"
	volTmp        = "tmp"
	volSecrets    = "secrets"
	volRole       = "role"

	volEnvironmentPrefix = "env-"
)

// Builder holds the cluster-local facts the spec cannot carry.
type Builder struct {
	Namespace string
	ClusterID runv1.ULID
	// GraceSeconds and DeadlineSlackSeconds are configurable because a cluster
	// with slow image pulls or a large monorepo needs different numbers, and
	// the alternative is an operator editing a constant.
	GraceSeconds         int64
	DeadlineSlackSeconds int64
	// ServiceAccountName is the agent pod's identity. It is not the
	// controller's: the pod gets no API access at all, and the token is not
	// mounted.
	ServiceAccountName string
	// Environments is this cluster's catalogue: what each environment name a
	// spec may carry is here. Nil is an empty catalogue, and a spec naming an
	// environment then cannot be built.
	Environments *environments.Catalog
}

// Job builds the Job for one attempt. It returns an error only for things the
// cluster would reject anyway — an unparsable quantity above all — so that the
// failure is reported as a rejection before anything is created rather than as
// a pod that never schedules.
//
// completedPhases is the checkpoint of section 9.3: what any earlier attempt of
// this run got through. It is a parameter rather than read from the status
// because the caller is the one that knows whether it is building the current
// attempt or dry-running a preflight, and a preflight that replayed a
// checkpoint would produce a pod spec the real attempt does not match.
func (b Builder) Job(cr *agentrunv1alpha1.AgentRun, attempt int32, completedPhases []runv1.RuntimePhase) (*batchv1.Job, error) {
	if attempt < 1 {
		return nil, fmt.Errorf("launcher: attempt %d is not a counting number", attempt)
	}
	spec := cr.Spec.RenderedRunSpec

	resources, err := Resources(spec.Runtime.Resources)
	if err != nil {
		return nil, err
	}
	envs, err := b.environmentVolumes(spec)
	if err != nil {
		return nil, err
	}

	labels := kmeta.Labels(cr.Spec.RunID, cr.Spec.LeaseEpoch, attempt, b.ClusterID, spec.Agent)

	backoffLimit := int32(0)
	activeDeadline := DeadlineSeconds(spec, b.deadlineSlack())
	grace := b.grace()
	automount := false
	runAsNonRoot, readOnlyRoot, allowEscalation := true, true, false
	uid, gid := agentUID, agentGID

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            agentrunv1alpha1.JobName(cr.Spec.RunID, attempt),
			Namespace:       b.Namespace,
			Labels:          labels,
			OwnerReferences: []metav1.OwnerReference{kmeta.OwnerRef(cr)},
		},
		Spec: batchv1.JobSpec{
			// Every attempt is a decision of the controller: counted in the
			// status, reported to the backend, and subject to the rule that
			// only infrastructure failures are repeated. A restart performed by
			// Kubernetes would be none of those things.
			BackoffLimit: &backoffLimit,
			// A backstop for an entrypoint that hung, not the agent's timeout.
			ActiveDeadlineSeconds: &activeDeadline,
			// Deliberately no TTLSecondsAfterFinished. The TTL controller would
			// delete the Job, and with it the pod and its exit code, before this
			// controller had observed and reported them — turning a success
			// into Unknown. Cleanup belongs to the AgentRun's ownerReference.
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                 corev1.RestartPolicyNever,
					AutomountServiceAccountToken:  &automount,
					ServiceAccountName:            b.ServiceAccountName,
					TerminationGracePeriodSeconds: &grace,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   &runAsNonRoot,
						RunAsUser:      &uid,
						RunAsGroup:     &gid,
						FSGroup:        &gid,
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:            ContainerName,
						Image:           spec.Image,
						ImagePullPolicy: corev1.PullPolicy(spec.ImagePullPolicy),
						Env:             b.env(cr, attempt, completedPhases),
						Resources:       resources,
						VolumeMounts:    volumeMounts(cr),
						SecurityContext: &corev1.SecurityContext{
							ReadOnlyRootFilesystem:   &readOnlyRoot,
							AllowPrivilegeEscalation: &allowEscalation,
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
					}},
					Volumes: volumes(cr),
				},
			},
		},
	}

	pod := &job.Spec.Template.Spec
	pod.Volumes = append(pod.Volumes, envs.volumes...)
	pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts, envs.mounts...)

	seenSecret := map[string]bool{}
	for _, name := range append(append([]string(nil), spec.ImagePullSecrets...), envs.pullSecrets...) {
		if seenSecret[name] {
			continue
		}
		seenSecret[name] = true
		job.Spec.Template.Spec.ImagePullSecrets = append(
			job.Spec.Template.Spec.ImagePullSecrets, corev1.LocalObjectReference{Name: name})
	}
	if len(spec.Runtime.NodeSelector) > 0 {
		sel := make(map[string]string, len(spec.Runtime.NodeSelector))
		for k, v := range spec.Runtime.NodeSelector {
			sel[k] = string(v)
		}
		job.Spec.Template.Spec.NodeSelector = sel
	}
	job.Spec.Template.Spec.Tolerations = tolerations(spec.Runtime.Tolerations)
	return job, nil
}

func (b Builder) grace() int64 {
	if b.GraceSeconds > 0 {
		return b.GraceSeconds
	}
	return DefaultGraceSeconds
}

func (b Builder) deadlineSlack() int64 {
	if b.DeadlineSlackSeconds > 0 {
		return b.DeadlineSlackSeconds
	}
	return DefaultDeadlineSlackSeconds
}

// DeadlineSeconds is the backstop on a run's pod: its timeout plus the slack
// for the clone and the upload, and for a run with a session its whole
// lifetime on top (CRD contract §11, agent runtime contract §14a). The
// lifetime is counted from the start of turn 1 and a turn under way when it
// passes finishes within its own timeout, so the last turn can start just
// before maxLifetimeSeconds and still needs timeoutSeconds and the slack.
// Exported for the Docker host controller, which stops its container on the
// same figure.
func DeadlineSeconds(spec runv1.RenderedRunSpec, slack int64) int64 {
	return int64(spec.Runtime.TimeoutSeconds) + slack + SessionSeconds(spec)
}

// SessionSeconds is how much longer than its timeout a run's pod may live:
// the session's lifetime, or nothing for a one-shot run.
func SessionSeconds(spec runv1.RenderedRunSpec) int64 {
	if spec.Session == nil {
		return 0
	}
	return int64(spec.Session.MaxLifetimeSeconds)
}

// env is the non-secret half of the runtime contract, plus the one variable
// that is neither secret nor a literal.
//
// Secret material is a file under MountSecrets: a literal variable lands in
// /proc/self/environ, which every child process inherits — including the agent,
// the one process in this system explicitly assumed to be capable of
// exfiltrating what it reads.
//
// The prompt is the exception, and it is set through valueFrom.secretKeyRef
// rather than as a value. It is not a credential — it is the task, the one
// thing the agent is meant to read, and nothing is protected by withholding it
// from the process whose purpose is to act on it. What secretKeyRef buys over
// a literal is that the text stays out of the Job's spec and out of
// `kubectl describe pod`, which matters because prompts carry customer context.
// What it buys over envFrom is that it names one key: envFrom is the failure
// mode ADR 33 actually describes, where half a Secret's keys are not valid
// variable names and vanish silently.
//
// Optional variables are set whenever the spec has an answer, including the
// boolean ones. The image reads an absent boolean as false, so leaving
// HALIPHRON_CREATE_PR unset is not "use the default" — it is "do not open a
// pull request", on a run whose spec said to open one.
func (b Builder) env(cr *agentrunv1alpha1.AgentRun, attempt int32, completedPhases []runv1.RuntimePhase) []corev1.EnvVar {
	spec := cr.Spec.RenderedRunSpec
	vals := map[string]string{
		runv1.EnvContract:       strconv.Itoa(runv1.ContractMajor),
		runv1.EnvRunID:          string(cr.Spec.RunID),
		runv1.EnvAttempt:        strconv.Itoa(int(attempt)),
		runv1.EnvClusterID:      string(b.ClusterID),
		runv1.EnvCallbackURL:    cr.Spec.CallbackURL,
		runv1.EnvGraceSeconds:   strconv.FormatInt(b.grace(), 10),
		runv1.EnvAgent:          string(spec.Agent),
		runv1.EnvModel:          spec.Model,
		runv1.EnvTimeoutSeconds: strconv.Itoa(int(spec.Runtime.TimeoutSeconds)),
		runv1.EnvPromptSHA256:   spec.PromptSHA256,
		runv1.EnvArtifactMode:   string(artifactMode(cr)),
		runv1.EnvStoragePrefix:  fmt.Sprintf(runv1.StoragePrefixRun, cr.Spec.RunID),
	}
	// Absent on the first attempt, which the entrypoint reads as "nothing is
	// done yet" — the same non-event the old 404 on state.json was. Set as a
	// literal because it is neither secret nor large: twenty phase names.
	if len(completedPhases) > 0 {
		vals[runv1.EnvCompletedPhases] = joinPhases(completedPhases)
	}
	setIf(vals, runv1.EnvRole, spec.Role)
	setIf(vals, runv1.EnvPermissionMode, string(spec.Runtime.PermissionMode))
	if spec.Runtime.MaxTurns > 0 {
		vals[runv1.EnvMaxTurns] = strconv.Itoa(int(spec.Runtime.MaxTurns))
	}
	if spec.ToolPolicy != nil {
		setIf(vals, runv1.EnvAllowedTools, strings.Join(spec.ToolPolicy.Allow, ","))
		setIf(vals, runv1.EnvDeniedTools, strings.Join(spec.ToolPolicy.Deny, ","))
	}
	if spec.Repo.URL != "" {
		vals[runv1.EnvRepoURL] = spec.Repo.URL
		vals[runv1.EnvGitProvider] = string(spec.Repo.Provider)
		vals[runv1.EnvBaseBranch] = spec.Repo.BaseBranch
		vals[runv1.EnvTargetBranch] = spec.Repo.TargetBranch
		vals[runv1.EnvCreatePR] = strconv.FormatBool(spec.Repo.CreatePR == nil || *spec.Repo.CreatePR)
		vals[runv1.EnvSubmodules] = strconv.FormatBool(spec.Repo.Submodules)
		vals[runv1.EnvLFS] = strconv.FormatBool(spec.Repo.LFS)
		if spec.Repo.CloneDepth > 0 {
			vals[runv1.EnvCloneDepth] = strconv.Itoa(int(spec.Repo.CloneDepth))
		}
		// One variable for the whole list, as the spec has it: the image
		// parses one document rather than reassembling numbered variables.
		if extras := ExtraReposEnv(spec); extras != "" {
			vals[runv1.EnvExtraRepos] = extras
		}
	}
	// All three or none: the first being present is what makes the run a
	// session to the pod (agent runtime contract §14a), and one without the
	// others is the pod's exit 30.
	if sess := spec.Session; sess != nil {
		vals[runv1.EnvSessionIdleSeconds] = strconv.Itoa(int(sess.IdleTimeoutSeconds))
		vals[runv1.EnvSessionMaxSeconds] = strconv.Itoa(int(sess.MaxLifetimeSeconds))
		vals[runv1.EnvSessionMaxTurns] = strconv.Itoa(int(sess.MaxTurns))
	}
	// The names, in the role's order: that order is the order of the agent's
	// PATH. The mounts themselves are environmentVolumes'.
	if len(spec.Runtime.Environments) > 0 {
		vals[runv1.EnvEnvironments] = strings.Join(runv1.EnvironmentNames(spec.Runtime.Environments), ",")
	}
	if o := spec.Observability; o != nil {
		setIf(vals, runv1.EnvOTLPEndpoint, o.OTLPEndpoint)
		setIf(vals, runv1.EnvTraceparent, o.Traceparent)
		if o.LogChunkIntervalSeconds != nil && *o.LogChunkIntervalSeconds > 0 {
			vals[runv1.EnvLogChunkSeconds] = strconv.Itoa(int(*o.LogChunkIntervalSeconds))
		}
	}

	names := make([]string, 0, len(vals))
	for name := range vals {
		names = append(names, name)
	}
	// Sorted, so that two builds of the same attempt produce byte-identical
	// pod specs and a diff against a live Job means something changed.
	sort.Strings(names)

	out := make([]corev1.EnvVar, 0, len(vals)+len(spec.Runtime.Env))
	for _, name := range names {
		out = append(out, corev1.EnvVar{Name: name, Value: vals[name]})
	}
	// Free-form extras from the spec, before the prompt so that a run cannot
	// quietly redefine a contract variable ahead of it. The backend is obliged
	// not to put secrets here; no schema can check the contents of a string, so
	// the obligation is held by a contract test instead.
	for _, e := range spec.Runtime.Env {
		out = append(out, corev1.EnvVar{Name: e.Name, Value: e.Value})
	}

	// Last, and the only entry with no Value. Optional on the reference so that
	// a Secret written by an older controller — one that predates the key —
	// leaves the pod starting and failing at its validate phase with a message
	// about a missing prompt, rather than stuck in
	// CreateContainerConfigError with a message about a Secret key.
	optional := true
	out = append(out, corev1.EnvVar{
		Name: runv1.EnvPrompt,
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: cr.Spec.Materials.SecretName},
				Key:                  runv1.SecretKeyPrompt,
				Optional:             &optional,
			},
		},
	})
	return out
}

// artifactMode is what the pod is told about where its results go. An empty
// value in the spec reads as relay: a CR written by a controller that predates
// the field belongs to an installation that had no other mode.
func artifactMode(cr *agentrunv1alpha1.AgentRun) runv1.ArtifactMode {
	if cr.Spec.ArtifactMode == runv1.ArtifactModeObjectStore {
		return runv1.ArtifactModeObjectStore
	}
	return runv1.ArtifactModeRelay
}

// joinPhases renders the checkpoint for the environment, in the contract's
// execution order rather than whatever order the reports arrived in. The
// entrypoint's resume rule is "every phase before the first unfinished one is
// done", which is only meaningful against a fixed sequence.
func joinPhases(phases []runv1.RuntimePhase) string {
	seen := make(map[runv1.RuntimePhase]bool, len(phases))
	for _, p := range phases {
		seen[p] = true
	}
	out := make([]string, 0, len(seen))
	for _, p := range runv1.RuntimePhases {
		if seen[p] {
			out = append(out, string(p))
		}
	}
	return strings.Join(out, ",")
}

func setIf(vals map[string]string, key, value string) {
	if value != "" {
		vals[key] = value
	}
}

// ExtraReposEnv is EnvExtraRepos for a spec: its extraRepos as JSON, or empty
// for a run without them. Exported for the Docker host controller, which sets
// the same variable from the same spec.
func ExtraReposEnv(spec runv1.RenderedRunSpec) string {
	if len(spec.ExtraRepos) == 0 {
		return ""
	}
	encoded, err := json.Marshal(spec.ExtraRepos)
	if err != nil {
		// A slice of plain structs does not fail to encode.
		return ""
	}
	return string(encoded)
}

// HasExtraRepos is whether a spec needs runv1.MountRepos.
func HasExtraRepos(spec runv1.RenderedRunSpec) bool {
	return spec.Repo.URL != "" && len(spec.ExtraRepos) > 0
}

// volumeMounts: four writable emptyDirs and two read-only mounts, and a fifth
// emptyDir at MountRepos for a run with extraRepos. The Secret is
// a volume rather than envFrom because its keys — git-token, mcp.json,
// presigned.json — are not valid environment variable names, and envFrom skips
// such keys silently. The pod would start with no token, no MCP configuration
// and no credentials at all, and the first intelligible symptom would be a
// clone that failed to authenticate.
//
// The same Secret is also the source of one environment variable, the prompt,
// through a secretKeyRef naming that one key. Naming one key is exactly the
// difference between that and envFrom.
func volumeMounts(cr *agentrunv1alpha1.AgentRun) []corev1.VolumeMount {
	mounts := []corev1.VolumeMount{
		{Name: volWorkspace, MountPath: runv1.MountWorkspace},
		{Name: volRunPrivate, MountPath: runv1.DirRunPrivate},
		{Name: volHome, MountPath: runv1.HomeDir},
		{Name: volTmp, MountPath: "/tmp"},
		{Name: volSecrets, MountPath: runv1.MountSecrets, ReadOnly: true},
	}
	if HasExtraRepos(cr.Spec.RenderedRunSpec) {
		// Only when there is something to clone into it: every other pod
		// keeps the spec it always had, and a run with nothing under /repos
		// has no writable directory there for anything to put things in.
		mounts = append(mounts, corev1.VolumeMount{Name: volRepos, MountPath: runv1.MountRepos})
	}
	if cr.Spec.Materials.ConfigMapName != "" {
		mounts = append(mounts, corev1.VolumeMount{
			Name: volRole, MountPath: runv1.MountRoleConfig, ReadOnly: true,
		})
	}
	return mounts
}

func volumes(cr *agentrunv1alpha1.AgentRun) []corev1.Volume {
	mode := secretMode
	vols := []corev1.Volume{
		emptyDir(volWorkspace),
		emptyDir(volRunPrivate),
		emptyDir(volHome),
		emptyDir(volTmp),
		{Name: volSecrets, VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName:  cr.Spec.Materials.SecretName,
				DefaultMode: &mode,
			},
		}},
	}
	if HasExtraRepos(cr.Spec.RenderedRunSpec) {
		vols = append(vols, emptyDir(volRepos))
	}
	if name := cr.Spec.Materials.ConfigMapName; name != "" {
		vols = append(vols, corev1.Volume{Name: volRole, VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: name},
			},
		}})
	}
	return vols
}

func emptyDir(name string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
		EmptyDir: &corev1.EmptyDirVolumeSource{},
	}}
}

func tolerations(in []runv1.Toleration) []corev1.Toleration {
	if len(in) == 0 {
		return nil
	}
	out := make([]corev1.Toleration, 0, len(in))
	for _, t := range in {
		out = append(out, corev1.Toleration{
			Key:               t.Key,
			Operator:          corev1.TolerationOperator(t.Operator),
			Value:             t.Value,
			Effect:            corev1.TaintEffect(t.Effect),
			TolerationSeconds: t.TolerationSeconds,
		})
	}
	return out
}

// Resources turns the spec's quantities into the container's requirements.
//
// A resource whose request is not stated is requested at its limit. A spec
// with no requests is therefore in the Guaranteed QoS class, which is the
// default on purpose: Burstable lets the kubelet evict an agent under node
// pressure half an hour into a run, and the cost of that is an hour of wall
// clock and a second bill for the model. A role that states lower requests has
// chosen denser packing over that risk; the choice is the role's, not ours.
//
// An unparsable quantity is an error rather than a skipped field: silently
// dropping a memory limit produces a run that works until the node is busy.
// So is a request above its limit — the API server would refuse the pod, and
// raising the limit to match would grant what the role did not ask for.
func Resources(r runv1.Resources) (corev1.ResourceRequirements, error) {
	var req runv1.ResourceRequests
	if r.Requests != nil {
		req = *r.Requests
	}
	limits, requests := corev1.ResourceList{}, corev1.ResourceList{}
	for _, q := range []struct {
		path    string
		name    corev1.ResourceName
		limit   string
		request string
	}{
		{"runtime.resources.cpu", corev1.ResourceCPU, r.CPU, req.CPU},
		{"runtime.resources.memory", corev1.ResourceMemory, r.Memory, req.Memory},
		{"runtime.resources.ephemeralStorage", corev1.ResourceEphemeralStorage, r.EphemeralStorage, req.EphemeralStorage},
	} {
		requestPath := strings.Replace(q.path, "resources.", "resources.requests.", 1)
		var limit, request *resource.Quantity
		if q.limit != "" {
			parsed, err := resource.ParseQuantity(q.limit)
			if err != nil {
				return corev1.ResourceRequirements{}, &InvalidFieldError{Path: q.path, Value: q.limit, Err: err}
			}
			limit = &parsed
		}
		if q.request != "" {
			parsed, err := resource.ParseQuantity(q.request)
			if err != nil {
				return corev1.ResourceRequirements{}, &InvalidFieldError{Path: requestPath, Value: q.request, Err: err}
			}
			request = &parsed
		}
		if limit != nil && request != nil && request.Cmp(*limit) > 0 {
			return corev1.ResourceRequirements{}, &InvalidFieldError{Path: requestPath, Value: q.request,
				Reason: fmt.Sprintf("exceeds its limit %s", q.limit)}
		}
		if limit != nil {
			limits[q.name] = *limit
			if request == nil {
				request = limit
			}
		}
		if request != nil {
			requests[q.name] = request.DeepCopy()
		}
	}
	out := corev1.ResourceRequirements{}
	if len(limits) > 0 {
		out.Limits = limits
	}
	if len(requests) > 0 {
		out.Requests = requests
	}
	return out, nil
}

// InvalidFieldError names the spec path at fault, because that path is what
// travels back to the backend in a negative ack and from there into the UI.
type InvalidFieldError struct {
	Path  string
	Value string
	Err   error
	// Reason replaces the "not a valid quantity" wording for a value that
	// parses but is refused all the same.
	Reason string
}

func (e *InvalidFieldError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("%s=%q %s", e.Path, e.Value, e.Reason)
	}
	return fmt.Sprintf("%s=%q is not a valid quantity: %v", e.Path, e.Value, e.Err)
}

func (e *InvalidFieldError) Unwrap() error { return e.Err }

// environmentMounts are what a spec's environments add to the pod.
type environmentMounts struct {
	volumes     []corev1.Volume
	mounts      []corev1.VolumeMount
	pullSecrets []string
}

// environmentVolumes resolves each of the spec's environments through the
// catalogue into a read-only volume at MountEnvironments/<name>.
//
// Read-only twice over, on the volume source and on the mount. The mount is
// what the container sees; the claim's readOnly is what the kubelet mounts it
// with, and it is also what keeps the kubelet from walking the volume to apply
// fsGroup — on a tree of toolchains, that walk is the pod's start time.
func (b Builder) environmentVolumes(spec runv1.RenderedRunSpec) (environmentMounts, error) {
	var out environmentMounts
	for i, ref := range spec.Runtime.Environments {
		path := fmt.Sprintf("spec.runtime.environments[%d]", i)
		if err := runv1.EnvironmentName(ref.Name); err != nil {
			return environmentMounts{}, &EnvironmentError{Path: path, Name: ref.Name, Reason: err.Error()}
		}
		entry, ok := b.Environments.Lookup(ref.Name)
		if !ok {
			return environmentMounts{}, &EnvironmentError{Path: path, Name: ref.Name,
				Reason: "not configured on this cluster"}
		}
		vol := corev1.Volume{Name: fmt.Sprintf("%s%d", volEnvironmentPrefix, i)}
		switch {
		case entry.PVC != nil:
			vol.PersistentVolumeClaim = &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: entry.PVC.ClaimName, ReadOnly: true,
			}
		case entry.Image != nil:
			vol.Image = &corev1.ImageVolumeSource{
				Reference: entry.Image.Reference, PullPolicy: corev1.PullPolicy(entry.Image.PullPolicy),
			}
			out.pullSecrets = append(out.pullSecrets, entry.Image.PullSecrets...)
		}
		out.volumes = append(out.volumes, vol)
		out.mounts = append(out.mounts, corev1.VolumeMount{
			Name: vol.Name, MountPath: runv1.MountEnvironments + "/" + ref.Name, ReadOnly: true,
		})
	}
	return out, nil
}

// EnvironmentError is a spec naming an environment this cluster cannot mount.
// It is a refusal of the spec, reported with the field it names, like an
// unparsable quantity.
type EnvironmentError struct {
	Path   string
	Name   string
	Reason string
}

func (e *EnvironmentError) Error() string {
	return fmt.Sprintf("%s=%q: %s", e.Path, e.Name, e.Reason)
}
