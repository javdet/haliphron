# Your first agent run

> **This tutorial has not been executed end to end.**
>
> It needs a Kubernetes cluster, a model provider key and a git forge, none of
> which the repository can supply, so no step below has been run and had its
> output captured. Every command and every expected result is derived from the
> code and the charts. Treat the outputs as what the system is built to
> produce, not as a transcript.

In this tutorial we will install Haliphron, connect a cluster to it, and send
one agent to fix something in a repository — ending with a pull request we can
open in a browser.

It takes about thirty minutes, most of it waiting for images to pull.

## What we need first

- A Kubernetes cluster we can install into, and `kubectl` pointed at it.
- Helm 3.
- A git repository we do not mind an agent opening a pull request on, and a
  token that can push to it and open a pull request there — a fine-grained one,
  limited to that repository and set to expire soon, because the agent itself
  will hold it.
- An API key for a model provider.
- The Haliphron repository checked out, so we have the charts.

We will use the chart's bundled PostgreSQL. That is fine for a first run and
wrong for anything lasting — see [how to install the control
plane](../how-to/install-the-control-plane.md) when we do this for real.

Let us set two shell variables now, so the commands that follow can be pasted
as they are. Replace the values with our own.

```sh
export GIT_TOKEN='ghp_replace_me'
export LLM_KEY='sk-replace-me'
```

## Step 1: install the control plane

From the root of the checked-out repository:

```sh
helm dependency build deploy/charts/haliphron
```

```
Saving 2 charts
Downloading postgresql from repo oci://registry-1.docker.io/bitnamicharts
Downloading minio from repo oci://registry-1.docker.io/bitnamicharts
Deleting outdated charts
```

Now install it:

```sh
helm install haliphron deploy/charts/haliphron \
  --namespace haliphron --create-namespace \
  --set postgresql.enabled=true \
  --set postgresql.auth.password='tutorial-only-password'
```

We did not name an agent image: the chart defaults to the one its release was
cut with, for claude-code `javdet/haliphron-agent-claude-code:<appVersion>`. A
real installation pins it by digest.

Helm prints a summary, then release notes telling us which listeners are
running. Notice the line naming the REST listener on port 8080 — that is the
one we will talk to.

Let us wait for it to be ready:

```sh
kubectl -n haliphron rollout status deploy/haliphron
```

```
Waiting for deployment "haliphron" rollout to finish: 0 of 1 updated replicas are available...
deployment "haliphron" successfully rolled out
```

This takes a minute or two. The backend applies its database schema before it
opens a port, so a fresh install is not ready immediately. If it never becomes
ready, the database is usually the reason:

```sh
kubectl -n haliphron logs deploy/haliphron
```

## Step 2: get our first token

The API accepts nothing but a bearer token, and the install generated one for
us:

```sh
export BOOTSTRAP=$(kubectl -n haliphron get secret haliphron-bootstrap \
  -o jsonpath='{.data.token}' | base64 -d)

echo $BOOTSTRAP
```

```
hlt_Xq7RbK2mVn9TzP4wLc8HsJ3dFg6YaE1u
```

We will not expose the API to the internet for a tutorial, so let us reach it
through a port-forward. Run this in a second terminal and leave it running:

```sh
kubectl -n haliphron port-forward svc/haliphron 8080:8080
```

```
Forwarding from 127.0.0.1:8080 -> 8080
Forwarding from [::1]:8080 -> 8080
```

Back in the first terminal, let us check that the API answers:

```sh
curl -s localhost:8080/api/v1/runs -H "Authorization: Bearer $BOOTSTRAP"
```

```json
{"runs":[]}
```

An empty list. Notice that this one small response tells us three things are
working: the listener, the token store, and the database behind it.

## Step 3: mint a token of our own

The bootstrap token is meant to be used once. Let us trade it for our own:

```sh
curl -s -X POST localhost:8080/api/v1/tokens \
  -H "Authorization: Bearer $BOOTSTRAP" \
  -H 'Content-Type: application/json' \
  -d '{"name":"tutorial","scopes":["admin"]}'
```

