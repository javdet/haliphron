# How to manage roles through pull requests

Only an `admin` token changes a role. To let other people propose changes,
describe the roles as `AgentRole` manifests in a git repository, review changes
there as pull requests, and have a GitOps tool apply the result to one cluster.
That cluster's controller writes the roles into the control plane.

You need a Kubernetes target cluster (a Docker host has no manifests), an
`admin` token, and a tool that applies manifests: Argo CD, Flux or `kubectl`.

## Decide who may write the manifests

A role names the plugins, the image and the managed secrets an agent runs with.
Whoever can write `agentroles` in the controller's namespace can therefore read
any secret stored in Haliphron. Treat that permission, and the right to merge in
the repository, as `admin`:

- protect the branch and require a review, for example with `CODEOWNERS`;
- grant `agentroles` in the controller's namespace to the GitOps tool only. The
  chart grants it to nobody but the controller.

## Turn it on

It takes two steps, so that neither the cluster nor the control plane can do it
alone.

1. Let the controller watch manifests. The CRD comes with the chart:

   ```sh
   helm upgrade haliphron-runtime deploy/charts/haliphron-runtime \
     -n haliphron-system --reuse-values --set roleManifests.enabled=true
   ```

2. Name the cluster as the role source: **Clusters → Role source** in the UI, or

   ```sh
   curl -sX PATCH https://haliphron.example.com/api/v1/clusters/$CLUSTER_ID \
     -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
     -d '{"role_source": true}'
   ```

Only one cluster can be the source; a second one is refused with `409`.

## Move a role into the repository

In the UI, **Roles → Copy as manifest** copies an existing role in this shape.
Written by hand, it is:

```yaml
apiVersion: haliphron.io/v1alpha1
kind: AgentRole
metadata:
  name: coder                  # the role's name
  namespace: haliphron-system  # the controller's own namespace, not the agents'
spec:                          # the role spec, as PUT /api/v1/roles/{name} takes it
  description: Implements a change and opens a pull request.
  agent: claude-code
  model: anthropic/claude-opus-5
  plugins:
    marketplaces:
      - name: acme
        url: acme/claude-plugin
        ref: 7c3f1a9e2b4d6f8a0c1e3b5d7f9a2c4e6b8d0f1a
    enabled: [acme-infra-coder@acme]
  secretEnv:
    - {name: JIRA_TOKEN, secret: jira-readonly}   # the secret's name, never its value
```

Pin marketplaces to a commit: a branch can change after the review. The system
prompt, `env` and `configFiles` are readable by anyone who can read the
repository or the object, so keep credentials in `secretEnv`.

A role whose name has an `_` cannot be a manifest, since Kubernetes does not
accept the name.

Apply it server-side. A manifest then replaces the whole spec. With a client-side
apply, a field that was added through the API and is not in the repository can
stay:

```sh
kubectl apply --server-side --force-conflicts -f roles/
```

For Argo CD, set `ServerSideApply=true` in `syncOptions`. Flux applies
server-side already.

## Check that it took effect

```sh
kubectl -n haliphron-system get agentroles
```

| `Synced` | `Reason` | Meaning |
|---|---|---|
| `True` | `Applied` | the role says what the manifest says |
| `True` | `OverriddenByAPI` | an admin saved the role, and the manifest was rewritten to match |
| `False` | `Invalid` | the spec was refused; the message names the field. The role is as it was before |
| `False` | `NotRoleSource` | the cluster is not the role source; see above |
| `False` | `NotRepresentable` | an admin saved a spec the CRD cannot hold. The role stands; the manifest is left as it was |
| `Unknown` | `ControlPlaneUnavailable` | the control plane did not answer; the controller keeps trying |

A refused manifest is tried again every five minutes, so one that named a secret
before it was stored recovers by itself.

## When an admin changes the role anyway

The API wins: the change takes effect at once, and within a heartbeat (ten
seconds by default) the controller rewrites the manifest **in the cluster**. It
does not touch the repository. A GitOps tool with self-heal puts the
repository's version back, and that becomes the role again. So use the API for
an emergency, and change the repository as well.

## Delete a role

Delete its manifest from the repository. With pruning on, the object is deleted
and the role with it. Runs already admitted keep going; new runs and schedules
that name the role are refused.

To delete the manifest and keep the role, set this on the object first:

```yaml
metadata:
  annotations:
    haliphron.io/deletion-policy: orphan
```

A role changed through the API since the last sync is kept as well. While the
control plane is unreachable, a deleted manifest stays in `Terminating`.

Before you uninstall the controller or delete its namespace, turn the role
source off. The roles then stay, managed through the API, and the manifests can
be deleted without effect while the controller still runs.
