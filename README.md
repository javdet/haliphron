<p align="center">
  <img src="docs/assets/haliphron.png" alt="Haliphron: an octopus holding four small robots at work" width="360">
</p>

<p align="center">
  <a href="https://github.com/javdet/haliphron/actions/workflows/build.yml?query=branch%3Amain"><img src="https://img.shields.io/github/actions/workflow/status/javdet/haliphron/build.yml?branch=main&amp;label=build" alt="Build status of main"></a>
  <a href="https://github.com/javdet/haliphron/releases/latest"><img src="https://img.shields.io/github/v/release/javdet/haliphron" alt="Latest release"></a>
  <a href="https://hub.docker.com/r/javdet/haliphron-backend"><img src="https://img.shields.io/docker/pulls/javdet/haliphron-backend" alt="Docker pulls of the backend image"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/javdet/haliphron" alt="License"></a>
</p>

# Haliphron

Run headless coding agents — claude-code, codex, opencode, antigravity — as one-shot Kubernetes Jobs,
or as containers on a single Docker host, on request from a REST API, MCP, a chat bot
(Mattermost, Slack, Telegram), an Alertmanager alert, a Jira rule, a schedule or a web UI.

An agent starts, does the work in a repository — opening a pull request itself
when its task calls for one — and dies. Haliphron admits the request, places it
on a cluster, watches it, and reports what happened: the result, the logs, the
cost.

On-prem, single-tenant, delivered as two Helm charts, plus an install bundle for the
Docker host runtime.

## The one thing that shapes the design

**The control plane never connects to a cluster.** The controller inside each
cluster fetches work over outbound HTTPS, drives it to completion on its own,
and reports back.

So a cluster behind NAT needs no VPN, and the control plane stores no
kubeconfig. It also means a run already accepted finishes even while the
control plane is down — which is what most of the protocol's machinery exists
to guarantee. See [about the pull model](docs/explanation/the-pull-model.md).

A second assumption follows it: the agent pod executes model-generated
commands in a repository that may contain prompt injection, so it is treated
as untrusted code — no ServiceAccount token, no storage credentials, and a
default-deny NetworkPolicy.

## Status

Phase 1 of five: the vertical `run_agent` slice, complete through every layer.

The scheduler is built ahead of its phase: a schedule is a run template on a
cron expression and timezone, managed from the UI, `/api/v1/schedules` or MCP,
with a "run now". Runs can also start runs of their own, within the roles theirs
allows, wait for them without holding a pod, defer a run to a later time, take
cooperative locks and leave notes for their descendants. A role can keep a
session, so that a person continues the conversation with the agent. There is no
workflow engine. It is designed — see section 19 of
[docs/architecture.md](docs/architecture.md) — and not built.

## Documentation

Full documentation is in [`docs/`](docs/).

- **[Tutorial](docs/tutorials/)** — [Your first agent
  run](docs/tutorials/your-first-agent-run.md) takes an empty cluster to an
  open pull request in about thirty minutes.
- **[How-to guides](docs/how-to/)** — installing the control plane,
  registering clusters, submitting runs, continuing one as a conversation,
  defining roles, managing credentials, limiting the repositories runs may name,
  connecting chat bots, Alertmanager and Jira, diagnosing failures.
- **[Reference](docs/reference/)** — the REST API, the MCP tools, every
  environment variable and Helm value, the role spec, and the statuses and
  exit codes a run is described in.
- **[Explanation](docs/explanation/)** — why the system is shaped this way:
  the pull model, the untrusted pod, leases and epochs, waiting for child runs,
  cooperative locks, run notes, alert throttling, and what `Succeeded` deliberately does not mean.

Two document sets alongside those follow different rules.
[`docs/contracts/`](docs/contracts/) holds the normative specifications of the
five seams between components — tests parse them, so editing a documented
table without editing the Go fails a build.
[`docs/architecture.md`](docs/architecture.md) is the dated design record; it
describes more than exists.

## Repository layout

Thirteen Go modules in a `go.work`: seven that ship or are shipped against, and
six test suites under `test/`.

| Path | What |
|---|---|
| [`api/`](api/) | the wire contracts as Go types, plus OpenAPI and JSON Schema |
| [`backend/`](backend/) | the control plane: REST, MCP and Cluster API listeners and the Mattermost, Slack and Telegram adapters, over use cases over pgx |
| [`controller/`](controller/) | the in-cluster controller: lease, materialize, reconcile, launch |
| [`dockerhost/`](dockerhost/) | the second runtime: the same lease protocol, driving containers on one Docker host |
| [`image/`](image/) | the agent images, one per agent CLI, and their one entrypoint: eighteen phases |
| [`db/`](db/) | migrations and the contract queries |
| [`fake/`](fake/) | one faithful implementation of each contract side — a deliverable, not test utilities |
| [`frontend/`](frontend/) | the web UI: React behind an nginx that proxies `/api` |
| [`deploy/`](deploy/) | the two Helm charts and the Docker host bundle |
| [`test/`](test/) | cross-module contract suites, kept out of the shipping modules |

Each of [`controller/`](controller/README.md), [`dockerhost/`](dockerhost/README.md),
[`image/`](image/README.md), [`fake/`](fake/README.md),
[`frontend/`](frontend/README.md) and [`deploy/`](deploy/README.md) has a README
with the rules specific to it.

## Building and testing

Everything builds and tests **inside a container**. Neither a laptop nor CI is
expected to have a Go toolchain, and the generated contract artifacts must come
out byte-identical in both.

```sh
make generate         # deepcopy, the two CRDs and controller RBAC, from the Go types
make chart-gen        # copy the generated CRDs and RBAC into the runtime chart
make verify           # fails if any committed generated artifact is stale

make test             # contract tests
make backend-test     # needs a real PostgreSQL
make controller-test  # needs envtest
make dockerhost-test  # no Docker daemon needed
make image-test       # against fake/controlplane, in-process
make fake-test
make db-test          # needs a real PostgreSQL
make frontend-check   # type-check the UI

make images           # backend, controller, dockerhost, frontend and the agent images
make image-build      # the agent images alone; image-build-codex for one of them
make chart-lint chart-template chart-package
```

Test names are full sentences —
`TestAControllersLocalRetryIsANewAttemptAndNotANewEpoch` — and `-run` works
against them.

See [CLAUDE.md](CLAUDE.md) for the invariants worth knowing before changing
anything, and for how to run a single suite without the Makefile.

## Installing

```sh
helm dependency build deploy/charts/haliphron

helm install haliphron deploy/charts/haliphron \
  --namespace haliphron --create-namespace \
  --set database.dsn='postgres://...' \
  --set agent.images.claude-code=javdet/haliphron-agent-claude-code@sha256:...
```

Then install `deploy/charts/haliphron-runtime` into every cluster that should
run agents. The full procedure, including what to do about credentials, is in
[how to install the control
plane](docs/how-to/install-the-control-plane.md) and [how to register a target
cluster](docs/how-to/register-a-target-cluster.md).

Without Kubernetes, one Linux machine with Docker takes the place of a
cluster, and `install.sh --with-control-plane` can bring the control plane up
beside it for a small installation: see
[`deploy/dockerhost/README.md`](deploy/dockerhost/README.md).

## License

Haliphron is licensed under the [Apache License, Version 2.0](LICENSE).
Copyright 2026 Byvshev Sergey.