```json
{
  "token_id": "01JQ8F3K2M9XA7VB0CDEFGHJKM",
  "name": "tutorial",
  "token": "hlt_m4xq7zk2r5tb3wn6vp2hc7jd4ya5fe3g",
  "scopes": ["admin"],
  "allowed_roles": null,
  "expires_at": null
}
```

The `token` field is shown once and never again — only its digest is stored.
Let us capture it now:

```sh
export TOKEN='hlt_m4xq7zk2r5tb3wn6vp2hc7jd4ya5fe3g'
```

Use our own value from the response, not the one printed above.

## Step 4: store the two credentials a run needs

An agent needs a model key, and — because our run will touch a repository — a
git token. Both live in the control plane, never in a prompt or a role.

The model key has an endpoint of its own, because every run needs it. We say
what kind of key it is — `api_key` here; a Claude subscription token from
`claude setup-token` would be `oauth_token`:

```sh
curl -s -X PUT localhost:8080/api/v1/model-credential \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d "{\"type\":\"api_key\",\"value\":\"$LLM_KEY\"}"
```

```json
{"configured":true,"kind":"managed","name":"default","secret_name":"llm-api-key","type":"api_key","updated_at":"2026-09-24T09:13:58Z"}
```

It becomes the model credential named `default`, which every agent type uses
unless a role names another, and it is stored as an ordinary secret named
`llm-api-key`.

```sh
curl -s -X PUT localhost:8080/api/v1/secrets/git-token \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d "{\"value\":\"$GIT_TOKEN\"}"
```

```json
{"name":"git-token","kind":"managed"}
```

