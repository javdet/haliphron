# How to register a target cluster

A target cluster is where agents actually run. It needs the runtime chart, a
one-time bootstrap token, and a route out to the control plane. It needs no
database, no UI, and no inbound access of any kind.

For a single-cluster installation, this goes in the same cluster as the
control plane, in a different namespace.

A single Linux machine with Docker can be a target instead of a Kubernetes
cluster. It takes a bootstrap token issued the same way, and is installed by
[`deploy/dockerhost/README.md`](../../deploy/dockerhost/README.md) rather than
by the runtime chart. To the control plane it is one more cluster, listed with
`runtime_kind` `docker`.

## Issue a bootstrap token

From the control plane, with an admin token. The token registers one cluster,
once, and is then exchanged for a key pair the controller keeps locally.

```sh
curl -sX POST https://haliphron.example.com/api/v1/clusters/bootstrap-tokens \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"name":"eu-prod"}'
```

`name` is required. The response carries the token once; only its digest is
stored.

It expires after `ttl_seconds` (default 86400) and registers `max_uses`
clusters (default 1); set either in the request to change it.

## Install the runtime chart

Against the target cluster:

```sh
kubectl create namespace haliphron-system

kubectl -n haliphron-system create secret generic haliphron-bootstrap \
  --from-literal=token='...'

helm install haliphron-runtime deploy/charts/haliphron-runtime \
  --namespace haliphron-system \
  --set cluster.name=eu-prod \
  --set cluster.labels.region=eu-central-1 \
  --set backend.url=https://clusters.haliphron.example.com \
  --set controller.callbackURL=http://haliphron-runtime.haliphron-system.svc:8083 \
  --set backend.bootstrapTokenExistingSecret=haliphron-bootstrap
```

`backend.url` is the Cluster API's URL **as seen from inside this cluster**.

Pass the token through a Secret rather than `backend.bootstrapToken`. A value
lands in the release's own storage, where `helm get values` reads it.

### Keep the agents in their own namespace

The controller lands in `haliphron-system`; agent pods land in
`haliphron-agents`, which the chart creates. Do not collapse the two.

The agents' namespace carries a ResourceQuota, a LimitRange and a NetworkPolicy
that denies all ingress and most egress. Sharing the namespace applies all
three to the controller: the quota can refuse to schedule it, and the policy
cuts it off from the control plane. The chart prints a warning when it detects
this.

## Watch it register

Registration happens once, at startup. The result is an Ed25519 key pair kept
in a Secret in the controller's namespace.

```sh
kubectl -n haliphron-system logs -l app.kubernetes.io/instance=haliphron-runtime -f
```

A rejected bootstrap token is fatal and says so. Issue a new one and
`helm upgrade` with it — a spent token cannot be reused.

## Confirm the control plane sees it

```sh
curl -s https://haliphron.example.com/api/v1/clusters \
  -H "Authorization: Bearer $ADMIN_TOKEN"
```

The cluster reaches `Active` within one heartbeat interval — 10 seconds by
default. It carries its labels, its capacity and its free slots.

If it stays absent, the controller never reached the control plane. If it
appears and then goes `Unreachable`, the heartbeats stopped; check the proxy
in front of the cluster entrypoint, which must tolerate a 30-second read.

## Size the capacity

`cluster.capacitySlots` is how many runs this cluster accepts at once, 8 by
default and 256 at most. The control plane will not lease more than that.

Set it against the ResourceQuota rather than against the node pool:
`agents.resourceQuota.hard` is the real ceiling. An agent pod is requested at
its limits, and so runs in the Guaranteed QoS class, unless its role sets
`resources.requests` below them; such runs pack more onto a node and count
less against `requests.*`, at the price that the kubelet may evict one that
uses more memory than it requested.

## Restrict what lands here

`cluster.labels` are recorded and shown in the cluster list, but this release's
placement does not read them, and a role's `clusterSelector` is stored without
being matched. What keeps work off a cluster is the agent types it runs, below,
and the [environments](#offer-environments) it offers.

`cluster.runtimes` is which agent types this cluster will run: by default
`claude-code`, `codex`, `opencode` and `antigravity`. Removing one makes the
control plane place those runs elsewhere. A values file that sets the list
replaces the default, so one written before opencode or antigravity existed has
to add it.

## Offer environments

A role's `environments` (`["go-1.24"]`) names prepared toolchains that every
run under it mounts read-only at `/opt/env/<name>`. The name means something
only where the runtime chart says what it is, in
`agents.environments.items`:

```yaml
agents:
  environments:
    items:
      - name: go-1.24
        pvc:
          claimName: env-go-1-24      # in the agents' namespace
```

The claim must already exist in the agents' namespace and hold a `bin/`
directory readable by uid 1000; on a cluster of more than one node it must be
`ReadOnlyMany` or `ReadWriteMany`. An entry may instead be an OCI image
(`image.reference`), mounted as a Kubernetes image volume; that needs
`agents.environments.imageVolumes: true` and the `ImageVolume` feature on the
API server and the kubelets.

The controller reports the names it can mount — a claim only once it is
`Bound` — in every heartbeat, and a run that needs an environment is placed
only on a cluster that reported it; until one has, it waits in `Queued`. The
chart grants the controller `get` on `persistentvolumeclaims` for this. A name
not listed here is never mounted. See the [role
reference](../reference/role-spec.md#environments) for what goes into an environment.

## Wire up metrics

The controller serves Prometheus metrics:

```sh
helm upgrade haliphron-runtime deploy/charts/haliphron-runtime -n haliphron-system \
  --reuse-values --set metrics.serviceMonitor.enabled=true
```

The control-plane chart has a ServiceMonitor of its own
(`metrics.serviceMonitor.enabled`) for the backend's `/metrics` on its health
port. See [deploy/README.md](../../deploy/README.md#monitoring).

## Remove a cluster

```sh
helm uninstall haliphron-runtime -n haliphron-system
```

This leaves three things behind, on purpose:

- **The cluster record on the control plane.** The controller does not
  deregister. The record goes `Unreachable` once heartbeats stop; revoke it
  from the API or the UI to end it.
- **The CRD**, by `helm.sh/resource-policy: keep`.
- **The agents' namespace.** Deleting it would delete every running agent Job
  with it.

To end a cluster's ability to act without touching the cluster itself:

```sh
curl -sX POST https://haliphron.example.com/api/v1/clusters/$CLUSTER_ID/revoke \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"reason":"decommissioned"}'
```

Its runs are left alone. What to do with the ones still in flight is your
decision, not a side effect.

A revoked cluster that no run records as having run on it can then be removed
from the list with `DELETE /api/v1/clusters/$CLUSTER_ID`. One that ran
anything is kept for as long as its runs are, because it is where they ran.
