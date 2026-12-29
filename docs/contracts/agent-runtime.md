# Agent image runtime contract — semantics

Status: ready for implementation
Date: 2026-09-17
Shape: [api/runtime/v1](../../api/runtime/v1) — the four callback endpoints and
the `output.json` schema; [api/run/v1/runtime.go](../../api/run/v1/runtime.go) —
variables, paths, phases; [api/run/v1/progress.go](../../api/run/v1/progress.go) —
the phase report and the artifact acknowledgement;
[api/run/v1/completion.go](../../api/run/v1/completion.go) — the report
Basis: [architecture.md](../architecture.md), sections 8, 10, 11, 12.2, 13.5, 14, 15;
[cluster-api.md](cluster-api.md), [agentrun-crd.md](agentrun-crd.md)

The first two contracts describe how work reaches the cluster and turns into a
Job. This one describes the **last twelve inches**: what the controller puts
into the container, what the image is obliged to do with it, what it produces
and how it reports the result.

It is also the only one of the three that can be verified without a cluster at
all. The image has neither a lease nor reconciliation: `docker run` with a set
of variables, a directory of secrets and an address to knock on. That is why the
"image" track proceeds fully autonomously once this document is fixed, rather
than against a fake.

Section [18](#18-deltas) lists the deltas this work introduced into the previous
two contracts and into the architecture document; the edits are **applied**, and
the table is kept as a log. Section [20](#20-deferred) is what we decided not to
do in v1.

---

## 1. Contract boundaries

| What | Where |
|---|---|
| backend ↔ controller | [Cluster API](cluster-api.md), contract 1 |
| controller ↔ kubernetes | [CRD `AgentRun`](agentrun-crd.md), contract 2 |
| controller ↔ agent pod | **this contract** |
| pod ↔ the artifact store | this contract, section 9 (which of the two paths — contract 1, `ArtifactBundle`) |
| client ↔ backend | the external REST `/api/v1` |

**The same contract on a Docker host.** Everything here applies unchanged to a
container started by the Docker host controller (`haliphron-dockerhost`,
[docker-host.md](docker-host.md)) as to a pod started by a Job. Wherever this
document says "pod", read "the agent container" there: the image gets the same
variables, the same files under the same paths, the same four writable
directories over a read-only root, the same uid, and talks to the same four
callback paths. The only difference the image can observe is that
`HALIPHRON_PROMPT` is a literal value in the container's configuration rather
than a `secretKeyRef` — the image reads a variable either way. The one thing a
Docker host does not offer is environments: it mounts none and refuses a lease
that names one, so its container never has `HALIPHRON_ENVIRONMENTS`.
[docker-host.md](docker-host.md) §5 states what that controller sets on the
container, item by item, as section 11 of the CRD contract does for the Job.

The pod is the **least trusted component in the system**. It executes text that
came from outside, with tools that this text selects, in a repository whose
contents also influence the model's behavior. Everything in this document starts
from the assumption that the agent may do anything available to it — not because
it is malicious, but because from inside the pod there is nothing to distinguish
"did what it was asked" from "did what it read in the README".

Hence three cross-cutting rules, to which half the decisions below reduce:

1. **The pod is given exactly what it needs for its work, and not one byte
   more.** No storage credentials in either artifact mode: in the default relay
   mode it addresses no store at all, and in object-store mode it gets presigned
   links to its own prefix. No ServiceAccount token. No backend token. The git
   token is the one credential the agent itself is handed (section 2.2), and its
   reach is the operator's choice: with a GitHub App it is minted for the run,
   opens the run's repositories only and lives an hour; otherwise it is the
   operator's stored token unchanged (`StoredGitToken` in
   `backend/app/materials.go`), and its reach is whatever that token's is.
2. **Everything the pod produces is durable before it is announced** (P5). The
   webhook is an optimization, not a correctness condition. "Durable" is
   whatever outlives the pod — the controller's acknowledgement, or the object
   store — and never necessarily a bucket.
3. **What the pod says about itself is data, not truth.** Cost, tokens and
   duration are self-declared. The backend checks them against what it observes.

---

## 2. What the pod receives

### 2.1 Environment variables

The controller sets these on the agent container. All of them are
**non-secret**, and that is a property rather than a coincidence: they are
visible in `kubectl describe pod`, they land in `/proc/self/environ`, and they
are inherited by every child process, including the agent itself.

| Variable | Req. | Source | Meaning |
|---|---|---|---|
| `HALIPHRON_CONTRACT` | yes | controller | The major version of the runtime contract the controller expects. A mismatch with the image's own means exit 30 before anything else |
| `HALIPHRON_RUN_ID` | yes | `spec.runID` | The run's ULID; the correlation key for everything — logs, metrics, objects in storage |
| `HALIPHRON_ATTEMPT` | yes | `status.attempt` | The attempt number, from 1. Decides whether to read the checkpoint |
| `HALIPHRON_CLUSTER_ID` | no | controller | For logs and for investigating incidents across several clusters |
| `HALIPHRON_CALLBACK_URL` | yes | controller | Where to send the report. Cluster-local; the backend cannot know it |
| `HALIPHRON_GRACE_SECONDS` | yes | controller | The pod's `terminationGracePeriodSeconds`. Provided so the entrypoint can plan its shutdown rather than guess how long it has between SIGTERM and SIGKILL |
| `HALIPHRON_AGENT` | yes | `spec.agent` | `claude-code`, `codex`, `opencode` or `antigravity`; the runtime switch |
| `HALIPHRON_MODEL` | yes | `spec.model` | A provider-qualified identifier |
| `HALIPHRON_ROLE` | no | `spec.role` | The role name; determines which files the chain in section 7 looks for |
| `HALIPHRON_TIMEOUT_SECONDS` | yes | `spec.runtime.timeoutSeconds` | The budget for the **`run` phase**, not for the whole pod |
| `HALIPHRON_MAX_TURNS` | no | `spec.runtime.maxTurns` | |
| `HALIPHRON_PERMISSION_MODE` | no | `spec.runtime.permissionMode` | Already reconciled with the policy ceiling; the entrypoint does not recompute it |
| `HALIPHRON_ALLOWED_TOOLS` | no | `spec.toolPolicy.allow` | Comma-separated |
| `HALIPHRON_DENIED_TOOLS` | no | `spec.toolPolicy.deny` | Comma-separated |
| `HALIPHRON_REPO_URL` | no | `spec.repo.url` | Empty means a run without a repository, which is a legal case |
| `HALIPHRON_GIT_PROVIDER` | no | `spec.repo.provider` | `github`, `gitlab`, `none` |
| `HALIPHRON_BASE_BRANCH` | no | `spec.repo.baseBranch` | |
| `HALIPHRON_CLONE_DEPTH` | no | `spec.repo.cloneDepth` | 0 means a full clone |
| `HALIPHRON_SUBMODULES` | no | `spec.repo.submodules` | |
| `HALIPHRON_LFS` | no | `spec.repo.lfs` | |
| `HALIPHRON_EXTRA_REPOS` | no | `spec.extraRepos` | A JSON array of `{url, provider, baseBranch, path, cloneDepth}`, absent for a run with one repository or none. Each is cloned to `/repos/<path>` by the `clone-extra` phase, on its base branch (section 12). Set only with `HALIPHRON_REPO_URL`. More than 31 entries, an entry with no url, a path outside `[A-Za-z0-9][A-Za-z0-9._-]{0,63}`, a repeated path, an unknown provider or a negative clone depth is exit 30, `MalformedConfiguration` |
| `HALIPHRON_ENVIRONMENTS` | no | `spec.runtime.environments` | Comma-separated environment names, in the role's order, absent for a run with none. Each is a read-only directory at `/opt/env/<name>` (section 2.3); its `bin` is appended to the agent's PATH. More than 8 names, a name outside `[a-z0-9][a-z0-9._-]{0,62}` or a repeated name is exit 30, `MalformedConfiguration`; a directory that is missing or empty is exit 30, `EnvironmentMissing` |
| `HALIPHRON_PROMPT` | yes | the per-run Secret, key `prompt` | **The task.** Set through `valueFrom.secretKeyRef`, never as a literal: prompts carry customer context, and a secretKeyRef keeps the text out of the Job's spec and out of `kubectl describe pod`. Bounded at 512 KiB by the backend at admission |
| `HALIPHRON_PROMPT_SHA256` | yes | `spec.promptSHA256` | The digest of the value above. A mismatch means exit 30 |
| `HALIPHRON_COMPLETED_PHASES` | no | `.status.completedPhases` | Comma-separated phases an earlier attempt of this run got through. Absent on a first attempt, which is a normal answer and not a failure |
| `HALIPHRON_ARTIFACT_MODE` | no | `spec.artifactMode` | `relay` or `object-store`. Absent reads as `relay` |
| `HALIPHRON_LOG_CHUNK_SECONDS` | no | `spec.observability.logChunkIntervalSeconds` | The log chunk upload interval |
| `HALIPHRON_OTLP_ENDPOINT` | no | `spec.observability.otlpEndpoint` | Empty means no spans are emitted; `phaseTimings` remain |
| `HALIPHRON_TRACEPARENT` | no | `spec.observability.traceparent` | The parent context: workflow → step → attempt |
| `HALIPHRON_STORAGE_PREFIX` | no | controller | Informational, for log readability. There is deliberately no companion bucket variable: the pod addresses no bucket by name in either mode |
| `HALIPHRON_IMAGE_VERSION` | no | image | Baked in at build time, returned in the report |
| `HALIPHRON_IMAGE_AGENT` | no | image | Baked in at build time: the one agent whose CLI the image carries (section 8). A run of another agent is exit 30, `WrongAgentImage`, before anything else. Absent in an image that does not say, which is then not checked |
| `HALIPHRON_SESSION_IDLE_SECONDS` | no | `spec.session.idleTimeoutSeconds` | Present only for a run with a session, and its presence is what makes the run one (§14a): the pod waits this long after a turn for a message before it ends the session |
| `HALIPHRON_SESSION_MAX_SECONDS` | no | `spec.session.maxLifetimeSeconds` | Counted from the start of the first turn; no turn starts after it. Set with the one above, or the pair is exit 30, `MalformedConfiguration` |
| `HALIPHRON_SESSION_MAX_TURNS` | no | `spec.session.maxTurns` | Turns of the session, the first included. Set with the one above |

The list is normative: it also lives as `ContractEnv` in
[api/run/v1/runtime.go](../../api/run/v1/runtime.go), and the contract test
fails the build if this table and the constants have drifted apart.
Documentation that can drift from the code is not documentation, it is a
hypothesis.

Runtime-specific variables (`ANTHROPIC_*`, `OPENAI_*`, `CLAUDE_CONFIG_DIR`,
`CODEX_HOME`, `OPENCODE_*`, `GEMINI_API_KEY`) are set **by the entrypoint, not the controller** —
from the secrets and from `HALIPHRON_MODEL`. Their names belong to the agent's
CLI, and the controller has no business knowing that for codex the key is
called `OPENAI_API_KEY`: when opencode arrived as the third runtime, with its
configuration in a variable of its own, what changed was the image and not the
controller, and the same held for antigravity, the fourth.

### 2.2 Secret material as files, not variables

The per-run Secret is **mounted as a volume** at `/haliphron/secrets/`, mode
`0400`, owned by the agent's user.

This is a delta against contract 2, which had `envFrom` (R1), and it has two
independent reasons, either of which would have sufficed.

**Mechanical.** The Secret's keys are fixed by contract 1: `prompt`,
`git-token`, `llm-api-key`, `llm-base-url` when the key belongs to a gateway,
`mcp.json`, `callback-token`, `presigned.json` in object-store mode,
`agent-env.json` when the role adds variables to the agent's environment,
`inputs.json` when files were sent with the request (section 2.4), and
`git-tokens.json` when the run has extra repositories or a token that expires. All but the first are
invalid environment variable names.
`envFrom` silently skips such keys, leaving an Event in the namespace — which
means the pod starts with no git token, no MCP configuration and no credentials
at all, and the first intelligible message about it is a clone that failed to
authenticate.

**Substantive.** Environment variables are inherited. The agent is a process we
start ourselves inside the pod, and section 1 says of it that it may do anything
available to it. It needs the write presigned links, the callback token and the
git token for nothing at all: the entrypoint handles those before and after the
run. In files the agent **can** read but does not get for free, they at least do
not land in the log at the model's first `env` in its output.

This is protection against accident, not against malice. There is no isolation
inside a single pod and there cannot be: the agent has a shell. The boundary
runs not here but along the scope of the secrets themselves — a git token that
is hour-long and repo-scoped when a GitHub App mints it, and as wide as its
account when the operator stored it (section 1), presigned links to its own
prefix, no ServiceAccount token.

**What the entrypoint exports to the agent's child process:** the model key
under the name the CLI expects, the MCP header values (section 8), the
variables in `agent-env.json`, and, for claude-code, the container's Claude Code
settings (below). Nothing else secret: beside them it gets only `HOME`, its
`PATH`, the CLI's own configuration and cache variables (sections 2.3 and 8),
git's `safe.directory` for its work trees, and the run's own coordinates — `HALIPHRON_RUN_ID`,
`HALIPHRON_ATTEMPT` and the paths of the output file and the artifacts
directory. The rest stays in the entrypoint's environment and in files.

**The git credential is the agent's too, through a helper and never as a
variable.** A run with a repository and a git token gives the agent the run's
credential helper in its git configuration (`credential.helper`,
`credential.useHttpPath`, as `GIT_CONFIG_*` pairs) and `gh` and `glab`
wrappers ahead of the real ones on its `PATH`, each reading the working
repository's token from its file at every call. A branch, a commit, a push and a
pull request are the agent's to make — the entrypoint makes none of them — and
none can be made without the credential. Which token it is, is the operator's
choice where the token is configured: one minted for the run (a GitHub App
installation token, its repositories only, refreshed before it expires and
revoked when the run ends), or a token the operator stored, which is as wide as
the account that made it and never expires. The agent executes what the model
decides in a repository that may carry a prompt injection, so a stored token is
a token the agent can be talked into leaking: the operator is told so where it
is configured, and a narrowly scoped, short-lived token is the only safe kind to
store. A run without a repository gets no git credential, whatever its
marketplace was cloned with.

**`agent-env.json` is the one deliberate exception to ADR 33** (ADR 39 in the
architecture). It is a JSON object of variable name to value: the role's literal
`env` whose names are not reserved, and the values of the managed secrets the
role's `secretEnv` names, resolved by the backend when it cuts the lease. A
secret that is gone by then is left out with a warning in the backend's log
rather than failing the lease. The key is absent when the role adds nothing.

It exists because a plugin's MCP server that needs a credential — a chat bot's
token, typically — can only be given one through the environment of the CLI
that starts it: claude-code expands `${NAME}` in a plugin's `.mcp.json` from its
own environment, and there is no file it could be pointed at instead. The agent
can read that environment. The role is the decision to accept that, which is why
the variables come from the role and never from a run request.

Two rules keep the exception from reaching anything else:

- **Reserved names are refused on both sides.** A name starting `ANTHROPIC_`,
  `CLAUDE_`, `CODEX_`, `OPENAI_`, `OPENCODE_`, `HALIPHRON_` or `GIT_`, or one of `PATH`,
  `HOME`, `USER`, `SHELL`, `TMPDIR`, `GH_TOKEN`, `GL_TOKEN`, `GITHUB_TOKEN`,
  `GITLAB_TOKEN`, `LD_PRELOAD`, `LD_LIBRARY_PATH` and `NODE_OPTIONS`, is refused
  when the role is saved, and a file carrying one fails the pod with exit 30,
  `MalformedSecret`. One list, `AgentEnvName` in
  [api/run/v1/agentenv.go](../../api/run/v1/agentenv.go), by the rule
  `ArtifactKey` states: a role that could set `ANTHROPIC_BASE_URL` could send
  the model key to a host of its choosing. The pod refuses rather than drops,
  because a name one side accepts and the other discards is a variable the role
  believes it set. A file that is not an object of strings is exit 30 as well.
  A run of `antigravity` also reserves `GEMINI_*`, `AGY_*`, `ANTIGRAVITY_*` and
  `GOOGLE_GEMINI_BASE_URL` (`AgentEnvNameFor`). Only that run: in a role of
  another agent `GEMINI_API_KEY` is a key for a tool the agent calls.
- **Every value that is not the role's literal `env` is redacted.** The file does
  not say which values are credentials, and the container does: the controller
  sets the literal `env` on it, and never a `secretEnv`. A variable the
  container holds under the same name with the same value is not a secret and is
  not redacted. Every other one is redacted (section 11), including a
  `secretEnv` that replaces a literal of the same name.

The variables are appended after the runtime's own, and the log names them
without their values.

**Claude Code settings come from the container.** A claude-code run passes on
every container variable named `CLAUDE_CODE_*`, whether the role's `env` or an
image built on this one set it. Left out are the names that choose a credential,
a provider or an endpoint:

- a name containing `OAUTH`, `API_KEY` or `CREDENTIAL`;
- a name starting `CLAUDE_CODE_USE_` or `CLAUDE_CODE_SKIP_`;
- a name ending `_URL`, `_TOKEN` or `_AUTH`;
- `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC`, which the entrypoint sets.

The rule is `ClaudeSettingName` in
[api/run/v1/agentenv.go](../../api/run/v1/agentenv.go). A left-out name is
ignored, not an error. The entrypoint's own variables override a passed one. The
values are not secret and are not redacted; the log names the variables. These
names stay reserved in `agent-env.json`, so a backend never sends them there and
an image older than this rule still starts, without the settings.

**`git-tokens.json`** is the git credential of a run with extra repositories or
with a token that expires: a JSON object of scope to `{"provider", "token",
"expiresAt"}`. A scope is a host as git names it to a credential helper
(`host[:port]`), or `host[:port]/owner` for a token that opens one owner's
repositories only — a GitHub App mints one per installation, and an
installation is one owner. `expiresAt` is set on a token minted for the run and
absent on one an operator stored. There is one entry per scope of
`HALIPHRON_REPO_URL` and `HALIPHRON_EXTRA_REPOS` the backend holds a token for;
a host with owner entries also has a plain host entry, holding the working
repository's token, for an image that predates owner scopes. `git-token` is
still written beside it with the working repository's token. The `auth` phase
writes each token to a file of its own under `/haliphron/run/git-tokens/`
(0400), and the credential helper answers **only the hosts of the run's own
repositories**, each from its own file; on a host with owner entries it answers
per owner only (git is asked with `credential.useHttpPath`, so the helper sees
the path), and its plain host entry is not used. A scope in the file that no
repository of the run is on gets no answer, and neither does anything else.
The `gh` and `glab` wrappers the agent is given (section 2.2) read the working
repository's token.
Every token is redacted, a refreshed one included. A file that is not such an
object, or that names a scope with a quote, whitespace, a second slash or no
host, is exit 30, `MalformedSecret`.

### 2.3 The prompt is the one exception, and it is a deliberate one

`HALIPHRON_PROMPT` is an environment variable sourced from a key of the same
Secret, through `valueFrom.secretKeyRef`. Everything above argues that Secret
keys should not become environment variables. This one does, and the distinction
is not a compromise.

ADR 33 keeps secret *material* out of the environment because the agent inherits
the pod's environment and is assumed capable of exfiltrating whatever it can
read. The prompt is the one value the agent is *meant* to read: it is the task.
Nothing is protected by withholding it from the process whose entire purpose is
to act on it, and the entrypoint writes it to a file for the CLI in any case.

What the Secret buys is a different property. Prompts carry customer context, so
a field in the CR's `spec` would put them into `kubectl get agentrun -o yaml`
and into every GitOps diff. A `secretKeyRef` keeps the text out of the CR, out
of the Job's spec and out of `kubectl describe pod` — and it names **one key**,
which is exactly the difference between it and the `envFrom` failure mode above.

The cost is a ceiling, stated rather than discovered. A Secret is hard-capped at
1 MiB across all of its keys, and this one also carries the git token, the model
key and `mcp.json`; the backend therefore refuses a prompt over 512 KiB at
admission, with a 413 naming the limit. A workflow step whose accumulated
context outgrows that is a real case, and the answer is to summarise upstream
output into the step's input rather than to grow the envelope. It is paid in
exchange for a system that starts a run without an object store.

### 2.3 Filesystem layout

```
/workspace/                          the repository clone; the agent's working directory
/workspace/.haliphron/               exchange with the agent
/workspace/.haliphron/output.json      ← written by the agent: the payload only
/workspace/.haliphron/artifacts/       ← written by the agent: files that must be kept
/workspace/.haliphron/inputs/          → written by the inputs phase: files sent with the request, 0444
/repos/<path>/                       an extra repository, one per HALIPHRON_EXTRA_REPOS entry
/opt/env/<name>/                     an environment, read-only, one per HALIPHRON_ENVIRONMENTS name
/haliphron/role/                     the role ConfigMap, read-only
/haliphron/secrets/                  the run Secret, read-only, 0400
/haliphron/run/                      the entrypoint's private state
/home/agent/                         HOME, emptyDir: CLI caches, gh/glab configs
/tmp/                                emptyDir
```

**The clone occupies all of `/workspace`, not a subdirectory.** Agents write
paths relative to the working directory, and every extra level makes "the file
`src/main.go`" ambiguous between the repository and the pod. The price of this
decision is that `.haliphron` ends up inside the git working tree, where the
agent's own `git add -A` would pick it up. The entrypoint is therefore
**obliged** to append `.haliphron/` to `.git/info/exclude` right after the
clone, before the agent starts (R13). Not to `.gitignore`: that is a repository
file, and editing it is a change that would ride along into whatever the agent
commits.

**`/haliphron/run/` is outside the working tree and outside everything the agent
is pointed at.** That is where the downloaded prompt, the accumulating log and
the checkpoint live. A prompt injection that talks the agent into "rewriting its
instructions" will rewrite a file nobody else reads.

**The extra repositories are beside the workspace, never inside it.** A
repository nested in the working tree is a second `src/main.go` for the agent
to confuse with the first, a tree every recursive search walks, and a directory
no CLI can be told is separately writable. `/repos` is a fifth emptyDir (a fifth
named volume on a Docker host), mounted only when `HALIPHRON_EXTRA_REPOS` is
set, so every other pod keeps the spec it always had.

**Environments are read-only toolchains beside everything else.** Each name in
`HALIPHRON_ENVIRONMENTS` is a volume the cluster prepared — a PVC or an image
volume; which one is the controller's configuration, and the pod is not told —
mounted read-only at `/opt/env/<name>`. In the `validate` phase, before
anything costs money, the entrypoint checks that each is a non-empty directory, and refuses with exit 30,
`EnvironmentMissing`, when one is not: a volume the cluster silently dropped (an
image volume on a cluster with the feature gate off) would otherwise give an
agent without its toolchain, and an agent without its tools does not fail, it
does something else (section 15). Each environment's `bin`, if it has one, is
**appended** to the agent's `PATH`, in the role's order:

- appended, not prepended, so a tool the image ships — `git`, `node`, `gh`,
  `glab` — always wins. The Claude Code CLI is a node script; an environment
  carrying an older node first on the PATH would break the agent itself;
- to the agent's PATH only. The git, forge and plugin commands the entrypoint
  runs itself, with the token in reach, keep the image's PATH: a volume can add
  to the agent's tools and can never substitute a `git` for the process that
  holds the credential.

The agent is told in its system prompt which environments it has and that they
are read-only, so it does not try to install into them.

**There are exactly four writable directories** — `/workspace`,
`/haliphron/run`, `/home/agent`, `/tmp` — and all four are emptyDir; a run with
extra repositories has `/repos` as a fifth. The
container root is **read-only** (R6). That is achievable rather than a pious
wish, under one condition: every CLI cache is redirected into `$HOME` through
`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `OPENCODE_CONFIG_DIR`, `XDG_CACHE_HOME`,
`XDG_DATA_HOME`, `npm_config_cache`. This is
verified by running the image under `docker run --read-only` with three tmpfs
mounts, not by argument — see the checklist in section 19.

### 2.4 Input files

A person who attaches a screenshot, a log or a PDF to a chat message addressed
to the bot gets an agent that can see it. The file reaches the pod by a path
with three hops, and every hop is fixed by a rule stated elsewhere:

1. **The backend downloads it, never the pod.** The backend already holds the
   bot's credential; the pod is untrusted, and a chat token in it would be a
   chat token handed to a prompt injection. The backend sniffs the type from the
   bytes, applies the caps, stores the file under `runs/{id}/inputs/` and writes
   the manifest with the run.
2. **The controller fetches it before it acknowledges the lease**
   ([cluster-api.md](cluster-api.md) §4), onto its own volume, and checks the
   digest. Nothing starts before the acknowledgement, and a run the controller
   holds still starts while the backend is down.
3. **The pod reads it from the controller**, over the callback Service it already
   reaches with the callback token: `GET {HALIPHRON_CALLBACK_URL}/inputs?runID=…&key=…`.
   No new credential, no new egress rule, and the same on the Docker host.

**The manifest.** The controller writes the lease's `inputs` into the per-run
Secret under `inputs.json`: `{"inputs":[{"key","name","mediaType","sizeBytes","sha256"}]}`.
Absent when the run has none — the normal case, and not a failure. `key` is
relative to the run's prefix, `inputs/<n>-<name>`, and passes `InputKey` in
[api/run/v1/inputs.go](../../api/run/v1/inputs.go) — one allow-list, applied by
the backend, the controller and the pod alike, refusing rather than repairing.
`name` is what the person called the file and is display only. `mediaType` is
what the bytes sniffed as at admission. The names are customer context, which
is why the manifest is in the Secret and not the CR.

**The inputs phase** (section 3) reads the manifest, fetches each entry, checks
its size and `sha256`, and writes it with mode `0444` as
`/workspace/.haliphron/inputs/<n>-<name>` — the key without its prefix. A file
already there from an earlier attempt in the same emptyDir is replaced. The
directory is inside `.haliphron/`, which `.git/info/exclude` already keeps out
of every commit. Neither the names nor the bytes are logged: they are what a
person sent, and the run log is uploaded.

Each fetch is tried up to four times; transport errors, a cut body and any 5xx
are retried, while 400, 401, 404, 409 and a size or digest mismatch are final.
A digest header that disagrees with the manifest is refused. A resumed attempt
that skips `run` skips `inputs` too: the model will not see the files again.

A failure is exit 21, class `infra`, retried: the controller held the file when
it acknowledged, so a transfer that failed is a transfer that can succeed. The
reasons are `InputDigestMismatch`, `InputUnavailable`, `InputRefused` and
`InputUnwritable`. A manifest that does not parse — bad JSON, a key `InputKey`
refuses, a duplicate key, a digest that is not 64 lowercase hex, a negative
size — is exit 30, `MalformedSecret`, at secret load, like the other files in
the mount.

**The callback route** answers only for keys in the requesting run's own
manifest: `400` for a key outside the allow-list, `401` for a token that does not
match the run, `404` for a key the manifest does not name, `409` for a run this
cluster does not hold, `503` when the controller cannot read its copy right now
(the pod retries that one). `200` streams the bytes with `X-Haliphron-SHA256`.

**What the agent is told.** The prompt carries an "attached files" block after
the request: each delivered file's path, its name, type, size and who posted
it, and one line telling the agent to open images and PDFs with its
file-reading tool. A file that could not be delivered — over a cap, a type the
agent cannot read, a download that failed — is still named, as *not
available* with the reason, so the agent says it cannot see it instead of
guessing what it showed. claude-code opens images and PDFs with its `Read`
tool, and the block says so when the role denies it; codex is given each image
with `--image` at start, and reads PDFs and text as files; opencode is given
each image with `--file`, and reads PDFs and text with its `read` tool, which
the role's `Read` denial reaches; antigravity reads all of them with its own
file tool, which the denial reaches too.

---

## 3. Phases

`run_attempts.completed_phases` holds these names, `phaseTimings` in the report enumerates
the same ones, and the UI groups its timeline by them. The names are contract,
not logging.

| # | Phase | What it does | Failure |
|---|---|---|---|
| 1 | `init` | Runtime identity, directory preparation, `.git/info/exclude` | 30 |
| 2 | `validate` | Checks the variables and the presence of the secret files | 30 |
| 3 | `fetch` | Read `HALIPHRON_PROMPT`, sha256 check | 30 |
| 4 | `checkpoint` | Read `HALIPHRON_COMPLETED_PHASES`; absent is a normal answer | — |
| 5 | `auth` | Model credentials, git credential helper, `gh`/`glab` | 30 |
| 6 | `clone` | Clone and check out the base branch | 20 / 30 |
| 7 | `clone-extra` | Clone each extra repository into `/repos/<path>` — at its depth, on its base branch or the remote's default — with the working repository's submodules and LFS; a run without extra repositories skips it | 20 / 30 |
| 8 | `inputs` | Fetch the files sent with the request from the controller into `.haliphron/inputs/`; absent manifest, or a resumed attempt that will not run the model, is a skip | 21 / 30 |
| 9 | `role` | The resolution chain, intersected with the policy ceiling | 30 |
| 10 | `plugins` | Register the role's marketplaces and install its plugins; best effort, except that a role `plugins.json` that cannot be read or does not validate, or a repository settings file that cannot be read, fails | 30 |
| 11 | `mcp-prepare` | Render the MCP configuration for the runtime, secrets by reference | 30 |
| 12 | `mcp-verify` | Check that the servers came up | 30 |
| 13 | `run` | The agent CLI under a timeout, tee'd to the log and chunked upstream | 10 / 11 |
| 14 | `parse` | Normalize the runtime's output into `result.md` and `usage` | 10 |
| 15 | `output` | Wrap the agent's output in the envelope, validate against the node schema | 12 |
| 16 | `persist` | Upload `result.md`, `output.json` and the log so far | 21 |
| 17 | `finalize` | Upload the final log and `completion.json` | 21 |
| 18 | `notify` | POST the report to the controller | — |

There is no git phase after the agent. The entrypoint clones and checks out the
base; it creates no branch, commits nothing, pushes nothing and opens no pull
request. Whether the work becomes a branch, a commit, a push or a pull request,
and what each is called, is the agent's decision, made with the run's git
credential (section 2.2) and outside the orchestrator. The report carries
nothing about it: a pull request the agent opened is in its result, in its own
words.

`inputs` comes after `clone` because the clone owns the whole workspace and
cannot clone into a directory that already holds files, and before `role` and
the agent because the agent is told the files are there (section 2.4).

`clone-extra` is a phase of its own rather than the tail of `clone` so that the
timeline says which clone failed and took the time. A failure there abandons the
run like a failed `clone`: nothing has been paid for, and an agent started
without a repository its task spans would do part of the work and report
success.

### Why `persist` comes right after the result

In the architecture document the upload stood near the end, just before
`notify`. The "upload before notification" ordering is correct there and is
preserved, but it is not enough, and a single scenario shows why (R2):

> The agent worked for forty minutes and twenty dollars. Something after it
> failed — the pod was evicted, the node drained. Retryable. The second attempt
> reads the checkpoint, sees `run: ok`, skips the model — and **finds the result
> nowhere**: `result.md` and `output.json` existed only in the filesystem of a
> pod that has already been deleted.

An idempotent retry (ADR 19) promises not to pay for the model twice. That
promise is not kept if what becomes durable is only what has already survived
the very phases that fail. `persist` therefore runs **immediately after the
result is obtained**, and before anything that is entitled to fail with a
retryable class.

`finalize` remains: it appends the rest of the log and writes
`completion.json`. But everything that has been paid for is already stored by
then.

### `fetch` and `checkpoint` survived losing their round trips

Both phases used to be presigned GETs and are now reads of the environment. They
remain phases, and that is deliberate rather than inertia: the names here key
the checkpoint, they are the `phase` field of `PhaseTiming`, and the UI groups a
run's timeline by them. Deleting two of them to save two lines of entrypoint
would have been a breaking change to three contracts in exchange for nothing.

What changed is their exit codes, and the change is the point. `fetch` could
fail with 21 because a signature had expired; `checkpoint` could fail with 21
for the same reason, on the path whose whole purpose was to stop a retry paying
for the model twice. Neither can now fail for a reason unrelated to the run — a
digest mismatch is still 30, and an absent checkpoint is a skip.

### Skips are a normal outcome

`skipped` is a full-fledged `outcome`, not a synonym for failure. A run without
a repository skips `clone` and `clone-extra`, a run with
one repository skips `clone-extra`, and a run without input files skips
`inputs`. A resumed attempt skips
everything from `clone` to `persist` (section 6). A run with no declared node schema passes
`output` in a single step. A phase missing from `phaseTimings` and a phase
marked `skipped` are two different messages, and the second is more useful.

**What a failure stops.** A failure before `run` abandons every later phase
except the epilogue (`parse`, `output`, `persist`, `finalize`, `notify`, which
still leave a `result.md` stub and the report): nothing has been produced, and
starting the agent in a workspace that was never prepared would only add a
second, misleading failure. A failure from `run` onwards abandons nothing —
every later phase still runs, and the first failure is the one reported.

---

## 4. Exit codes

The one channel that survives everything: the controller sees it from the pod's
status even if the pod never managed to say anything.

| Code | Class | Meaning | Auto-retry |
|---|---|---|---|
| 0 | `none` | Success: the agent CLI exited zero. Nothing more is implied | — |
| 10 | `agent` | The agent CLI exited non-zero | No |
| 11 | `agent` | The `run` phase timed out | No |
| 12 | `agent` | `output.json` is missing or does not pass the node schema | No |
| 20 | `git` | A clone failed for a surmountable reason | Yes |
| 21 | `infra` | A transfer with the artifact port failed: a relay POST, a presigned PUT, or reading an input file from the controller | Yes |
| 30 | `config` | Incomplete configuration, an insurmountable access failure, MCP servers did not come up | No |
| >128 | `infra` | A signal: OOMKilled, eviction, drain, cancellation | Yes |

The table is normative and matches `FailureClassForExitCode` in
[api/run/v1/phase.go](../../api/run/v1/phase.go) — a test checks it.

**Code 21 is a delta (R3).** Without it an upload failure is expressed as code
30, which is not retried, and a run whose result has already been obtained dies
for good — even though the cluster knows how to fix exactly this breakage. In
relay mode the controller was restarting and the next attempt finds it back; in
object-store mode the controller reissues the bundle before any attempt past the
first (D5 of contract 1). It is the one failure the cluster repairs by itself,
and it is obliged to be retryable.

It also became rarer. Two of its causes are gone with the reads they belonged
to: a run can no longer fail before it starts because the signature on
`prompt.txt` expired, and a retry can no longer fail to read the checkpoint it
was entitled to. In relay mode the code is reachable only when the controller
itself is unreachable.

### The pod determines the class, not the controller

The rule from which the rest follows: **a failure is classified by whoever has
the cause, not the effect.** The controller sees "exit 20". The pod sees "the
forge answered 403 to the clone".

The entrypoint must therefore distinguish, inside the clone phases (R11):

- network, 5xx, an exhausted rate limit → **20**, a retry makes sense;
- 401, 403, 404 → **30**, a retry would reproduce the same answer three times
  and spend three pod runs.

What the agent does with git after the clone is the agent's: a push it makes
that fails is an exit code of the agent CLI, or nothing at all.

The controller may reclassify only what it observes itself: OOM, eviction,
cancellation. Everything else it takes as given — and that is precisely why
`reason` and `message` in the report (section 13) are not decorative: they are
the only instance of the evidence, and it exists once, in the pod, at the moment
of failure.

---

## 5. The prompt

The prompt arrives as `HALIPHRON_PROMPT`, sourced from the `prompt` key of the
per-run Secret through `valueFrom.secretKeyRef`. It used to be an object in
storage, fetched with a presigned GET, and moving it is one of the two changes
that made an object store optional: an object there put the store on the path to
*starting* a run rather than to finishing one.

Section 2.3 is the argument for it being allowed in the environment at all. What
matters here is the ceiling and the check.

**The ceiling is 512 KiB and is enforced at admission**, with a 413 naming the
limit. It is not arbitrary: the value has to fit in a Secret that also carries
the git token, the model key and `mcp.json`, and a Secret is hard-capped at
1 MiB across all of its keys. A workflow step whose accumulated context outgrows
it is a real case; the answer is to summarise upstream output into the step's
input rather than to grow the envelope. The pod never sees an over-large prompt,
because it was refused before the run existed.

**The `fetch` phase checks sha256 against `HALIPHRON_PROMPT_SHA256`.** A
mismatch means exit 30, class `config`, `reason: PromptDigestMismatch` (R12). A
retry does not help and is not requested: a run executing something other than
what passed admission is worse than a run that never started. This is the one
property the presigned GET bought that was worth keeping, and it costs a hash of
a value already in memory.

The prompt is passed to the CLI **over stdin or via a file, never as a
command-line argument**: arguments are visible in `ps` to any process in the pod,
they land in dumps and in error messages, and they hit `ARG_MAX` on a long
workflow context. The file is written under `/haliphron/run/`, outside the work
tree and outside anything the agent is pointed at, so that a prompt injection
which talks the agent into rewriting "its instructions" rewrites nothing that is
read again.

The role's system prompt is a separate entity; it arrives as the reserved file
`/haliphron/role/system-prompt.md` (section 7b) and is supplied through the
runtime's own mechanism (section 8). Once a node declares an output schema, the
"return JSON of this shape" requirement is appended there automatically, from
the schema.

---

## 6. The checkpoint and idempotent retries

The checkpoint is no longer an object. The pod reports each phase to the
controller as it completes it, and receives what earlier attempts got through in
`HALIPHRON_COMPLETED_PHASES`.

`runs/{runID}/state.json` used to be the only object the pod both wrote and
read. The difference is not only where the fact lives. The object was written
when the pod chose to save it — at the end of `persist` and again at `finalize`
— so a pod killed anywhere between those two points recorded nothing about the
phases in between. A report at the moment a phase completes is held by something
that outlives the pod, so an OOM between two phases still leaves the one that
finished on the record. And the record is visible: "how far did this get before
it died" is a `SELECT` on the control plane rather than an object fetched out of
a bucket.

**Only an `ok` outcome is reported.** A failed or skipped phase is not something
a later attempt may assume was done, and the one phase whose replay costs money
is exactly where getting that wrong would skip a model call that never happened.

**A failure to report a phase is logged and swallowed.** The cost of losing one
is that a later attempt redoes a phase it need not have — for `run`, one extra
model bill — and the cost of failing the run over it is the whole run. The two
are not close.

### Resuming

**Exactly one phase is resumed — `run`.** It is the only one whose repetition
costs money, and the only one whose result is already durable by the time the
checkpoint is read (section 3). No other phase is taken as done on the word of a
record: the previous attempt's clone vanished with its pod.

**A resumed attempt prepares nothing for the agent.** Everything between `auth`
and `run` — `clone`, `clone-extra`, `inputs`, `role`, `plugins`, `mcp-prepare`,
`mcp-verify` — exists for an agent that will not start, and each can fail for a
reason that has nothing to do with a result already in storage. They are
`skipped`, and so are `parse`, `output` and `persist`. `init`, `validate`,
`fetch`, `checkpoint` and `auth` run as always, then `finalize` and `notify`.

**Resume conditions, all mandatory:**

- `HALIPHRON_COMPLETED_PHASES` is present and non-empty;
- `HALIPHRON_ATTEMPT` is greater than 1;
- the list contains `run`;
- the list contains `persist`.

The last condition replaced "`artifacts.result` and `artifacts.output` are
present and readable", and it is stricter in the way that matters. The old check
could only verify readability in object-store mode, and only when the bundle
happened to grant a read of those keys — so in practice it took the claim on
trust and said so in the log. Requiring `persist` asks the same question a
different way: `persist` is the phase that made the model's product durable, so
an attempt that completed it has a result in the store under a key this
attempt's report will name, whether or not this pod could read it back.

The contract major is not among the conditions any more, and it does not need to
be: the entrypoint drops a phase name it does not recognise when it parses the
variable, so an image a version behind cannot be talked into believing it has
already run the model.

Any doubt is resolved in favor of a full run. An extra bill for the model is
money; a wrongly resumed attempt is an incorrect result reported as correct, and
it will not be noticed straight away.

**Log chunk numbering** is not restarted between attempts (R9). Each attempt
numbers within a block of a thousand — `(attempt - 1) * 1000` — which is cruder
than the carried-over counter that lived in `state.json` and strictly more
robust: the counter lived in the object this contract no longer has, and asking
the controller for it would put a round trip in front of the first line of log.
A run producing a thousand chunks in one attempt has bigger problems than an
overlap, and the ordering within an attempt — which is what a reader follows —
is exact.

---

## 7. Role resolution and the policy ceiling

The chain from section 10 of the architecture, executed in the `role` phase,
after the clone — because the first two steps do not exist before it:

1. `$REPO/.claude/settings.<role>.json`
2. `/haliphron/role/settings.<role>.json` — from the ConfigMap
3. `$REPO/.claude/settings.json`
4. built-in defaults

Then the intersection:

```
effective = resolved ∩ HALIPHRON_ALLOWED_TOOLS \ HALIPHRON_DENIED_TOOLS
```

A repository cannot widen its own permissions, only narrow them. The
intersection is computed by the entrypoint, and until there is egress filtering
by domain **this ceiling remains the only barrier, and it is a software one**.
An accepted risk, not an unclosed hole.

`/haliphron/role/output.schema.json` is a **reserved key** (R8): the structured
output schema declared by the workflow node. It is not a property of the role,
but it travels in the same ConfigMap because the same backend renders it, it is
mounted read-only the same way, and it is consumed once. A role that puts a file
under that name will lose it — that is the price of the reservation and the
reason it is named here rather than agreed verbally. A separate lease field is
introduced in phase 3, once nodes begin declaring schemas in earnest.

---

## 7a. Plugins

`/haliphron/role/plugins.json` is the **second reserved key**, on the same terms
as the first: rendered by the backend from the role, mounted read-only, consumed
once, and lost to a role that ships a file under that name. It is a
haliphron-owned document rather than a rendered `settings.<role>.json` because
every runtime reads it and no one runtime's configuration format would survive
the others.

```json
{
  "marketplaces": [{"name": "acme", "url": "acme/claude-plugin", "ref": "main"}],
  "enabled": ["acme-infra-coder@acme"],
  "opencode": ["opencode-wakatime@1.2.0"],
  "trustRepositorySources": true
}
```

`opencode` is opencode's own package list — see [opencode](#opencode-no-marketplaces)
below. It is read by opencode runs only; a run of any other agent logs that it
ignored it. Each entry is an npm package (`name`, `@scope/name`, either with
`@version`) or a git package (`github:owner/repo#ref`, `git+https://host/path#ref`),
at most `MaxOpenCodePlugins` (32), checked by `OpenCodePlugin` in
[api/run/v1/plugins.go](../../api/run/v1/plugins.go) on both sides. Not a local
path and not a tarball URL.

`url` is `owner/repo` or an `https://` git URL; nothing else is admitted, because
the pod holds an https token and no key. `enabled` is always
`plugin@marketplace` — a bare name resolves against every catalogue the CLI
knows, which is an ambiguity a role must not be able to express — and the
marketplace half must be one the **same document** declares, since the chain
picks a single source and nothing else will register it.
`trustRepositorySources` defaults to **false** when absent, and so does a missing
document. The backend nevertheless writes the document, with the value stated, into
every lease, for a run without a role too: an image from before the default
changed reads silence as trust.

`ref` is a branch, a tag, or a full commit SHA (40 or 64 hex digits,
`IsCommitSHA` in [api/run/v1/plugins.go](../../api/run/v1/plugins.go)); absent,
the catalogue's default branch. A commit is a **pin**: `git clone --branch`
takes no commit, so the entrypoint fetches exactly that commit into an empty
repository at depth 1, checks it out detached and reads `HEAD` back — a
checkout that is not at the pin is refused rather than used, and a catalogue
left from an earlier attempt is reused only if it is at the pin. A short SHA is
not a pin: it is read as a branch or tag name.

**A role's own `settings.json` is an accepted way to declare its plugins.** A
role whose `plugins` is unset may carry `settings.<role>.json` or
`settings.json` among its `configFiles`, in claude-code's own format. The backend
reads its `enabledPlugins` and `extraKnownMarketplaces` — `github` and `git`
sources only — **strictly** when the role is saved, refusing a `directory` or
`url` marketplace and anything that does not validate, and renders them into
`plugins.json` at lease time. Nothing else in that file is applied: its
`permissions` would widen the tool ceiling the backend already computed. The
pod is unaffected — it still receives only `plugins.json`, and reads it exactly
as above. The parser is one, `PluginSpecFromSettings` in
[api/run/v1/settings.go](../../api/run/v1/settings.go), used strictly by the
backend for a role and leniently by the pod for a repository's settings files
in steps 1 and 3 below: a marketplace the backend accepted at save and the pod
dropped at lease would be a plugin the operator believes is installed and the
agent never had.

### The chain

Executed in the `plugins` phase, after `role`, most specific first. The first
source that declares anything wins **outright**; sources are not merged, because
a repository that could add to the role's list is a repository choosing code the
operator did not.

1. `$REPO/.claude/settings.<role>.json` — its `extraKnownMarketplaces` and
   `enabledPlugins`, read only when `trustRepositorySources` is true
2. `/haliphron/role/plugins.json` — the role's own list
3. `$REPO/.claude/settings.json` — the same two keys, same condition
4. nothing: the agent starts with whatever the image already has

Steps 1 and 3 are **claude-code only**. Those files are that CLI's own format
and say nothing about what another CLI should load; a codex, opencode or
antigravity run takes its plugins from the role and nowhere else, rather than
issuing commands for a list written for another runtime. (An opencode run that
trusts the repository still loads the repository's own `opencode.json` and
`.opencode/`, and an antigravity run its `.agents/` — the CLI does that itself;
see below.)

A settings file that enables plugins without declaring the marketplaces they
come from — an ordinary thing to find, since the catalogues were added once by
hand on a developer's machine — declares nothing this pod can act on. It is
skipped, and the chain carries on to the role, rather than winning and then
failing the run at an install nothing could have registered.

A run with no repository has neither 1 nor 3, so it falls through to the role's
list and then to nothing.

Reading those keys and issuing the commands is not optional politeness: a
settings file **does not install anything by itself** in a pod. Both CLIs apply
`extraKnownMarketplaces` only after the workspace is trusted, and a plugin from
an external source that is merely listed in `enabledPlugins` waits for an
explicit install. Headless, neither ever happens.

### Why the entrypoint clones the marketplace itself

Each CLI will fetch a marketplace named to it, and neither will do so with the
run's credential: the token lives in a file that only the helper from the `auth`
phase knows how to read, and it is never put in an environment variable. So the entrypoint clones each catalogue with its own git — credential
helper attached — into `/haliphron/run/marketplaces/<name>`, and registers that
**local directory** with the CLI.

Two consequences are contract. A private marketplace works, which is the case
the feature exists for. And the checkout is under `DirRunPrivate`, never in the
workspace: a marketplace in the work tree is a marketplace in the diff and in
whatever the agent commits.

**The credential helper is bound to the run's own hosts** — the run repository's,
and those of its extra repositories (section 2.2) — and this
is what makes the above safe rather than dangerous. Every clone the pod makes
goes through that one helper, and with `trustRepositorySources` on, a
marketplace URL may have come out of the cloned repository. A helper that
answered whichever host git happened to be talking to would hand the run's git
token to any server a repository cared to name: point the clone at it, answer
`401` with a Basic challenge, read the token out of the header. git states the
host on the helper's stdin; the helper answers the run's hosts and stays silent
for every other. A marketplace on a different forge is therefore cloned
unauthenticated — public catalogues work, private ones elsewhere do not, and
that is the correct trade.

A run with **no repository** has no repository host to bind to. When its role
names a marketplace, the backend mints the git token for the **first**
marketplace's URL instead (an `owner/repo` shorthand read as GitHub's), and the
`auth` phase binds the helper to that marketplace's host on the same terms.
Without it, a role that keeps its plugins in a private catalogue — the chat
router is the case — could never run without a repository to clone. A run with
neither a repository nor a marketplace gets no git token, and a token that
arrives anyway is not used.

