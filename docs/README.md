# Haliphron documentation

Haliphron runs headless coding agents — claude-code, codex, opencode, antigravity — as one-shot
Kubernetes Jobs, or as containers on a single Docker host, on request from REST, MCP,
Slack, Mattermost, Telegram, an Alertmanager alert, a Jira rule, a schedule or a UI. It is delivered
on-prem and single-tenant, as two Helm charts and a Docker host bundle.

The documentation is in four parts, and which one you want depends on what you
are doing right now.

## [Tutorial](tutorials/)

A lesson. [Your first agent run](tutorials/your-first-agent-run.md) takes you
from an empty cluster to an open pull request in about thirty minutes, so that
the rest of these pages have something to attach to.

Start here if Haliphron is new to you.

## [How-to guides](how-to/)

Recipes for people at work: installing the control plane, registering a
cluster, submitting runs, continuing one as a conversation, defining roles,
managing credentials, limiting the repositories runs may name, connecting chat
bots, Alertmanager and Jira, and working out why a run failed.

Start here if you know what you want and need the steps.

## [Reference](reference/)

The machinery described: the [REST API](reference/rest-api.md), the [MCP
tools](reference/mcp-tools.md), every [environment
variable](reference/configuration.md), every [Helm
value](reference/helm-values.md), the [role spec](reference/role-spec.md), and
the [statuses and exit codes](reference/statuses-and-exit-codes.md) a run is
described in.

Start here if you need to look something up.

## [Explanation](explanation/)

Why the system is shaped this way — [the pull
model](explanation/the-pull-model.md), [the untrusted agent
pod](explanation/the-untrusted-agent-pod.md), [leases, epochs and
attempts](explanation/leases-epochs-and-attempts.md), [waiting for child
runs](explanation/waiting-for-child-runs.md), [cooperative
locks](explanation/cooperative-locks.md), [run notes](explanation/run-notes.md),
[alert throttling](explanation/alert-throttling.md), and [what "Succeeded"
means](explanation/what-succeeded-means.md).

Start here if you want to understand the design rather than operate it.

## Also in this directory

Two kinds of document sit alongside the four quadrants and follow different
rules.

**[The contracts](contracts/)** — `cluster-api.md`, `agentrun-crd.md`,
`agent-runtime.md`, `run-store.md` and `docker-host.md` — are normative
specifications of the five seams between the components. Tests parse the
tables in `agent-runtime.md`: editing one without editing the Go fails a test. See [why the contracts are
normative](explanation/why-the-contracts-are-normative.md).

**[architecture.md](architecture.md)** is the original design record: a dated
argument for the decisions the system rests on. It is not maintained against
the code, and describes several things that do not exist. Read it for the
reasoning; read the pages above for what was built.

## Status

This is phase 1 of five: the vertical `run_agent` slice, complete through
every layer, plus the scheduler, built ahead of its phase, and a second runtime
for a single Docker host. There is no workflow engine — it is designed and not
implemented. The documentation describes what is built.
