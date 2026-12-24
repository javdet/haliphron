# The agent images

The last twelve inches: what the controller puts into the container, what the
image is obliged to do with it, what it produces and how it reports the result.
The contract is [docs/contracts/agent-runtime.md](../docs/contracts/agent-runtime.md);
this directory is its implementation.

The pod is the least trusted component in the system. It executes text that came
from outside, with tools that text selects, in a repository whose contents it
did not choose. Nothing here assumes otherwise.

## Layout

| Path | What |
|---|---|
| `entrypoint/` | the eighteen phases, as a package |
| `cmd/haliphron-entrypoint/` | the binary the image runs |
| `Dockerfile` | a common base — Debian slim, Node, non-root, read-only root — and a target for each agent, `claude-code`, `codex`, `opencode` and `antigravity`, with its CLI |

Inside `entrypoint/`, the files follow the pipeline rather than the type
hierarchy: `phases.go` is init, validate, fetch, checkpoint and role;
`inputs.go` reads the files a request arrived with from the controller;
`agent.go` and `runtimes.go` are auth, the MCP phases, run, parse and
claude-code and codex, `plugins.go` is the plugins phase, `opencode.go` and `opencode_plugins.go` are
opencode's configuration and the import of marketplace plugins into it,
`antigravity.go` and `antigravity_plugins.go` are the same for Google's `agy`,
`antigravity_policy.go` and `antigravity_shell.go` are the hook that decides its
tool calls, `mcp_proxy.go` is the local proxy that adds its MCP headers,
`persist.go` is output, persist and finalize, `git.go` is the two clone phases
(`clone`, `clone-extra`), `gitcreds.go` is the git credential the entrypoint
and the agent share, `report.go` is the completion webhook.

The entrypoint clones and does nothing else with git. A branch, a commit, a
push and a pull request are the agent's to make, with the run's git credential
— a token minted for the run or the operator's stored one — through the
credential helper and the `gh`/`glab` wrappers in `/haliphron/run/bin`.
`runner.go` is the spine and the only place that decides what happens after
something fails.

## The three rules

**A failure is classified by whoever has the cause, not the effect.** The
controller sees `exit 20`; this process saw "the forge answered 403 to the
clone". Every error carries an exit code, a reason and a
message, and [failure.go](entrypoint/failure.go) is where they travel together.
The distinction is not academic: a 403 classed as retryable spends three pod
runs discovering the same answer.

**What has been paid for is made durable before anything allowed to fail.**
`persist` runs immediately after the result exists and before anything else that
can fail, so a retry never pays for the model twice. This is the single most
load-bearing ordering decision in the contract, and
[TestAFailureAfterTheAgentLeavesTheResultAlreadyInStorage](../test/image/contract_test.go)
is what keeps it true.

**Nothing secret leaves.** Every byte uploaded goes through the redactor, and
the agent's child process gets an environment that was built rather than
inherited. Of what is secret it carries the model key, the MCP headers and the
role's `agent-env.json` variables, and nothing else: not the callback token, not
a presigned link, and the git token only through the credential helper and the
`gh`/`glab` wrappers, never as a variable. For claude-code it also carries the
container's `CLAUDE_CODE_*` settings.

## Running the tests

```sh
make image-test        # the phases, exit codes and output envelope, race-checked
make image-build       # the four images; image-build-codex for one
```

A build without `--target` fails on purpose. An image says which agent it carries
in `HALIPHRON_IMAGE_AGENT`, and refuses a run of another.

The binary has two subcommands that only antigravity's configuration calls:
`agy-hook`, which answers its hooks, and `mcp-exec`, which starts a stdio MCP
server.

The tests run against `fake/controlplane` in-process: every phase boundary,
every exit code and every branch of the resume rule, in under twenty seconds
and without a cluster, a backend or MinIO.

Three rows of the contract's checklist are not reachable from there and belong
to `docker run` — that the container starts as non-root, that it needs no write
outside an emptyDir, and that it completes a run under `--read-only` with tmpfs
on the four writable directories (five with `/repos`, for a run with extra
repositories). `fake-controlplane -prepare` stages a run for exactly that; see
the header of
[fake/cmd/fake-controlplane](../fake/cmd/fake-controlplane/main.go) for the
command.

## What is deliberately not here

- **A repository cache.** Cloning a monorepo every run costs minutes; a PVC with
  a bare mirror and `--reference` is the answer, and it waits until clone time
  is a noticeable share of the duration.
- **Live log streaming.** Chunks work identically for a cluster on a laptop and
  one behind NAT, and they outlive the pod.
- **Cost verification.** The pod is an interested party and its arithmetic is
  untrustworthy by construction. Metering belongs at a proxy in front of the
  model.