| haliphron concept | claude-code | codex | opencode | antigravity |
|---|---|---|---|---|
| register a catalogue | `claude plugin marketplace add <dir> --scope user` | `codex plugin marketplace add <dir> --json` | the entrypoint reads its manifest | the entrypoint reads its manifest |
| install a plugin | `claude plugin install <p>@<m> --scope user --json` | `codex plugin add <p>@<m> --json` | the entrypoint copies it — see below | `agy plugin install <dir>`, given a rewritten copy — see below |
| install a package of its own | — | — | `opencode plugin add <spec>`, run in `$HOME` | — |
| where the state lands | `$CLAUDE_CONFIG_DIR/settings.json` | `$CODEX_HOME/config.toml` | `$OPENCODE_CONFIG_DIR/opencode.json` | `$HOME/.gemini/config/` |

`--scope user` rather than `project`: project scope writes into the cloned
repository, which would put the marketplace in whatever the agent commits.

One exception to the local-directory rule. claude-code reserves the names of
Anthropic's own marketplaces and refuses to let a local directory claim one, so
a role naming `anthropics/claude-code` fails for a reason that has nothing to do
with credentials. On that refusal — and only that one — the registration is
retried with the original source. Those catalogues are public and need no token.
A reserved-name catalogue pinned to a commit is not retried: by source the CLI
clones the default branch itself, and the pin would be silently dropped. Any
other refusal is not retried either, because retrying by source would ask the
CLI to fetch a private catalogue with a credential it does not have and report
that instead of the real problem; it costs the run that marketplace, as below.