Notice that this token goes to the agent, not only to the clone: the agent
pushes its branch and opens its pull request with it. That is why we made it
narrow and short-lived. For anything lasting on GitHub, a GitHub App that mints
a token per run is the better answer — see [how to give runs a git
token](../how-to/provide-run-credentials.md#the-agent-holds-the-git-token).

Let us confirm both are there:

```sh
curl -s localhost:8080/api/v1/secrets -H "Authorization: Bearer $TOKEN"
```

```json
{
  "secrets": [
    {"name": "git-token", "kind": "managed", "ref": "", "updated_at": "2026-09-24T09:14:02Z", "rotated_at": null},
    {"name": "llm-api-key", "kind": "managed", "ref": "", "updated_at": "2026-09-24T09:13:58Z", "rotated_at": null}
  ]
}
```

Notice that the values are not shown. They never are — the API has no endpoint
that returns one.

## Step 5: issue a bootstrap token for our cluster

A cluster registers itself using a token of its own, which is a different
thing from the admin token we have been using.

```sh
curl -s -X POST localhost:8080/api/v1/clusters/bootstrap-tokens \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"name":"tutorial-cluster"}'
```

```json
{
  "token_id": "01JQ8F4P7R2WYT5N8ZQXCVBNML",
  "name": "tutorial-cluster",
  "token": "hlb_q7d2kz5wm3xr6tn4vc2pa7hy5je3bf4s",
  "expires_at": "2026-09-25T09:15:41Z",
  "max_uses": 1
}
```

This token is also shown once. Let us capture it:

```sh
export CLUSTER_TOKEN='hlb_q7d2kz5wm3xr6tn4vc2pa7hy5je3bf4s'
```

Again, use the value from our own response.

## Step 6: install the controller

We will install it into the same cluster, in a namespace of its own. Real
installations put this in every cluster that should run agents.

```sh
kubectl create namespace haliphron-system
```

```
namespace/haliphron-system created
```

```sh
kubectl -n haliphron-system create secret generic haliphron-bootstrap \
  --from-literal=token="$CLUSTER_TOKEN"
```

```
secret/haliphron-bootstrap created
```

Now the chart. Notice that `backend.url` points at the Cluster API's Service
as seen from inside the cluster — port 8082, not the 8080 we have been using:

```sh
helm install haliphron-runtime deploy/charts/haliphron-runtime \
  --namespace haliphron-system \
  --set cluster.name=tutorial-cluster \
  --set backend.url=http://haliphron.haliphron.svc:8082 \
  --set controller.callbackURL=http://haliphron-runtime.haliphron-system.svc:8083 \
  --set backend.bootstrapTokenExistingSecret=haliphron-bootstrap
```

Let us watch it register:

```sh
kubectl -n haliphron-system logs -l app.kubernetes.io/instance=haliphron-runtime -f
```

The controller logs JSON, one object per line. Among the first lines:

```
{"level":"INFO","msg":"haliphron controller starting","version":"0.7.6","cluster":"tutorial-cluster","agentNamespace":"haliphron-agents",...}
{"level":"INFO","msg":"identity generated","kid":"..."}
{"level":"INFO","msg":"registered with the control plane","clusterID":"01JQ8F5T3V8KHN4M2PQRSWXYZA","name":"tutorial-cluster",...}
```

Notice the last two lines. Registration happens once: the controller made an
Ed25519 key pair, kept the private half in its own cluster, and sent only the
public half. From here on it signs its own tokens — see [the pull
model](../explanation/the-pull-model.md).

Press Ctrl-C to stop following the logs.

## Step 7: confirm the control plane sees the cluster

```sh
curl -s localhost:8080/api/v1/clusters -H "Authorization: Bearer $TOKEN"
```

```json
{
  "clusters": [
    {
      "cluster_id": "01JQ8F5T3V8KHN4M2PQRSWXYZA",
      "name": "tutorial-cluster",
      "status": "Active",
      "agent_namespace": "haliphron-agents",
      "controller_version": "0.7.6",
      "runtime_kind": "kubernetes",
      "k8s_version": "v1.33.1",
      "runtimes": ["claude-code", "codex", "opencode"],
      "environments": [],
      "capacity_slots": 8,
      "free_slots": 8,
      "active_runs": 0,
      "quota_exhausted": false,
      "registered_at": "2026-09-24T09:16:10Z",
      "last_heartbeat_at": "2026-09-24T09:16:40Z"
    }
  ]
}
```

`Active` with eight free slots. If it says `Unreachable`, the heartbeats have
stopped; if the list is empty, the controller never reached the control plane.

## Step 8: send an agent

This is the moment. Let us point one at a repository and give it something
small to do:

```sh
curl -s -X POST localhost:8080/api/v1/runs \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{
    "prompt": "Add a CONTRIBUTING.md with a short section on how to run the tests, and open a pull request with it against main.",
    "repo": "https://github.com/our-org/our-repo.git",
    "base_branch": "main"
  }'
```

```json
{
  "run_id": "01JQ8F6W9Y3ZBC7D5EFGHJKMNP",
  "status": "Queued",
  "agent": "claude-code",
  "model": "anthropic/claude-opus-5",
  "model_credential": "default",
  "repo": "https://github.com/our-org/our-repo.git",
  "base_branch": "main",
  "cluster_id": "01JQ8F5T3V8KHN4M2PQRSWXYZA",
  "epoch": 1,
  "attempt": 1,
  "cost_usd": "0",
  "input_tokens": 0,
  "output_tokens": 0,
  "num_turns": 0,
  "depth": 0,
  "created_by": "token:tutorial",
  "created_via": "api",
  "created_at": "2026-09-24T09:18:02Z"
}
```

Notice that we asked for the pull request in the prompt. Haliphron clones the
repository and hands it to the agent; the branch, the commit and the pull
request are the agent's to make.

We got an answer immediately, and the run is `Queued`. It has already been
placed on our cluster — that is the `cluster_id` — but the controller has not
taken it yet. Notice `model_credential`: the run got the key we stored, and
keeps it for every attempt. Let us keep the identifier:

```sh
export RUN=01JQ8F6W9Y3ZBC7D5EFGHJKMNP
```

Notice `epoch` and `attempt`, both 1. We will watch them stay there.

## Step 9: watch it run

```sh
curl -s localhost:8080/api/v1/runs/$RUN -H "Authorization: Bearer $TOKEN" \
  | jq '{status, observed_phase, cluster_id, cost_usd}'
```

Run that command again every ten seconds or so. Over a few minutes we will see
the status move:

```json
{"status":"Queued","observed_phase":null,"cluster_id":"01JQ8F5T3V8KHN4M2PQRSWXYZA","cost_usd":"0"}
```

```json
{"status":"Dispatched","observed_phase":null,"cluster_id":"01JQ8F5T3V8KHN4M2PQRSWXYZA","cost_usd":"0"}
```

```json
{"status":"Starting","observed_phase":"Starting","cluster_id":"01JQ8F5T3V8KHN4M2PQRSWXYZA","cost_usd":"0"}
```

```json
{"status":"Running","observed_phase":"Running","cluster_id":"01JQ8F5T3V8KHN4M2PQRSWXYZA","cost_usd":"0"}
```

```json
{"status":"Succeeded","observed_phase":"Succeeded","cluster_id":"01JQ8F5T3V8KHN4M2PQRSWXYZA","cost_usd":"0.184200"}
```

Notice that the cost stays at zero until the very end. It arrives with the
completion report, not while the agent is working.

`Starting` usually takes the longest on a first run, because the node is
pulling the agent image.

While we wait, we can watch the pod itself:

```sh
kubectl -n haliphron-agents get pods
```

```
NAME                                     READY   STATUS    RESTARTS   AGE
ar-01jq8f6w9y3zbc7d5efghjkmnp-j1-x4k2p   1/1     Running   0          47s
```

Notice the pod name contains our run identifier, lowercased, and `j1`: the
Job of attempt 1.

## Step 10: read what it did

```sh
curl -s localhost:8080/api/v1/runs/$RUN -H "Authorization: Bearer $TOKEN" \
  | jq '{status, exit_code, cost_usd, num_turns}'
```

```json
{
  "status": "Succeeded",
  "exit_code": 0,
  "cost_usd": "0.184200",
  "num_turns": 7
}
```

And the agent's own account of the work:

```sh
curl -sL localhost:8080/api/v1/runs/$RUN/result -H "Authorization: Bearer $TOKEN"
```

```
Added CONTRIBUTING.md with a "Running the tests" section covering the
three make targets found in the Makefile, and a note about the container
requirement. Pushed it on the branch docs/contributing and opened
https://github.com/our-org/our-repo/pull/42.
```

There is the pull request. Let us open it in a browser and look at the diff.

`Succeeded` here means the container exited 0 — nothing more. Whether the
pull request is any good is for us to judge, which is why we opened it. See
[what "Succeeded" means](../explanation/what-succeeded-means.md).

## Step 11: look at the ledger

One last thing, because it is the first place to look when a run goes wrong:

```sh
curl -s localhost:8080/api/v1/runs/$RUN/attempts \
  -H "Authorization: Bearer $TOKEN" \
  | jq '.attempts[] | {attempt, epoch, exit_code, cost_usd, pod_name}'
```

```json
{
  "attempt": 1,
  "epoch": 1,
  "exit_code": 0,
  "cost_usd": "0.184200",
  "pod_name": "ar-01jq8f6w9y3zbc7d5efghjkmnp-j1-x4k2p"
}
```

One row: one attempt, one epoch, one charge. Notice that the cost lives here
and is summed onto the run — a run retried three times has three rows and
three charges.

## What we built

We installed a control plane, connected a cluster to it, gave it the two
credentials an agent needs, and sent one agent to do a piece of work that
ended in a pull request.

Notice what we never did: we never gave the control plane credentials for the
cluster. The controller reached out, took the work, and reported back.

## Where to go next

- [How to submit a run and collect its result](../how-to/submit-a-run.md) —
  the options we skipped.
- [How to define a role](../how-to/define-a-role.md) — so we stop repeating
  ourselves.
- [How to diagnose a failed run](../how-to/diagnose-a-failed-run.md) — for the
  run that does not end like this one.
- [About the architecture](../explanation/architecture.md) — what we just
  installed, and why it is shaped that way.

## Clearing up

```sh
helm uninstall haliphron-runtime -n haliphron-system
helm uninstall haliphron -n haliphron
kubectl delete namespace haliphron-system haliphron haliphron-agents
kubectl delete crd agentruns.haliphron.io
```

Notice that the CRD, the agents' namespace and the key encryption key's Secret
survive `helm uninstall` on purpose, which is why we delete them by hand here.