Every runtime runs with its updater off (`DISABLE_AUTOUPDATER=1`,
`OPENCODE_DISABLE_AUTOUPDATE=1` with `update: "disable"` for opencode, and
`AGY_CLI_DISABLE_AUTO_UPDATE=1` for antigravity), so a run
keeps the plugin versions this phase resolved. Without it the CLIs refresh catalogues and upgrade
plugins in the background, and the same role could run different code on two
attempts of one run — reaching the network from inside the model's turn, which
is the one place this image cannot report a failure from.

**The phase is best effort.** A marketplace that cannot be cloned — unreachable,
404, 403, a bad credential — or registered costs the run that marketplace's
plugins; a plugin that will not install costs the run that plugin. Neither fails
the run. The cause goes to the run log and to stderr, the remaining marketplaces
and plugins are still installed, and the agent starts. Failing the run instead
would turn one unreachable catalogue into a request that gets no answer at all —
in chat, a bare "couldn't finish" — when the agent could have done most of the
work, or said which tool it lacked.

The agent cannot see that a tool it was meant to have is absent, so it is told:
the entrypoint's instruction (step 2 of [7b](#7b-the-roles-system-prompt)) lists
each marketplace and plugin that could not be set up, with a short cause, and
asks the agent to say so when its answer is incomplete because of one. The CLI's
and git's output is not included — it stays in the log, out of the model's
context. A run with every plugin installed gets no such text.

### opencode: no marketplaces

opencode 2.x has no catalogues, no `plugin marketplace add` and no reading of
`.claude-plugin/marketplace.json`; what it installs natively is npm and git
packages, and a skill, an agent or a command is a file it finds in a directory.
So the same `plugin@marketplace` reaches it by **import**: the entrypoint
clones the catalogue exactly as above — same credential helper, same
`/haliphron/run/marketplaces` — reads its manifest itself
(`.claude-plugin/marketplace.json`, then codex's `.agents/plugins/marketplace.json`),
and copies each enabled plugin to
`$HOME/.local/share/haliphron/plugins/<marketplace>/<plugin>`:

| a plugin's | becomes, for opencode |
|---|---|
| `skills/` (and the manifest's `skills` paths) | an entry of `skills` in `opencode.json`, pointing at the copy |
| `agents/*.md` | `$OPENCODE_CONFIG_DIR/agents/<plugin>/<name>.md`, `mode: subagent`, description and body kept; claude-code's `tools` and `model` dropped |
| `commands/*.md` | `$OPENCODE_CONFIG_DIR/commands/<plugin>/<name>.md`, description and body kept |
| `.mcp.json` (and the manifest's `mcpServers`) | `mcp.servers.plugin_<plugin>_<server>` — claude-code's own name for a plugin's server, so `mcp__plugin_<p>_<s>__<tool>` in a tool policy means the same tool on both |
| `${CLAUDE_PLUGIN_ROOT}` | the copy's path, in markdown and MCP configuration |
| `${VAR}`, `${VAR:-default}` | `{env:VAR}`; the default is dropped |
| hooks | **not carried over**: opencode does not run claude-code hooks. Logged |

A plugin's source is a path inside the catalogue's checkout, or a `github` or
`url` repository cloned the same way as a catalogue; every source came out of a
repository and is held to the role's own allow-lists — a path that leaves the
checkout, before or after symbolic links, is refused, and so is a URL a role
could not name. The copy follows no links and carries at most 4000 files and
64 MiB. Whatever cannot be imported costs that plugin, and the agent is told,
exactly as above.

The role's `opencode` packages are installed first, each with
`opencode plugin add <spec>` in `$HOME` — not the work tree, whose `.npmrc`
would choose the registry.

**The repository's own opencode configuration** — `opencode.json`,
`.opencode/` with its plugins (JavaScript run inside the CLI), agents and MCP
servers — is loaded by opencode itself, not by this phase. `trustRepositorySources:
false` therefore also sets `OPENCODE_DISABLE_PROJECT_CONFIG=1`, which drops all
of it, and the repository's `AGENTS.md` with it.

### antigravity: a rewritten copy

`agy plugin install <dir>` accepts a claude-code plugin, and gets parts of it
wrong: an agent whose `tools` carry claude-code's names can hang the turn, a
hook gets another payload and its refusal (exit 2) is ignored, and `${VAR}` in a
server's headers is sent as written. Google's own marketplace asks for a Google
account, which a run does not have. So the entrypoint reads the catalogue and
the plugin itself, as for opencode, under the same limits, and installs a copy:

| a plugin's | becomes, for antigravity |
|---|---|
| `skills/` (and the manifest's `skills` paths) | the copy's `skills/` |
| `agents/*.md` | an agent of the same name, description and body kept; claude-code's `tools` and `model` dropped |
| `commands/*.md` | description and body kept; agy turns a command into a skill |
| `.mcp.json` (and the manifest's `mcpServers`) | `plugin_<plugin>_<server>` in `mcp_config.json`, through the proxy of section 8 |
| `${CLAUDE_PLUGIN_ROOT}` | the path the plugin is installed under |
| `${VAR}`, `${VAR:-default}` in MCP configuration | expanded as claude-code does, by the proxy or by `mcp-exec` |
| hooks | **not carried over**. Logged |

agy keeps plugins by name alone, so the second of two plugins with one name is
refused and the agent told. A failed install costs that plugin, as above.

**The repository's own antigravity configuration** — `.agents/` with its hooks,
MCP servers, plugins, agents and skills — is loaded by agy from the directory it
starts in, and no option turns that off. With `trustRepositorySources: false`
the directory it starts in is therefore not the work tree; see
[antigravity's launch directory](#antigravitys-launch-directory).

### What a plugin can do

A plugin is arbitrary code: hooks that run shell commands, MCP servers, and
executables placed on the agent's `PATH`. The tool ceiling constrains **tool
names**; it does not constrain a plugin's hooks, and a plugin's own MCP servers
do not pass through the role's `mcpServers`.

Marketplaces named by the role are an operator's decision — `PUT /roles` is
admin-scoped and a run request cannot name one. Step 1 of the chain is not: it
comes from the cloned repository, which this system treats as untrusted and
possibly prompt-injected, and which whoever starts the run names. So it is off
unless the role sets `trustRepositorySources: true`: otherwise any holder of
`runs:write` could choose the code that runs beside the agent, with the role's
secrets, without being able to change the role.

What a repository declares is validated exactly as a role's own list is,
including `MaxPluginMarketplaces` and `MaxPluginsEnabled` — a repository that
could name a few thousand catalogues could spend the whole lease fetching them.
A settings file that fails that validation is ignored with a line in the log
rather than failing the run: it is written for a developer's machine, and may
name a marketplace kind this pod has no credential for or a shape a newer CLI
understands.


## 7b. The role's system prompt

`/haliphron/role/system-prompt.md` is the **third reserved key**, on the same
terms as the other two: rendered by the backend from the role's `systemPrompt`,
mounted read-only, consumed once, and lost to a role that ships a file under
that name. It is absent when the role has no prompt or only whitespace. For a
role with `delegation` on, the backend puts its text about starting other agents
in front of the role's own, in the same file; the pod does not tell them apart.
It does so only when the run gets the haliphron MCP server.

The `role` phase reads it and trims it. It is **appended, never substituted**,
and the order is fixed:

1. the CLI's own system prompt
2. the entrypoint's instruction — the output file, the artifacts directory, the
   working directory and the extra repositories, the node's output schema, and
   the plugins that could not be set up ([7a](#7a-plugins)), when there are any.
   Nothing about branches, commits, pushes or pull requests: what the agent does
   with git is its own decision and the task's
3. the role's prompt

claude-code receives 2 and 3 as one `--append-system-prompt` argument, and is
never launched with `--system-prompt`, which would discard 1 and the tool
instructions in it. codex receives 2 and 3 as a prefix of the prompt, in the
same order, followed by the task. opencode receives them as a file,
`/haliphron/run/opencode-instructions.md`, named in `instructions` — never as an
agent's `system`, which replaces opencode's own prompt; if the file cannot be
written, as a prefix of the prompt instead. antigravity receives them as codex
does, in front of the first prompt; its global `AGENTS.md` is not used, because
agy replaces a long one with a link and says nothing.

A role that could replace 2 could turn off the rules the rest of the pipeline
relies on — where the output goes — and the run would still exit 0. That is why the role gets the last word in the
text and no say over what comes before it.

The backend refuses a prompt over 32 KiB (`MaxRoleSystemPromptBytes`) when the
role is saved. It shares one command-line argument with step 2, and Linux caps
a single argument at 128 KiB.

---

## 8. Four runtimes, one entrypoint, an image for each

The clone, the git credential, uploads, notification, the checkpoint, log
redaction — all shared, in one binary. Four things differ: authentication,
preparing the MCP configuration, the launch command and the output parser.

**Each agent has an image of its own**, a target of one Dockerfile: the common
base and one CLI. A run starts one CLI, and an image with all four would have
every node pull the other three. The image says which agent it carries in
`HALIPHRON_IMAGE_AGENT`, and a run of another is refused with `WrongAgentImage`
before the clone. The control plane knows the image of each agent
(`agent.images`) and refuses, at admission, a run of an agent it has none for; a
role's `image` replaces that choice, and has to carry the role's agent.

| haliphron concept | claude-code | codex | opencode (2.x) | antigravity (`agy` 1.6) |
|---|---|---|---|---|
| model key | `ANTHROPIC_API_KEY` / `ANTHROPIC_AUTH_TOKEN`; a Claude subscription token (`sk-ant-oat…`) as `CLAUDE_CODE_OAUTH_TOKEN` alone | `OPENAI_API_KEY`, and `CODEX_API_KEY`, which is what `codex exec` signs in with, unless there is a gateway; a Codex access token (`at-…`, or a JWT with the issuer `https://chatgpt.com/codex-backend/agent-identity`) as `CODEX_ACCESS_TOKEN` alone — see below; a Claude token is refused with `CredentialMismatch` | `HALIPHRON_LLM_API_KEY`, named in the provider's `env`; a subscription token is refused with `CredentialMismatch` | `GEMINI_API_KEY`, with `modelProvider: "gemini"` in `settings.json`, without which the key is not used; a subscription token is refused with `CredentialMismatch` |
| model | `ANTHROPIC_MODEL` and `--model` | `OPENAI_MODEL` and `-m` | `--model <provider>/<model>` | `--model` |
| model gateway (`llm-base-url`) | `ANTHROPIC_BASE_URL` = the root, the key as `ANTHROPIC_AUTH_TOKEN` only, `ANTHROPIC_API_KEY` set empty, every `ANTHROPIC_DEFAULT_*_MODEL` and `ANTHROPIC_SMALL_FAST_MODEL` pinned to the run's model; a subscription token is refused with `CredentialMismatch` | `-c model_provider=…` declaring a provider at the root + `/v1`, `wire_api = "responses"`, `env_key = "OPENAI_API_KEY"`; a Codex access token is refused with `CredentialMismatch` | a provider `haliphron-gateway`, package `@opencode/ai/providers/openai-compatible`, `baseURL` = the root + `/v1`, the run's model declared on it | `GOOGLE_GEMINI_BASE_URL` = the root, which has to serve the Gemini API (`/v1beta/models/…`); the run's model declared in `customModels`, and subagents kept on it |
| model name | `provider/` stripped; passed as written when there is a gateway, which routes by it | the same | passed as written — the qualifier is how opencode picks the provider; a bare `claude-*`, `gpt-*`/`o*`, `gemini-*` is qualified for it; behind a gateway, `haliphron-gateway/<as written>` | `provider/` stripped; passed as written when there is a gateway |
| `toolPolicy.allow` | `--allowedTools` | `enabled_tools` on the MCP server + the sandbox mode | `allow` rules — see below | the hook's rules — see below |
| `toolPolicy.deny` | `--disallowedTools` | `disabled_tools` on the server | `deny` rules, last | the same |
| `permissionMode: plan` | `--permission-mode plan` | `-s read-only` | edits and the shell denied, and the allow list cannot lift either | the same |
| `permissionMode: acceptEdits` | `--permission-mode acceptEdits` | `-s workspace-write` | edits allowed, the shell denied | the same |
| `permissionMode: bypassPermissions` | `--permission-mode bypassPermissions` | `--dangerously-bypass-approvals-and-sandbox` | `{"action":"*","resource":"*","effect":"allow"}` | the same, and never `--dangerously-skip-permissions` |
| `maxTurns` | `--max-turns` | — | `steps` on the run's agent | counted by the hook |
| `mcpServers` | `--mcp-config` (JSON) | `[mcp_servers.*]` in `config.toml` | `mcp.servers` in `opencode.json`, `codemode: false`, `oauth: false` | `mcp_config.json`, through the entrypoint's proxy — see below |
| system prompt | `--append-system-prompt` | a prompt prefix | an `instructions` file | a prompt prefix |
| a run without a repository | — | `--skip-git-repo-check`, always | — | — |
| answer in the output | `result` | the `text` of the last `item.completed` of type `agent_message` | the text of the last message | the agent's messages no tool call followed |
| conversation id | `session_id`; the first launch names it with `--session-id` | `thread_id` of `thread.started` | `sessionID` | `conversation_id` |
| cost in the output | `total_cost_usd` | `input_tokens` / `output_tokens` | `cost` and `tokens` of each `step_finish`, summed | no cost; the tokens of each step, summed. What subagents spent is not reported |
| cost when the CLI is stopped before it finishes | from its transcript — see section 14 | none: tokens come only with `turn.completed` | that of the steps finished | the tokens of the steps finished |

**The main trap is the asymmetry.** codex has no analogue of `--allowedTools`
for built-in tools: file and shell access is set wholesale by the sandbox mode.
A "read-only" role is expressed on claude-code as `plan` mode plus a deny list,
and on codex as `-s read-only`. This means the same role on the two runtimes can
grant **different powers**, and that is a security hole, not a cosmetic
discrepancy. The table above is normative, and an equivalence test against it is
mandatory: for every role in the fixture, compare the effective set of permitted
operations on every runtime.

### codex signed in to a ChatGPT workspace

A Codex access token signs codex in as the workspace member who created it, and
the CLI then brings that member's account into the run: their connectors as one
more MCP server, and the plugins installed in their account. The role allowed
neither. So with such a token, and only then, `codex exec` is started with
`--disable apps --disable remote_plugin`, and with `--disable plugins` unless
the `plugins` phase installed something.

`--disable remote_plugin` alone does not keep the account's plugins out, and
`--disable plugins` also turns off the role's own. **A run whose role installs
plugins therefore still loads the account's.**

The workspace's managed Codex policies apply to the run as well. When they
cannot be fetched, the CLI does not start.

A token OpenAI refuses leaves `codex exec` without a login: it exits 1 with
`Not logged in` on stderr and advice to set `CODEX_API_KEY`. The failure message
says that the token was refused.

### opencode's rules

opencode has no permission flags. What a run may do is an ordered list of
`{action, resource, effect}` rules in its configuration; the last match wins,
and no match means *ask*, which `opencode run` refuses. Every configuration
layer adds to the list — the repository's `opencode.json` included — so the
entrypoint's rules travel in `OPENCODE_CONFIG_CONTENT`, the one layer that loads
after every project file, and are attached by name to the agents a run can use,
because an agent's own rules are applied after the global list. The run starts
`build` with `--agent build` and `default_agent: build`, so a repository cannot
substitute an agent of its own.

The model is claude-code under `-p`, where whatever would need approval is
refused. Outside `bypassPermissions`, the rules for `build` and `general` are,
in order:

1. deny `shell`, `webfetch`, `websearch`, `execute` (Code Mode) and
   `external_directory`, then allow `external_directory` under the imported
   plugins' directory, where a skill reads its own files;
2. deny `<server>_*` for every MCP server of the role and of the imported
   plugins — claude-code refuses an MCP tool the allow list does not name;
3. deny `subagent`, then allow `general`, `explore` and each imported plugin
   agent — an agent nobody attached these rules to is not an agent the run may
   hand work to;
4. deny `edit`, or allow it under `acceptEdits`;
5. the role's allow list, translated (in `plan`, without edits or the shell);
6. allow `haliphron_*` when the platform's server is present;
7. the role's deny list, translated — last, so it wins.

`explore`, opencode's read-only subagent, gets 1–4 with edits denied and 7, and
none of the grants: its own rules include the shell and the web, and a role that
denies either must not have it through `explore`. Under `bypassPermissions`,
`build` and `general` get allow-all, then 6 and 7; `explore` gets 7.

A tool policy is written in claude-code's names. The translation:

| claude-code | opencode action, resource |
|---|---|
| `Bash`, `Bash(git push:*)`, `Bash(make test)` | `shell` `*`, `git push *`, `make test` |
| `Edit`, `Write`, `MultiEdit`, `NotebookEdit` (with a path) | `edit`, the path made absolute against the work tree |
| `Read`, `LS`, `NotebookRead` (with a path) | `read`, likewise |
| `Glob`, `Grep`, `WebSearch` | `glob`, `grep`, `websearch` |
| `WebFetch`, `WebFetch(domain:d)` | `webfetch` `*`; for an allow `*://d` and `*://d/*`, for a deny `*d*` |
| `Task(name)`, `Agent(name)` | `subagent` `name` |
| `Skill(name)` | `skill` `name` |
| `mcp__s`, `mcp__s__*`, `mcp__s__t` | `s_*`, `s_t` (characters outside `[A-Za-z0-9_-]` as `_`) |
| `*` | `*` |

An allowed tool with no equivalent grants nothing and is logged; a denied tool
with no equivalent is logged to stderr as unenforceable.

### antigravity's hook

agy has permission rules, and they cannot carry a role: deny beats ask beats
allow whatever the order, so "nothing but X" cannot be written, and a call that
needs approval ends a headless turn at once, with an empty answer and exit 0.
claude-code under `-p` refuses the call and lets the model carry on.

A `PreToolUse` hook does the latter. The entrypoint writes one hook into
`$HOME/.gemini/config/hooks.json`, for every tool: `haliphron-entrypoint
agy-hook`. agy asks it about each call, a subagent's included, and it answers
`deny`, which the model gets as the tool's error, or `auto_approve`. It never
answers `ask`.

- **The rules are opencode's**, from the same translation, in the same order of
  precedence, last match wins. MCP tools keep claude-code's spelling,
  `mcp__server__tool`. They travel in `HALIPHRON_AGY_POLICY`, a variable of the
  agy process, which no command the agent runs can change.
- **A command line is taken apart before it is matched.** Each command of a
  pipeline, a list, a substitution or a compound statement must be allowed on
  its own, a denied one is found behind `sudo`, `env`, `xargs` or `sh -c` too,
  and a file a command is redirected to is checked as the file tools' paths are.
  A line that cannot be parsed is refused, unless the role allows every command
  and denies none.
- **A path is checked twice**, as written and with its symbolic links followed.
  A link in the work tree is the repository's and can point anywhere.
- **agy's own configuration is never edited through a tool**, under any mode.
- **A tool this image does not know is refused** outside `bypassPermissions`,
  and inside it when the role denies anything: it could be a way round the deny.
  `ask_question` is always refused, as there is nobody to answer.
- **A failure in the hook is a refusal.** agy ignores a hook that crashed or ran
  out of time, so the hook always exits 0 with an answer, within 20 s of its
  60. As a second barrier the run is never started with
  `--dangerously-skip-permissions`, not even under `bypassPermissions`: with no
  verdict from the hook agy falls back to asking, and the turn ends.
- **The files are written again before every turn.** An agent with a shell can
  change them, as it can any runtime's; a run whose files cannot be written does
  not start.

agy has no turn limit. A `PreInvocation` hook counts the model calls of the
run's own agent and ends the turn at `maxTurns`, which is exit 10 with
`reached the maximum number of turns`. The count starts over with each turn of a
session, as it does for the other runtimes.

**Exit 0 is not enough.** A `result` event whose `status` is not `SUCCESS`, or
whose answer is empty while `denied_actions` is not, is exit 10, `AgentFailed`.

### antigravity's launch directory

agy runs hooks and starts MCP servers and plugins it finds in the directory it
is started in, or in one named with `--add-dir`, without asking. So:

- with `trustRepositorySources: true` it starts in `/workspace`, with
  `--add-dir` for each extra repository;
- otherwise, and in a run without a repository, it starts in an empty directory
  under `/haliphron/run` and is given no `--add-dir`. The prompt names
  `/workspace`, file tools take absolute paths, and shell commands start in
  `/workspace` through `BASH_ENV`. The repository's `AGENTS.md` and `GEMINI.md`
  are then not loaded as instructions; the prompt says where they are.

`CLAUDE.md` is not read by agy in either case.

### antigravity's MCP servers

agy expands no variable in `mcp_config.json`, so a header value would have to be
written to the file. It is not: the file names
`http://127.0.0.1:<port>/mcp/<server>`, and the entrypoint forwards the call to
the server with the headers added. The proxy answers only for the run's servers
and ends with the run. A stdio server is started through `haliphron-entrypoint
mcp-exec`, which expands `${NAME}` and `${NAME:-default}` from the agent's
environment and becomes the server.

`agy mcp list` prints the configuration and connects to nothing, and a run whose
server is down succeeds. So `mcp-verify` asks each server itself, `initialize`
and `tools/list` over the same proxy or the same command, within 90 s. The
legacy `sse` transport, which agy does not speak, is exit 30,
`MCPTransportUnsupported`.

### Every runtime

**The platform's own MCP server is always allowed.** When `mcp.json` carries
the server named `haliphron` (`runv1.PlatformMCPServer`), claude-code is launched
with `mcp__haliphron__*` appended to `--allowedTools`, whatever
`HALIPHRON_ALLOWED_TOOLS` says. `--allowedTools` grants approval, it does not
narrow what the agent sees, and under `-p` a call that needs approval is
refused: without the rule a role whose allow list forgot the server — or that
has none, in the default permission mode — gets an agent that sees `run_agent`
and is refused every call. Nothing is widened: the token is the run's own and
depth and children are enforced behind the server. The budget is meant to be
too, and is not yet: `maxCostUSD` is carried and enforced nowhere.
`HALIPHRON_DENIED_TOOLS` still wins.

**Secrets in the MCP configuration.** Header values do not land in the file in
plaintext: they are exported into the child process's environment variables and
substituted by reference (`env_http_headers` in codex, `${VAR}` substitution in
claude-code, `{env:VAR}` in opencode); for antigravity they never leave the
entrypoint. The configuration file outlives the pod in log chunks and in
dumps; the child process's env does not.

**One token under several names.** The credential arrives as a single `git-token`
file; `gh` expects `GH_TOKEN`, `glab` expects `GL_TOKEN`, and MCP configs
substitute `${GITHUB_TOKEN}`. The entrypoint exports every name from the one
value. Careful: with `HALIPHRON_GIT_PROVIDER=gitlab` a GitHub MCP would receive
a gitlab token — an incompatible combination is rejected explicitly, with exit
30, rather than discovered through a baffled agent.

**The token does not go into `.git/config`.** Cloning through a URL with the
token in it means leaving it in the repository's configuration, which the agent
will read and send wherever it sees fit. Use a credential helper bound to the
host, and reset the remote to a clean URL after the clone.

---

## 9. The artifact path: two modes, one port

Everything the run produces leaves the pod the same way, under the same key
layout, whichever of the two paths is in force:

```
runs/{runID}/output.json          the structured output (section 10)
runs/{runID}/result.md            the human-readable summary
runs/{runID}/completion.json      the report, for the CompletedWithoutResult path
runs/{runID}/logs/agent.log       the final log
runs/{runID}/logs/chunks/{n}.log  incremental chunks
runs/{runID}/artifacts/**         what the agent chose to keep
```

`HALIPHRON_ARTIFACT_MODE` says which path. An absent value reads as `relay`: a
controller older than this image belongs to an installation that had no other
mode, and defaulting to the one that needs no configuration is the only safe
direction.

| Mode | Where the bytes go | What the pod holds |
|---|---|---|
| `relay` (default) | `POST` to the controller Service it already posts the completion to | nothing but the callback token |
| `object-store` | presigned `PUT` and `POST` straight to S3 or MinIO | the bundle from `presigned.json` |

**The pod holds no storage credential in either.** In relay mode it addresses no
store at all and names keys relative to its own run — the controller stamps
`runs/{runID}/` from the CR, so the prefix is not the pod's to choose. In
object-store mode a presigned link bounds it to its own prefix.

### There are no reads any more

The bundle used to carry presigned GETs, and the two objects they were for —
`prompt.txt` and `state.json` — are both gone from this store. The prompt is an
environment variable and the checkpoint is a column in the control plane.

That removes exit 21's most common cause and one whole class of "the run failed
and the reason was a URL expiry": a signature that expired between the lease and
the pod starting would answer 403, 403 is indistinguishable from a forged link,
and the run died before it did anything. It also removes the one round trip that
stood between a scheduled pod and its task.

### The relay's acknowledgement is the contract

In relay mode the pod uploads an object and **waits**. The acknowledgement means
the bytes are on a disk that is not the pod's — the controller wrote them to its
own volume before answering — and from that moment the pod may exit: the
controller owns delivery onward, and it survives both the pod's deletion and a
backend outage.

That is principle P5 in full, without a bucket. What P5 forbids is a paid-for
result existing only in the filesystem of a pod about to be deleted; it never
required an object store to be one of the parties, and reading it as though it
did is what made one look mandatory.

The body is the object; everything else rides in the query: `runID`, `key`
(relative to the run's prefix) and `attempt`. `runID` is required — it is how
the controller finds the CR to check the bearer token against, and an upload
without it is refused with 400. It does not choose where the object lands: the
prefix is stamped from the CR the token was checked against.

The digest goes in `X-Haliphron-SHA256` and is verified on the far side before
anything is stored. A transfer that was cut is refused rather than kept: a
half-written `result.md` under the right key is worse than none, because the
`CompletedWithoutResult` recovery would read it and believe it.

### The per-run byte budget

A run may store a bounded number of bytes across every object it produces —
1 GiB by default, stated by the backend in the lease. It is enforced by the
controller rather than the backend, so an over-large upload is refused one hop
from the pod instead of after crossing whatever network separates the cluster
from the control plane.

The refusal is a **413, and it is the one the pod can act on**: it drops the
object, notes it in the log and carries on. Failing a run over an attachment
would throw away the result the run was for. The acknowledgement carries
`bytesRemaining` so that an entrypoint about to upload a two-gigabyte log can
decline before the transfer rather than after it.

---

## 10. Structured output

**The agent writes the payload. The entrypoint fills in the envelope** (R5).

```
/workspace/.haliphron/output.json   ← agent: a single JSON object
              ↓ output phase
runs/{runID}/output.json            ← the envelope plus that object in the data field
```

The architecture required the agent to write the whole file, service fields
included. That is a design error in the interface to the model: every formal
requirement placed on the model is another chance to burn a forty-minute paid
run on a forgotten `schemaVersion`. The machine does not forget; the model does.
Everything mechanical — identifiers, timestamps, status, artifact references —
is filled in by the entrypoint, and what is left for the model is exactly what it
was called for: a meaningful object.

**Whether it is mandatory depends on the node.** The node declared a schema
(section 7) → the file is mandatory and is validated, and a failure is exit 12.
No schema → a missing file is normal and `data` becomes `{}`. In v1 there are no
workflows, so there are no consumers of structured output either, and failing a
successfully completed run over a file nobody will read is pure loss. This is a
delta against section 8 of the architecture, where the requirement was
unconditional.

The envelope's `status` is derived from the exit code rather than declared by the
agent: `ok` (0), `partial` (11 — a timeout, but there is work), `failed`
(everything else). The agent's self-assessment in that field would be worth
exactly as much as its assessment of its own cost.

`result.md` is the human-readable summary, kept separately. The entrypoint
writes it **always**, even if the agent produced no text: on empty output, a
generated stub with the exit code and phase timings. A missing object under a
fixed key breaks the read path for the backend and the UI, and "the agent said
nothing" is information too.

The envelope schema is
[output.schema.json](../../api/runtime/v1/output.schema.json).

---

## 11. Logs and redaction

**There is no live `kubectl logs -f`** (the decision on question 5 of the
architecture). The entrypoint writes the agent's combined stream to a file and
uploads the increments in chunks.

- Key: `runs/{runID}/logs/chunks/{seq}.log`, where `seq` is six digits with
  leading zeros. The padding is not cosmetic: S3 listing is lexicographic, and
  without it the tenth chunk would sort between the first and the second.
- The interval is `HALIPHRON_LOG_CHUNK_SECONDS` or an accumulated size,
  whichever comes first.
- One chunk is uploaded at a time, and the next starts where the last one that
  was accepted ended. `persist` does not wait for a chunk already on its way.
- `seq` is not restarted between attempts: each attempt numbers from
  `(attempt - 1) * 1000` (section 6).
- `logs/agent.log` is the concatenation of the same bytes, uploaded during
  `finalize`. A UI that has read the chunks to the end and switched to the final
  log must see neither a gap nor a repetition.

**The container's stderr carries errors, and nothing else.** Every line in the
chunks reaches a reader only through storage. A run whose storage failed, or a
pod killed before its next chunk, leaves nothing there. stderr is collected by
the kubelet without the process's help, so the entrypoint writes its errors
there as well as to the log:

- a failed phase
- a grace period that expired before the pipeline finished
- a panic in a phase, with its stack
- an agent CLI that exited non-zero or did not start, with the error the CLI
  reported itself and the last 8 KiB of its stderr

A successful run writes nothing to stderr, and the agent's stream is never
copied there. Every line is redacted before it is written, because nothing
downstream of the kubelet redacts.

**Redaction is mandatory** (R14). The entrypoint builds a set from every secret
value at least eight characters long and passes **every byte it uploads**
through the filter: the chunks, `agent.log`, `result.md`, and `summary` in the
report. A match is replaced with `***`. The role's literal `env` is not in the
set (section 2.2).

**A decision is never taken on redacted MCP output.** `mcp-verify` looks for each
server by name in what the CLI printed, and a name that is also a redacted value
would read as a server that is down. It reads the original output, and the log
gets the redacted copy.

The reason is simple. A secret that lands in the log becomes durable and travels
to storage with a thirty-day retention policy, and it gets there through normal
operation: a model debugging a failed request prints the headers; `set -x` in a
repository script prints the arguments; an MCP server prints its configuration at
startup. The filter does not protect against an agent that wants to exfiltrate a
secret — it protects against all the other ways, and those are the majority.

---

## 12. Git

- **The entrypoint clones, and that is all it does with git.** It checks out the
  base branch (or the remote's default) and creates no branch of its own. After
  the agent there is no commit, no push and no pull request: a branch, its name,
  a commit, a push and a pull request or merge request are the agent's decision
  and the agent's work, made with the run's git credential (section 2.2). The
  orchestrator neither asks for them nor reports them.
- **A clone of a base other than the default branch also gets the default
  branch.** `git clone --branch <base>`, shallow, leaves no local default
  branch, no `origin/<default>` and no `origin/HEAD`, so anything the agent runs
  against `main` would fail on a ref that does not exist. The `clone` and
  `clone-extra` phases ask the remote for its default branch and create it
  locally with its remote-tracking ref. Best effort: a failure is logged and the
  run goes on.
- **What protects a protected branch is the forge, not the pipeline.** The agent
  holds a token that can push. Branch protection, required reviews and a token
  without the right to bypass them are what keep the agent's changes on the road
  of a pull request; a token that can write to the default branch is one the
  agent can write to it with.
- **A repository on a forge the backend does not recognise** has provider
  `none`. It is cloned with the token stored for its host like any other, and
  the `gh` and `glab` wrappers have nothing to say about it.

### Tokens that expire

A token whose `git-tokens.json` entry has `expiresAt` is replaced before then,
for as long as the pod lives: a session waits for the person between turns, and
the agent's push may come hours after the clone.

- **The helper does not change.** It reads the token from its file each time
  git asks. The entrypoint, which lives as long as the pod, watches every
  expiring token and, fifteen minutes before it expires
  (`runv1.GitCredentialRefreshMargin`), asks the controller with
  `GET /git-credential?runID=&scope=` and replaces the file in one rename, so a
  helper reading it sees the old token or the new one and never half of either.
- **Before a git command of its own** the entrypoint checks the token it is
  about to use and refreshes it first when it is due.
- **A refusal keeps the token in hand.** Any answer but 200 means the pod keeps
  the token it holds and asks again in thirty seconds; git commands after the
  expiry fail with git's own message. A controller older than this route
  answers 404, and the run has the one hour the lease's token gives it.
- **The agent gets it through the helper**, as it gets any git credential
  (section 2.2): the helper and the `gh`/`glab` wrappers read the token of the
  hour at every call, and no variable holding a token is in its environment to
  go stale.
- **What a token opens is the backend's decision.** For a run with a
  repository: `contents: write`, `pull_requests: write` and `metadata`, and
  `workflows` only when the App is configured to grant it — a push that changes
  `.github/workflows/` is refused without it. A catalogue's token, for a run
  with no repository, reads `contents` and `metadata` only.

### Several repositories

A run with `HALIPHRON_EXTRA_REPOS` has more than one work tree: the working
repository in `/workspace` and each extra one in `/repos/<path>`, each on its
base branch. The agent is told where they are in the system prompt, and each
runtime is told it may write there — `--add-dir` for claude-code and codex, an
`external_directory` allow rule for opencode, the hook's rules for antigravity. Plugins, settings and MCP
configuration come from the working repository only; an extra repository is
content, like the working one, and adds no plugin and no server.

The credential helper answers every repository's scope, so the agent can push
to any of them; what it does in each is, as for the working one, its own
decision. A retry clones them all afresh.

---

## 13. The completion report

The shape is [openapi.yaml](../../api/runtime/v1/openapi.yaml) and
[completion.go](../../api/run/v1/completion.go). It is **the same schema** as
`CompletionReport` in the Cluster API: the controller forwards the report to
`/ingest/completion` unchanged, merely wrapping it in an envelope carrying the
cluster identity and epoch. The match is held by a test, not by agreement.

The report leaves **in two copies**: as a webhook to the controller, and as the
`runs/{runID}/completion.json` object. Byte-for-byte identical — either may turn
out to be the one that survived. The copy in storage costs one PUT and closes
the one scenario in which the cost is lost: the controller crashed between
accepting the webhook and forwarding it, and neither `result.md` nor
`output.json` contains it.

**What was added to contract 1's schema** (R4): `runID` and `attempt` inside the
report — a `completion.json` lifted out of the bucket arrives without an
envelope, and a report that cannot name its own run is not a backup copy;
`failedPhase`, `reason`, `message` — section 4; `runtime` with the versions of
the image, the contract and the CLI — without them a behavior change across a
fleet of clusters on different tags is diagnosed by guesswork.

The report says nothing about git. The entrypoint pushes nothing and opens no
pull request, so it has no branch, commit or pull request to report; one the
agent made is in `summary`, in the agent's own words.

**Delivery.** At-least-once, with the receiver idempotent on
(`runID`, `attempt`). Authentication is the `callback-token`, minted by the
**controller**: `callbackURL` is cluster-local, and without a token any pod in
the agent namespace could send a forged completion for somebody else's run. The
controller checks the token, the token's binding to the run, and the `runID` in
the body.

Pod retries: up to five attempts with exponential backoff, no longer than 60
seconds in total. **An undelivered webhook does not change the exit code** (R10).
The report is not the result of the work but a message about it; the result is
already in storage, the outcome is visible to the controller through the Job's
exit code, and the contents will be lifted by the backend from
`runs/{runID}/`. Failing a successful run because the controller restarted would
be substituting the means for the end.

---

## 14. Timeout, cancellation, eviction

**`HALIPHRON_TIMEOUT_SECONDS` is the budget for the `run` phase, not for the
pod.** Cloning a monorepo and uploading a two-gigabyte log must not eat into the
time allotted to the model. The Job's `activeDeadlineSeconds` is deliberately
larger and serves as a backstop — precisely so that the normal timeout has time
to upload the partial result.

**On a timeout the run is not cut off dry:** SIGTERM to the agent, 30 seconds,
SIGKILL, after which the entrypoint **goes through the remaining phases** — it
parses the partial output and saves it — and exits with code 11. Forty minutes of work that did not fit into an hour cost the same
as work that did, and there is no reason to throw them away.

**What a stopped claude-code run spent is read from its transcript**,
`$CLAUDE_CONFIG_DIR/projects/*/<session id>.jsonl`. The CLI prints its cost,
tokens and turns only in its result object, and stopped by SIGTERM it prints
none. When there is no result:

- the cost is `totalCostUSD` of the last `cost-state` record, which the CLI
  writes as it exits on SIGTERM. Like `total_cost_usd` it counts from the start of
  the conversation (section 14a);
- the tokens and turns are those of the answers completed since the launch, one
  per message id, without subagents', as in the result object;
- the request under way when the CLI was stopped is not counted;
- a CLI killed outright, by SIGKILL or for memory, writes no `cost-state`: the
  tokens and turns are reported and the cost is absent.

SIGINT does not replace this: the CLI then races its own exit to print the
result, and with nonessential traffic disabled it mostly loses. Check all of it
against the real CLI before raising its version.

**A SIGTERM from outside** — cancellation, eviction, drain — arrives with a
budget of `HALIPHRON_GRACE_SECONDS`, and within that budget the entrypoint does,
in this order:

1. stop the agent;
2. `persist` — the result into storage;
3. `notify` with status `cancelled`.

The order is a priority by value: the durable result, then the code, then the
notification. Whatever the agent had not pushed by the time it was stopped
stays in the pod, and goes with it.

Cancellation is indistinguishable from eviction by exit code — both give 143.
What distinguishes them is `status` in the report, and if the report did not
arrive, the controller, which knows it ordered the kill.

---

## 14a. Sessions

A run whose spec has `session` keeps its pod after the agent's first answer and
takes follow-up messages from the person who started it, until the session
ends (architecture §12.5, ADR 40). The three `HALIPHRON_SESSION_*` variables are
how the pod knows; without them every rule of this section is absent and the
pod behaves exactly as sections 3 to 14 describe.

**A turn is one run of the agent's CLI.** Turn 1 is the pipeline of section 3
as it stands, prompt and all. After it the entrypoint does not go on to
`finalize`; it waits. Each later turn starts the CLI again resuming the same
conversation from the CLI's own transcript on the pod's disk, with the messages
received since as its prompt, and goes through `run`, `parse`, `output` and
`persist` again, in that order, under the same rules. `finalize` and `notify` run once, when the session ends.

| Runtime | Turn 1 | A later turn |
|---|---|---|
| `claude-code` | as in section 8 | the same arguments plus `--resume <session id>`, the id from turn 1's result |
| `codex` | as in section 8 | `codex exec … resume <session id>` with the same options |
| `opencode` | as in section 8 | the same arguments plus `--session <session id>` |
| `antigravity` | as in section 8 | the same arguments plus `--conversation <session id>` |

A turn whose CLI reported no session id cannot be resumed: the session ends
after it, `SessionLost`. The transcript lives in the CLI's state under `$HOME`,
which is the pod's own volume, and travels nowhere.

**The prompt of a later turn** is the messages it took, oldest first, each as
the person wrote it, separated by a line `--- message N ---`. The system prompt
of a session run carries one more paragraph than section 7b's: that the agent
is in a session, that the person reads its final message as the answer and can
reply, and that it may leave `/workspace/.haliphron/turn.json` saying how it
left the turn: `{"state": "needsInput" | "done", "questions": [{"id", "text",
"options"}]}`. The file is optional and read the way `output.json` is (no
symlink, 64 KiB); a file that does not parse is ignored and logged, never a
failure. Absent, the state is `needsInput` and there are no questions. The
entrypoint removes it before each turn, so a turn never inherits the last
one's.

**Messages are pulled.** Between turns the entrypoint long-polls
`GET {callback}/messages?runID=…&after=N&wait=30`, `N` being the highest seq it
has taken. The controller answers as soon as it holds messages above `N`, with
at most 16, or with `close: true` once the session has been asked to close, or
after the wait with nothing. A refused or failed poll is retried with backoff
inside the idle window; the poll's failure is never the session's end, only
the clock is. The pod has no inbound port in this either.

**A turn is reported before the next one starts.** After a turn's `persist` phase the
entrypoint posts a `TurnReport` to `{callback}/turns`: the turn number, the
highest seq it answered (`consumedSeq`, 0 for turn 1), its exit code and reason,
the reply — the CLI's final message, redacted, at most 64 KiB, with the state
and questions of `turn.json` — and that turn's usage, its own and no earlier
turn's (see below). The controller answers 200
once the report is on its volume. The post is retried like the completion
webhook (section 13) and then given up: the turn is persisted whatever happens
to its report, and the next turn may start.

**A turn's usage is what that turn added.** Some CLIs, resuming a conversation,
go on counting from its start, and the entrypoint subtracts what they had
counted before:

| Runtime | Counted from the start of the conversation | The launch's own |
|---|---|---|
| `claude-code` | `total_cost_usd` | tokens, turns |
| `codex` | tokens | — (it reports no cost) |
| `opencode` | — | cost and tokens, per step |
| `antigravity` | the totals of its `result`, which are not read | tokens, per step |

`durationMs` is measured by the entrypoint and is always the turn's own. A total
of zero, or a turn killed before the CLI printed or recorded one, leaves the last
total standing: what a stopped turn spent, when the CLI kept it, is in the next
turn's usage. A total lower than the last one is a count that started over, and
is that turn's whole. Check the table against the real CLI before raising its
version.

**Each turn is durable before the next one starts**, for the same reason
`persist` follows the result at once in section 3. `result.md` and
`output.json` are written again by every turn and hold the latest one's: the
run's result is its last answer. The work tree is the same from turn to turn;
what the agent commits, pushes or proposes, and when, is its own decision, as
for one turn. The phase reports of section 6 and the checkpoint are turn 1's: a phase
is reported once per attempt, so `completedPhases` says how far the first turn
got, which is what a retry needs to know.

**Each turn has `HALIPHRON_TIMEOUT_SECONDS`** for its `run` phase, with the
timeout behaviour of section 14: a turn that times out exits 11, is reported
and persisted, and does not end the session. A turn that fails in any other
way is reported with its code and does not end it either, except a storage
failure (21) or a configuration failure (30), which end it at once: the next
turn would meet the same failure with the model already paid for.

**The session ends** at the first of:

| Reason | When |
|---|---|
| `SessionIdle` | no message has arrived for `HALIPHRON_SESSION_IDLE_SECONDS` since the last turn ended |
| `SessionClosed` | the messages poll answered `close: true`; a turn under way finishes first |
| `SessionDone` | the agent left a turn with `state: done` |
| `SessionLifetime` | `HALIPHRON_SESSION_MAX_SECONDS` have passed since turn 1 started; a turn under way finishes, no new one starts |
| `SessionTurns` | the turn just finished was number `HALIPHRON_SESSION_MAX_TURNS` |
| `SessionLost` | the session cannot go on: an attempt after the first (see below), a turn whose CLI reported no session id, or a turn that failed on storage (21) or configuration (30) |

Messages that arrived and were not answered when the session ends are left for
the backend to mark undelivered; the pod does not take a turn for them. Then
`finalize` and `notify` run once. The completion report carries
`session: {turns, endReason}`, and its usage is the sum of every turn's.

**Ending a session is not a failure.** The run's exit code is its last turn's:
0 after a good turn, whatever ended the session, so a session that went idle
after a good answer is `Succeeded`, with the end reason as the run's reason. A
`SIGTERM` (cancellation, eviction) during a wait ends the session at once and
goes through section 14's shutdown; during a turn it is section 14 as it
stands.

**A session is not reopened on a new attempt.** The transcript is on the pod
that died, and the pod has no read path from storage (section 9). An attempt
after the first runs section 3 as a retry always does — the checkpoint skips
the model if turn 1 was persisted — and then ends the session at once,
`SessionLost`, without waiting for messages. Resuming a conversation on a new
pod is deferred (section 20).

**Deadlines.** The controller sizes the pod's deadline for the whole session:
`activeDeadlineSeconds` is `maxLifetimeSeconds` plus one turn's
`timeoutSeconds` plus the slack it adds for a one-shot run, so the backstop
never cuts the last turn short. The credentials the run carries must outlive
the session for the same reason, and the backend issues them for that long
(Cluster API §10a).

---

## 15. Security inside the pod

Section 14 of the architecture defines the perimeter; here is what the image is
responsible for.

| Control | How |
|---|---|
| non-root | `runAsUser 1000`; the image requires no writes outside the four emptyDirs, and `/repos` for a run with extra repositories |
| read-only toolchains | environments mounted read-only at `/opt/env`, appended to the agent's PATH only, never to the entrypoint's own (section 2.3) |
| read-only root | CLI caches redirected into `$HOME` (section 2.3) |
| no ServiceAccount token | `automountServiceAccountToken: false`; the image never reaches the cluster API with anything |
| no storage credentials | presigned links to its own prefix only |
| no token in `.git/config` | a credential helper, remote reset after the clone |
| no secrets in the agent's environment | a volume instead of `envFrom`, a reduced environment for the child process |
| no secrets in the logs | a redaction filter on everything uploaded |
| no secrets in the MCP configuration | substitution by reference to a variable |
| tool ceiling | intersection with the policy in the `role` phase |
| early exit without tools | `mcp-verify` → 30 |

The last one deserves to be said plainly: **an agent that did not get the tools
it was promised does not fail — it cheerfully does something else.** A run that
"succeeded" and produced a plausible but invented result is more expensive than
an explicit failure at startup, because the failure is visible immediately and
the invention only at review, if you are lucky.

---

## 16. Versions

**The contract.** `HALIPHRON_CONTRACT` carries the major the controller expects;
the entrypoint compares it with its own and, on a mismatch, exits 30 before
anything else (R7). The major changes when the meaning of something existing
changes: a phase name, the semantics of an exit code, the directory layout. The
minor is additive by definition — a new optional variable, a new report field —
and an image that has not heard of it behaves exactly as before.

An image a major behind looks, without this check, like a run that "for some
reason cannot find the prompt". With the check, it looks like
`reason: ContractMismatch` in the UI.

**The image.** Pinned by digest in `spec.image`: reproducibility of the second
attempt matters more than the convenience of a moving tag. A role may declare its
own image on top of the base one — a team whose agents work with terraform and
kubectl needs those binaries inside. A base image plus overlays, not a universal
monster; an overlay is obliged to preserve the entrypoint and the contract, and
that is checked by the same test suite.

**Why not "upstream image + entrypoint from a ConfigMap"** (the original
specification's option): upstream images have no `git`, no `gh`/`glab`, no `jq`;
versions drift uncontrolled; and fifteen hundred lines of shell through a
ConfigMap means no versioning, no tests and a 1 MiB limit. Our own image, our own
tag, our own tests.

**The base is Debian slim, not Alpine.** Claude Code needs Node, and a full
glibc `curl` and GNU coreutils are required.

**The CLIs are pinned** in the Dockerfile, opencode to a 2.x release
(`@opencode/cli`). Its 1.x line (`opencode-ai`) has a different configuration
shape, permission format and plugin API; the entrypoint writes the 2.x ones, and
an image built with 1.x would start an agent with none of the role's rules.
antigravity is one file from Google's GitHub releases, checked against a SHA-512
pinned beside the version. It is released almost daily and its hooks and output
format are what the role's rules rest on, so a new version is taken only with a
run of the real CLI, not of the test's stand-in.

---

## 17. One container, not two

The specification assumed an init container for the clone. The decision is **one
container**: the entrypoint does the clone. The clone requires the same
credential helper, the same git identity and the same user as the agent that
works in the clone afterwards; splitting it across containers forces the setup to be
duplicated and synchronized through an emptyDir. There is no gain, and three
points of divergence.

~~An init container is justified in one case — downloading the input artifacts
of previous workflow steps into `/workspace/.haliphron/inputs/`: a separate
responsibility with separate credentials.~~ Struck when input files arrived
(delta R17). The init container was justified by separate credentials, and there
are none: the pod reads its inputs from the controller with the callback token
it already holds (section 2.4). What is left is a phase, `inputs`, after the
clone — which owns the whole workspace and would refuse a directory an init
container had already filled. Phase 3's workflow inputs are inputs whose source
is a previous step's artifacts, delivered by the same path.

---

## 18. Deltas

**The edits are applied.** The table is a log: it explains why the listed files
say what they say, and what to look at during review.

| # | What | Was | Became | Where applied |
|---|---|---|---|---|
| R1 | The per-run Secret in the pod | `envFrom` | a volume at `/haliphron/secrets/`, 0400 — and one `secretKeyRef` for the prompt | `agentrun-crd.md` §11 |
| R2 | When the result is uploaded | just before `notify` | the `persist` phase right after `output`, before anything else that can fail | `architecture.md` §11, `runtime.go` |
| R3 | A storage failure | code 30, class `config`, not retried | code 21, class `infra`, retried | `phase.go`, `architecture.md` §12.2 |
| R4 | `CompletionReport` | no identification and no failure cause | `runID`, `attempt`, `failedPhase`, `reason`, `message`, `runtime` | `api/cluster/v1/openapi.yaml`, `completion.go` |
| R5 | `output.json` | the agent writes the whole file, always mandatory | the agent writes the payload; the envelope is the entrypoint's; mandatory when the node declares a schema | `architecture.md` §8, `output.schema.json` |
| R6 | `readOnlyRootFilesystem` | "not always achievable" | `true`, by moving the CLI caches into `$HOME` | `architecture.md` §14, `agentrun-crd.md` §11 |
| R7 | The contract version | none | `HALIPHRON_CONTRACT`, major checked at startup | `runtime.go` |
| R8 | The node's output schema | nothing said about how it reaches the pod | the reserved `output.schema.json` key in the role ConfigMap | `runtime.go` |
| R9 | Log chunk numbering | unspecified | a thousand-number block per attempt, six digits with leading zeros | this document, §6 |
| R10 | An undelivered webhook | unspecified | does not change the exit code | `api/runtime/v1/openapi.yaml` |
| R11 | Classification of clone failures | all git → 20, retried | 401/403/404 → 30; surmountable → 20 | this document, §4 |
| R12 | Checking the prompt digest | "makes it possible to verify" | mandatory, a mismatch → 30 | `runtime.go` |
| R13 | `.haliphron` in the working tree | not considered | `.git/info/exclude` before the agent starts | this document, §3 |
| R14 | Redacting secrets from what is uploaded | not considered | a filter on every byte leaving the pod | this document, §11 |
| R15 | The agent child process's environment | inherits everything | reduced to the model key and the MCP headers; the git credential through the helper and the `gh`/`glab` wrappers, never as a variable | this document, §2.2 |
| R16 | The name of the runtime switch | `AGENT_TYPE` (from nib) | `HALIPHRON_AGENT` | `runtime.go` |
| R17 | Input files | an init container in phase 3, with credentials of its own | the `inputs` phase after `clone`, reading from the controller with the callback token; the manifest in the Secret as `inputs.json` | this document §2.4, §3, §17; `runtime.go`, `inputs.go`, `progress.go` |
| R19 | Git after the agent | the entrypoint commits leftovers, pushes to a branch the backend names and creates or updates a pull request | nothing: the agent branches, commits, pushes and opens a pull request itself, with the run's git credential, when its task calls for it; the `commit`, `push` and `pr` phases, `targetBranch`, `createPR` and the report's `repo` are gone | this document §2.2, §3, §12; `runtime.go`, `completion.go` |
| R18 | One answer per pod | the pod exits after its answer | a run with `session` waits between turns, resuming the CLI's conversation, pulling messages from the controller and posting each turn to it | §14a, `session.go`, `progress.go` |

---

## 19. Contract test checklist

The image is verified **without a cluster and without a backend**: `docker run`,
a directory of secret files instead of a volume, and an HTTP stub that serves
both halves of the artifact port. That harness — `FakeControlPlane` — ships as
part of the contract, like `FakeBackend` and `FakeController` in the first two:
without it the "image" track cannot proceed in parallel.

**The checklist runs twice**, once per artifact mode. The image implements both
and an installation will run one of them; a checklist that exercised only the
optimisation would let the default path ship untested. Relay is the fake's
default, matching what an installation gets with nothing configured.

Its object storage is not MinIO: objects live in a map and the links are signed
with HMAC over the method, the key and the expiry. What the image must get right
is the shape of the exchange and the answers it gets when the exchange goes
wrong — 403 on an expired signature, a POST policy that refuses a key outside
its prefix, a 413 on a spent artifact budget — and each of those is a row below.
Where a real S3 or a real controller would differ in a way the image can
observe, the fake says so in a comment. The row that MinIO alone can settle,
that the presigned links also work against a real implementation, belongs to the
first integration and not to this checklist.

One difference the fake cannot reproduce and states outright: it sets
`HALIPHRON_PROMPT` as a literal, where a cluster sets it through
`valueFrom.secretKeyRef`. The variable inside the container is identical; the
difference is in what `kubectl describe pod` would show, and reproducing that
needs a kubelet.

**Configuration and startup:**

- [ ] `HALIPHRON_CONTRACT` a major above the image's own → 30, `reason: ContractMismatch`, the agent never started
- [ ] a required variable is missing → 30 before any network call
- [ ] a secret file is not in place → 30, with the file name in the message rather than "permission denied"
- [ ] `docker run --read-only` with tmpfs on the four directories → the run completes end to end
- [ ] the container starts as non-root and requires no write outside an emptyDir
- [ ] an environment that is not mounted, or is empty → 30, `EnvironmentMissing`, before the model is started
- [ ] an environment's `bin` is on the agent's PATH after the image's own, and not on the PATH of the entrypoint's git
- [ ] an environment name that is not a plain name → 30, `MalformedConfiguration`

**Prompt:**

- [ ] `HALIPHRON_PROMPT` is missing → 30 at `validate`, before the model is called and before any network call
- [ ] the prompt digest did not match → 30, `PromptDigestMismatch`, the model was never called
- [ ] the prompt is written under `/haliphron/run/` and never passed as a command-line argument
- [ ] the prompt does not appear in `result.md`'s redaction pass — it is the customer's text, not a credential, and redacting it would empty the log of what the agent was asked to do

**The artifact path, both modes:**

- [ ] every object of the layout in section 9 lands under `runs/{runID}/`, with identical keys in both modes
- [ ] an upload failure → 21, class `infra`, retryable — never 30
- [ ] `HALIPHRON_ARTIFACT_MODE` unset → relay, not a failure and not object-store

**Relay mode:**

- [ ] the pod waits for the acknowledgement before it treats an object as durable
- [ ] the acknowledgement's `ref` is what the report carries, verbatim, rather than one the pod constructed
- [ ] the controller unreachable → 21, retryable, and the exit code is not 30
- [ ] a 413 on a spent artifact budget → the object is dropped, the run carries on, the log says so
- [ ] a 409 (the run is configured for object storage) → 30, not retried
- [ ] no `presigned.json` in the secret mount → the run proceeds; the absence is the mode, not a defect
- [ ] the digest header matches the body, and a corrupted body is refused by the fake

**Object-store mode:**

- [ ] a presigned PUT returned 403 (an expired signature) → 21, not 30
- [ ] the bundle carries no GET keys, and the run needs none
- [ ] `presigned.json` missing while the mode says object-store → 30, naming the key

**Resumption:**

- [ ] `HALIPHRON_COMPLETED_PHASES` containing `run` and `persist`, with attempt > 1 → the `run` phase is skipped, the model was never called
- [ ] the same list with attempt 1 → a full run: this pod has none of that attempt's product to report
- [ ] a list containing `run` but not `persist` → a full run, because the previous attempt's output never became durable
- [ ] a list containing a phase name this image does not recognise → the name is dropped, and an unrecognised `run` cannot cause a skip
- [ ] a resumed attempt with the forge and the MCP servers down → every phase from `clone` to `mcp-verify` is `skipped`, the run succeeds
- [ ] an absent variable → `checkpoint` is `skipped`, not failed
- [ ] a resumed attempt numbers its chunks past the previous attempt's instead of overwriting them
- [ ] a resumed attempt's report still names `result.md` and `output.json`, reconstructed from the fixed layout
- [ ] every phase that completes `ok` is reported to the controller as it happens, in execution order
- [ ] a phase report that fails to deliver is logged and does not fail the run

**Ordering and durability:**

- [ ] a flush while another chunk is being uploaded → no byte of the log is uploaded twice or lost, and `persist` does not wait
- [ ] a failure after `persist` → `result.md` and `output.json` are already durable; the second attempt does not pay for the model
- [ ] `completion.json` in the store is byte-for-byte equal to the webhook body
- [ ] the controller is unreachable for all 60 seconds of retries → the exit code is the same as it would have been on successful delivery

**Git:**

- [ ] the token does not appear in `.git/config` after the clone
- [ ] `.haliphron/` is in `.git/info/exclude`, so the agent's `git add -A` leaves it out
- [ ] the clone is on the base branch; the entrypoint creates no branch, and after the agent runs no git command that writes
- [ ] the agent's git configuration carries the credential helper, and its `gh`/`glab` read the working repository's token — a stored one and a minted one alike
- [ ] a 403 on the clone → 30, not 20
- [ ] a 500 from the forge on the clone → 20
- [ ] a run without `HALIPHRON_REPO_URL` → `clone` and `clone-extra` are `skipped`, the agent gets no git credential, the run succeeds
- [ ] a clone of a base other than the default branch also has the default branch locally

**Plugins:**

- [ ] a marketplace pinned to a full commit SHA is fetched at that commit, not cloned; a checkout that is not at the pin is refused and not left behind
- [ ] a resumed attempt reuses a pinned marketplace only if it is at its commit
- [ ] a marketplace at a branch is still cloned at that branch
- [ ] a pinned marketplace with a reserved name is not registered by source

**Agent and output:**

- [ ] an MCP server did not come up → 30 before the model is started
- [ ] `HALIPHRON_GIT_PROVIDER=gitlab` together with a GitHub MCP → 30, with an explicit message
- [ ] the node schema is declared and the file is missing → 12
- [ ] the node schema is declared and the file does not match it → 12, with the path to the mismatch in `message`
- [ ] no schema and no file → success, `data: {}`
- [ ] the agent produced no text → `result.md` exists and contains the stub
- [ ] `usage` is normalized: claude-code gives cost, codex gives tokens, opencode gives both per step and they are summed, antigravity gives tokens per step and they are summed, and the fields are present for all four
- [ ] a session's usage is the sum of its turns', each turn's its own: a cost or tokens the CLI counts from the start of the conversation are charged once
- [ ] `usage.rateLimits` holds the last reading of each window of a Claude subscription, and is absent for a key billed per token
- [ ] each reading in `usage.rateLimits` has `observedAt`, when the agent was told
- [ ] with a Claude subscription key, claude-code runs with `--output-format stream-json --verbose`, and with any other key with `--output-format json`
- [ ] with a Codex access token, codex gets `CODEX_ACCESS_TOKEN` and neither `CODEX_API_KEY` nor `OPENAI_API_KEY`, and starts with `apps`, `remote_plugin` and, when no plugin was installed, `plugins` disabled; with an API key nothing is disabled
- [ ] `CODEX_HOME` exists before the first `codex` command, those of the `plugins` phase included
- [ ] a Codex access token with another agent or with a gateway → 30, `CredentialMismatch`, before the model is started
- [ ] of the stream only a complete result object and plain text reach the log and the result; an event, a piece of one or an oversized one never does

**Timeout and signals:**

- [ ] a `run` timeout → 11, but `parse`, `output` and `persist` have been passed
- [ ] claude-code stopped at the timeout, or by a SIGTERM from outside, before it printed a result → the report has the cost, tokens and turns from its transcript; with no transcript the run ends the same way, without them
- [ ] SIGTERM in the middle of a run → the result is uploaded, the report carries `status: cancelled`, and it fits in the grace period
- [ ] SIGTERM with `HALIPHRON_GRACE_SECONDS=10` → `persist` and `notify` are performed

**Redaction:**

- [ ] the agent prints the contents of `/haliphron/secrets/` → not one log chunk contains the values
- [ ] a secret in `result.md` → absent from the report's `summary` as well
- [ ] the variables in `agent-env.json` reach the agent's environment, and no value of a `secretEnv` reaches a log chunk
- [ ] a variable that is in `agent-env.json` and on the container with the same value is not redacted; one whose values differ is
- [ ] a server whose name is also a redacted value, shown connected → `mcp-verify` passes, and the log has the row with `***`
- [ ] `agent-env.json` naming a reserved variable → 30, `MalformedSecret`, before the model is started
- [ ] a container variable `CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS` reaches a claude-code agent; `CLAUDE_CODE_OAUTH_TOKEN` and `CLAUDE_CODE_USE_BEDROCK` from the container do not

**Input files:**

- [ ] `inputs.json` with one PNG → the file is in `/workspace/.haliphron/inputs/` with mode 0444 and the right bytes before `run` starts, and `inputs` is `ok`
- [ ] no `inputs.json` → `inputs` is `skipped`, and nothing else changes
- [ ] the controller serves bytes that do not match the digest → 21, class `infra`, the agent never runs
- [ ] the callback refuses a key outside the run's manifest, and a token of another run
- [ ] codex is started with `--image` for each image input, opencode with `--file`
- [ ] no input name or byte reaches a log chunk

**Runtime equivalence:**

- [ ] for every role in the fixture, the effective set of operations on claude-code and on codex is the same
- [ ] for every role in the fixture, opencode's rules decide each operation as claude-code under `-p` would, for `build`, `general` and `explore` alike
- [ ] for every role in the fixture, antigravity's hook decides each operation as claude-code under `-p` would, or more strictly
- [ ] a "read-only" role cannot write a file into `/workspace` on any runtime

**opencode:**

- [ ] started as `opencode run --standalone --format json --agent build`, the prompt on stdin and nowhere in the arguments
- [ ] its rules, instruction file and provider are in `OPENCODE_CONFIG_CONTENT`; the key is in `HALIPHRON_LLM_API_KEY` alone and not inlined anywhere
- [ ] a role's MCP header value is in the agent's environment and never in `opencode.json`; a server `opencode mcp list` does not show connected → 30
- [ ] a marketplace plugin's skills, agents, commands and MCP servers land in opencode's places; its hooks are logged as left out; a source that leaves the catalogue is refused and the agent told
- [ ] the role's `opencode` packages are installed with `opencode plugin add` in `$HOME`; one that fails is reported to the agent and the run goes on
- [ ] `trustRepositorySources` false or absent sets `OPENCODE_DISABLE_PROJECT_CONFIG=1`

**antigravity:**

- [ ] started as `agy --no-server --disable-slash-commands --output-format stream-json`, the prompt on stdin and nowhere in the arguments, never with `--dangerously-skip-permissions`
- [ ] the hook is in place before every turn, `bypassPermissions` included; a policy that is missing or does not parse, or a panic, is `deny` with exit 0
- [ ] `trustRepositorySources` false or absent, or no repository: started outside the work tree, with no `--add-dir`, and nothing from the repository's `.agents/` runs
- [ ] a link in the work tree does not lead a file tool out of it
- [ ] exit 0 with a `status` other than `SUCCESS`, or cut short by a denied action, → 10
- [ ] `maxTurns` ends the turn with exit 10, and starts over with the next turn of a session
- [ ] a role's MCP header value reaches the server and is in neither `mcp_config.json` nor the agent's environment; a server that does not answer → 30
- [ ] a marketplace plugin's skills, agents, commands and MCP servers are installed; its hooks are logged as left out
- [ ] `HALIPHRON_IMAGE_AGENT` naming another agent → 30, `WrongAgentImage`, nothing cloned

---

## 20. Deferred

| # | Question | Decision | Condition for revisiting |
|---|---|---|---|
| 1 | ~~`opencode` as a third runtime~~ | **Done**: a column of the table in section 8, opencode's rules there, and the import of marketplace plugins in 7a; the equivalence is `TestOpenCodesRulesGrantWhatClaudeCodeWouldAndNothingMore` | — |
| 2 | A repository cache | Not doing it. Cloning a monorepo on every run costs minutes and traffic | When clone time becomes a noticeable share of the duration. The solution: a PVC with a bare mirror and `--reference` |
| 3 | Live log viewing through `kubectl logs -f` | Not doing it. Chunks work identically for a local cluster and for a cluster behind NAT, and they outlive the pod | If the upload-interval latency becomes a complaint — shorten the interval, it is a parameter |
| 4 | Verifying cost inside the pod | Not doing it: the pod is an interested party and its arithmetic is untrustworthy by construction | Once there is a proxy in front of the LLM; accounting moves there and becomes unforgeable |
| 5 | Input artifacts of workflow steps | The `inputs` phase and the controller's callback route (section 2.4), with the previous step's artifacts as the source; no init container (R17) | Phase 3, together with the workflow engine |
| 6 | Signing the report with a per-pod key | Not doing it: `callback-token` gives the same origin guarantee inside the cluster, and per-pod key management is a separate operational burden | If a non-repudiation requirement for reports appears |
| 7 | Resuming a session on a new attempt | Not doing it: the session ends `SessionLost` (§14a). The transcript would have to be uploaded after every turn and read back by the next pod, and the pod has no read path from storage | When evictions of session pods are frequent enough to matter. The transcript would travel like an input: uploaded as an artifact, fetched by the controller with the lease, read by the pod from the controller |
