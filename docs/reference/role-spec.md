# Role spec

A role is a reusable agent configuration: an agent and a model, a model key, a
tool policy, MCP servers, plugins, environments, resource limits and a set of
files. A run names a role, and the role supplies what the request did not
state.

Roles are created and replaced with `PUT /api/v1/roles/{name}`; see the [REST
API reference](rest-api.md#roles). The request body is the spec object
documented here, and so is the `spec` of an [`AgentRole`
manifest](../how-to/manage-roles-through-pull-requests.md). The MCP tool [`put_role`](mcp-tools.md#put_role) takes the same
object and applies the same rules.

Defined in [`backend/app/role.go`](../../backend/app/role.go) and
[`api/run/v1/runspec.go`](../../api/run/v1/runspec.go); the type is `RoleSpec` in
[`api/run/v1/role.go`](../../api/run/v1/role.go).

## Naming

The spec is **camelCase**, unlike the rest of the public API. It is stored
whole as JSON and its shape follows the rendered run spec, which is a machine
contract.

Fields this build does not understand are ignored, not refused. A role written
for a newer control plane still runs.

The role's **name**, in the URL, is lower-case letters, digits, `-`, `_` and
`.`, starting and ending with a letter or a digit, at most 253 characters
(`RoleName` in `backend/app`). Any other name is refused with a 422 on the
`name` field.

## Top-level fields

Every field is optional.

| Field | Type | Notes |
|---|---|---|
| `description` | string | what the role is for; configures nothing; at most 1 KiB; see below |
| `agent` | string | `claude-code`, `codex`, `opencode` or `antigravity` |
| `model` | string | |
| `image` | string | overrides the installation's image for the agent, and must carry that agent: an image of another one ends the run with exit 30, `WrongAgentImage`. An image older than the release that added `repos` ignores a run's extra repositories and works in the working repository only |
| `permissionMode` | string | `default`, `acceptEdits`, `bypassPermissions` or `plan` |
| `maxTurns` | integer | |
| `systemPrompt` | string | **appended** to the agent's system prompt, never substituted; at most 32 KiB; see below |
| `env` | array of [EnvVar](#env) | the container's environment, and the agent's too unless the name is reserved; see below |
| `secretEnv` | array of [SecretEnvVar](#secretenv) | variables in the agent's environment whose values are managed secrets; see below |
| `modelCredential` | string | the name of the model key the role's runs use instead of their agent's default; see [below](#modelcredential) |
| `resources` | [Resources](#resources) | |
| `mcpServers` | array of [MCPServer](#mcpservers) | |
| `nodeSelector` | object of string to string | replaces the installation default outright |
| `tolerations` | array of [Toleration](#toleration) | replaces the installation default outright |
| `environments` | array of string | prepared toolchains mounted read-only at `/opt/env/<name>`, each `bin` appended to the agent's PATH; at most 8; see below |
| `session` | [Session](#session) | keeps the pod after the agent's answer for follow-up messages; see [below](#session) |
| `reportProgress` | boolean | `true` offers the role's runs the `report_progress` tool; off by default; see [below](#reportprogress) |
| `delegation` | boolean | `true` tells the role's agent how to start other agents; off by default; see [below](#delegation) |
| `canStart` | array of string | the only roles the role's runs may start others under; at most 64; left out and `[]` are not the same; see [below](#canstart) |
| `toolPolicy` | [ToolPolicy](#toolpolicy) | omit it, or leave `allow` empty, for everything the installation permits |
| `plugins` | [PluginSpec](#pluginspec) | marketplaces to fetch and plugins to install; when unset, a `settings.json` in `configFiles` may say the same |
| `configFiles` | object of string to string | **flat** filename to contents — not a path; see below |
| `clusterSelector` | object of string to string | stored, but **not applied** by this release's placement; see [below](#clusterselector) |

### Example

```json
{
  "description": "Implements a change and opens a pull request.",
  "agent": "claude-code",
  "model": "anthropic/claude-opus-5",
  "permissionMode": "acceptEdits",
  "maxTurns": 40,
  "resources": {"cpu": "2", "memory": "4Gi", "ephemeralStorage": "20Gi"},
  "toolPolicy": {"deny": ["Bash(rm:*)"]},
  "plugins": {
    "marketplaces": [{"name": "acme", "url": "acme/claude-plugin"}],
    "enabled": ["acme-infra-coder@acme"]
  },
  "configFiles": {
    "settings.coder.json": "{\"outputStyle\":\"concise\"}"
  }
}
```

---

### PluginSpec

| Field | Type | Notes |
|---|---|---|
| `marketplaces` | array of [PluginMarketplace](#pluginmarketplace) | at most 16 |
| `enabled` | array of string | `plugin@marketplace`, at most 64 |
| `opencode` | array of string | opencode's own packages, at most 32; opencode runs only — see below |
| `trustRepositorySources` | boolean | default **false**; see below |

### PluginMarketplace

| Field | Type | Notes |
|---|---|---|
| `name` | string | the name the catalogue declares for itself — the `@suffix` in `enabled` |
| `url` | string | `owner/repo` or an `https://` git URL. Required |
| `ref` | string | branch, tag or full commit SHA; empty means the default branch. See [Pinning a marketplace](#pinning-a-marketplace) |

The marketplace name is **not** derivable from the repository: a catalogue in
`acme/claude-plugin` may well call itself `acme`, and that is the half
after the `@`.

Every `enabled` entry must name a marketplace the **same document** declares, or
the role is refused with a 422 naming the entry. The resolution chain picks one
source and that source is the only one that speaks, so a plugin whose catalogue
is declared somewhere else would never have it registered: the install could only
fail in the pod, after the lease was cut.

#### Pinning a marketplace

A branch or a tag can be moved after the role is saved; a commit cannot. Set
`ref` to a full commit SHA — 40 hexadecimal digits, or 64 for a SHA-256
repository; upper case is accepted and read as lower case — and every run
uses the catalogue exactly as it was at that commit. The pod fetches that one
commit at depth 1 and checks that `HEAD` is the commit before it registers the
catalogue. If the commit cannot be fetched (it was force-pushed away, or no
branch or tag reaches it any more) or the checkout ends up anywhere else, the
marketplace is reported as unavailable and the run goes on without its plugins,
like any other marketplace that fails.

- An abbreviated SHA (`7c3f1a9`) is **not** a pin. A server only serves a
  commit by its full name, and a short one reads the same as a branch name, so
  it is cloned as a branch and fails unless a branch of that name exists.
- The pin covers the catalogue repository: its `marketplace.json` and every
  plugin it carries by relative path. A plugin whose catalogue entry points at
  another repository is fetched as that entry says; pin it in the catalogue
  itself, with a full SHA as its source's `ref`, if it must not move.
- A catalogue that declares a name claude-code reserves for Anthropic's own
  marketplaces is registered by the CLI from its own clone of the default
  branch. Pinned, it is refused instead, since the pin would silently not apply.

Only `owner/repo` and `https://` are accepted. The pod authenticates to git with
an https token and has no key, so an `ssh://` or `git@` source could not be
fetched; it is refused when the role is saved rather than an hour later in a
pod. A private repository is fetched with the run's own git credential, so that
credential must reach both the run's repository and the marketplace.

**opencode** has no marketplaces. An opencode run still gets every `enabled`
plugin: the pod reads the catalogue itself and copies the plugin's skills,
agents (as subagents named `<plugin>/<name>`), commands and MCP servers (named
`plugin_<plugin>_<server>`) to where opencode looks. A plugin's hooks are not
carried over; opencode cannot run them. `opencode` lists what opencode installs
natively, with `opencode plugin add`: an npm package — `name`, `@scope/name`,
either with `@version` — or a git package, `github:owner/repo#ref` or
`git+https://host/path#ref`. Local paths and tarball URLs are refused. A run of any
other agent ignores the list.

```json
"plugins": {
  "marketplaces": [{"name": "acme", "url": "acme/claude-plugin"}],
  "enabled": ["acme-infra-coder@acme"],
  "opencode": ["opencode-wakatime@1.2.0"]
}
```

**antigravity** gets every `enabled` plugin too: the pod reads the catalogue,
rewrites the plugin into the form that CLI handles and installs it. Skills,
agents, commands and MCP servers (named `plugin_<plugin>_<server>`) are carried
over, hooks are not. Two enabled plugins with the same name cannot both be
installed. Google's own marketplace is not available: it needs a Google account.

`trustRepositorySources` decides whether the cloned repository's own
`.claude/settings.<role>.json` may choose marketplaces and plugins, overriding
the list above. For an opencode run it also decides whether the repository's own
`opencode.json` and `.opencode/` (its plugins, agents and MCP servers) are
loaded; `false` drops them, and the repository's `AGENTS.md` with them. For an
antigravity run it decides the same about the repository's `.agents/`; with
`false` its `AGENTS.md` and `GEMINI.md` are not loaded, and the agent is told
where to read them. It
defaults to false, and is false for a run without a role. A plugin is arbitrary
code that runs beside the agent, and whoever starts a run names the repository,
so set it to `true` only for a role that runs against repositories the
installation controls. The full resolution order is in
[the agent runtime contract](../contracts/agent-runtime.md).

### `settings.json` as the role's plugins

A role whose `plugins` is unset may declare its plugins the way a repository
does: a claude-code `settings.json` among its `configFiles`, under
`settings.<role>.json` or `settings.json`, the first of the two that exists.

```json
{
  "configFiles": {
    "settings.json": "{\"extraKnownMarketplaces\":{\"example-chat\":{\"source\":{\"source\":\"github\",\"repo\":\"example/claude-plugins\"}}},\"enabledPlugins\":{\"mattermost@example-chat\":true}}"
  }
}
```

Only two keys are read:

- `extraKnownMarketplaces` — each entry's `source` must be `github` (with
  `repo`) or `git` (with an `https://` `url`), with an optional `ref`. The key
  is the marketplace's name.
- `enabledPlugins` — entries set to `true`, as `plugin@marketplace`.

They are read **strictly** when the role is saved. A `directory` or `url`
marketplace, which names something on a developer's machine or a catalogue a
pod cannot authenticate to, is refused with a 422 naming the file and the
entry, as is anything [PluginSpec](#pluginspec) itself would refuse. The
backend then renders them into the reserved `plugins.json` at lease time, so the
pod sees exactly what a role with `plugins` would have produced.

Nothing else in the file is applied. Its `permissions` in particular would
widen the tool ceiling, which is the backend's to compute from `toolPolicy`.
The file is still mounted with the other `configFiles`.

When `plugins` is set, it wins, and a `settings.json` beside it is only a file.

### A note on `configFiles` keys

The keys are flat file names — `settings.coder.json` — and not paths. They
become ConfigMap data keys verbatim, and a ConfigMap key may not contain a
separator, so a role written with `".claude/settings.json"` in it would fail
materialisation in the cluster. It is refused when the role is saved rather than
rewritten, because a key silently rewritten is a file the role believes it
shipped and the pod never sees.

## `description`

What the role is for, in a sentence or two. It configures nothing, and no run
behaves differently because of it.

It is written for whoever chooses between roles. The UI shows it beside the
name. The MCP tool `list_roles` returns only the name and the description of
each role, and an agent reads that when it picks a role for a child run. Say
what the role does and what it will not do, for example "Reviews a change and
reports problems. Pushes nothing.", rather than how it is configured.

The limit is 1 KiB (`MaxRoleDescriptionBytes` in `backend/app`), measured in
bytes, because `list_roles` puts every description into the caller's context at
once. A longer description is refused with a 422 when the role is saved.

## `systemPrompt`

Text added to the agent's system prompt. It extends what is already there and
replaces nothing. The agent sees, in order:

1. the CLI's own system prompt — claude-code's tool instructions, left intact
2. haliphron's instruction: where structured output goes, where artifacts go,
   where the repositories are, and the node's output schema when there is one.
   It says nothing about branches, commits, pushes or pull requests — those are
   the agent's to decide, and the role's `systemPrompt` is the place to set a
   team's rules for them
3. haliphron's text about starting other agents, when the role sets
   [`delegation`](#delegation)
4. the role's `systemPrompt`

On claude-code, 2 to 4 are passed together through `--append-system-prompt`.
codex and antigravity have no equivalent flag, so they become a prefix of the
prompt in the same order. opencode gets them as a file named in its `instructions`, which it adds
after its own prompt.

A role cannot switch the rules in step 2 off. They are what the rest of the
pipeline relies on, and a role that could replace them would produce runs that
exit 0 with their output somewhere nobody reads.

It is material, not spec: the backend renders it into the per-run ConfigMap
under the reserved key `system-prompt.md`, and a file the role ships under that
name in `configFiles` is dropped. A prompt that is empty or only whitespace
ships no file, unless `delegation` puts its text there.

The limit is 32 KiB (`MaxRoleSystemPromptBytes`), measured in bytes. The prompt
reaches claude-code as a single command-line argument, and Linux caps one
argument at 128 KiB. A longer prompt is refused with a 422 when the role is
saved.

## `configFiles`

Filename to contents. These become a ConfigMap in the target cluster, mounted
into `/haliphron/role/`.

They travel beside the run spec and never inside it: whatever the controller
materialises is not a spec field.

They are the fallback layer of the entrypoint's role resolution chain — used
when the repository does not carry its own equivalents.

## `toolPolicy`

| Field | Type | Limits |
|---|---|---|
| `allow` | array of string | at most 256 entries, each at most 256 characters |
| `deny` | array of string | at most 256 entries, each at most 256 characters |

The stored policy is intersected with the installation's policy ceiling
(`HALIPHRON_TOOL_ALLOW` and `HALIPHRON_TOOL_DENY`; see
[configuration](configuration.md#tool-policy-ceiling)).

A deny in the ceiling cannot be lifted by a role.

The intersection is computed by the backend at admission. Neither the
controller nor the pod recomputes it.

One rule is added in the pod: on claude-code, a run that carries the platform's
own MCP server always gets `mcp__haliphron__*` in `--allowedTools`, so `allow`
never has to name it. A deny of the server or one of its tools still wins.

## `resources`

Container limits, and optionally lower requests. A resource whose request is
not stated is requested at its limit, so a role that states no `requests` places
the pod in the Guaranteed QoS class. A lower request is the role's choice of
Burstable: more runs fit on a node, and the kubelet may evict a run that uses
more memory than it requested when the node runs short.

| Field | Type | Pattern |
|---|---|---|
| `cpu` | string | `^[0-9]+(\.[0-9]+)?(m)?$` |
| `memory` | string | `^[0-9]+(\.[0-9]+)?(Ki\|Mi\|Gi\|Ti\|k\|M\|G\|T)?$` |
| `ephemeralStorage` | string | same as `memory` |
| `requests` | object | `cpu`, `memory`, `ephemeralStorage`, with the patterns above |

Each quantity is at most 32 characters. Nothing is checked when the role is
saved. A malformed quantity is refused by the controller, not dropped, and so
is a request above its limit: the lease is refused with `InvalidSpec` naming
the field, for example `runtime.resources.requests.memory`, and once no cluster
is left to try the run fails with `status_reason` `NoEligibleCluster`.
A request with no limit beside it is sent as a request only, and the
namespace's LimitRange supplies the limit. A Docker host ignores `requests`.

```json
"resources": {"cpu": "4", "memory": "8Gi", "requests": {"cpu": "500m", "memory": "2Gi"}}
```

A pod with no `ephemeralStorage` limit is bounded only by the namespace's
[LimitRange](helm-values.md#limit-range).

## `mcpServers`

| Field | Type | Required | Limits |
|---|---|---|---|
| `name` | string | yes | 1 to 128 characters |
| `transport` | string | yes | `stdio`, `http` or `sse` |
| `url` | string | no | at most 2048 characters |
| `command` | string | no | at most 512 characters |
| `args` | array of string | no | at most 64 entries, each at most 1024 characters |

The entrypoint's `mcp-verify` phase proves the servers came up before the
agent runs, and exits 30 when they did not.

## `env`

| Field | Type | Limits |
|---|---|---|
| `name` | string | `^[A-Za-z_][A-Za-z0-9_]*$`, at most 128 characters |
| `value` | string | at most 4096 characters |

Never put a credential here: the values are readable in the role, the run and
the pod, and they are **not redacted** from the run's logs. A credential goes in
[`secretEnv`](#secretenv).

The variables are set on the container. Those whose names are not
[reserved](#reserved-names) are also passed to the agent's own environment,
through the per-run Secret's `agent-env.json`. A reserved one reaches the
container only, with one exception: a claude-code agent also gets the Claude Code
settings, the names starting `CLAUDE_CODE_`. For example:

```json
"env": [{"name": "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS", "value": "900000"}]
```

Still not passed are the `CLAUDE_CODE_*` names that choose a credential, a
provider or an endpoint: those containing `OAUTH`, `API_KEY` or `CREDENTIAL`,
those starting `CLAUDE_CODE_USE_` or `CLAUDE_CODE_SKIP_`, those ending `_URL`,
`_TOKEN` or `_AUTH`, and `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC`. The agent
image does this, so it needs an agent image that has the rule; an older one
starts and ignores the setting. The run's log names the settings it passed.

## `secretEnv`

| Field | Type | Limits |
|---|---|---|
| `name` | string | `^[A-Za-z_][A-Za-z0-9_]*$`, at most 128 characters, not [reserved](#reserved-names), unique within the role |
| `secret` | string | the name of a stored secret; required |

At most 64 entries.

Each variable is added to the agent's own environment with the value of a
managed secret. It is how a plugin's MCP server gets a credential: claude-code
expands `${NAME}` in a plugin's `.mcp.json` from its own environment.

```json
"secretEnv": [{"name": "GRAFANA_TOKEN", "secret": "grafana-agent-token"}]
```

The secret must exist when the role is saved, or the role is refused with a 422
naming the entry. The value is read when each lease is cut, into the per-run
Secret under `agent-env.json`, and never appears in the run spec or the CR. A
secret deleted since is left out with a warning in the backend's log; the run
proceeds without the variable. Every value at least eight characters long is
redacted from the run's logs.

**The agent can read these.** This is the one deliberate exception to keeping
credentials out of the agent's environment (ADR 39 in the
[architecture](../architecture.md)). Give it a narrow credential — a read-only
token, scoped to what the role needs — never an administrator's, and never a
token another system already uses. A chat token is never one of them: agents do
not post in chat, the backend posts their answers.

### Reserved names

Names the entrypoint sets itself, which a role may not set in the agent's
environment:

- any name starting `ANTHROPIC_`, `CLAUDE_`, `CODEX_`, `OPENAI_`, `OPENCODE_`,
  `HALIPHRON_` or `GIT_`;
- `PATH`, `HOME`, `USER`, `SHELL`, `TMPDIR`, `GH_TOKEN`, `GL_TOKEN`,
  `GITHUB_TOKEN`, `GITLAB_TOKEN`, `LD_PRELOAD`, `LD_LIBRARY_PATH`,
  `NODE_OPTIONS`;
- in a role whose `agent` is `antigravity`, also any name starting `GEMINI_`,
  `AGY_` or `ANTIGRAVITY_`, and `GOOGLE_GEMINI_BASE_URL`.

The comparison ignores case. A role that could set `ANTHROPIC_BASE_URL` could
send the model key to a host of its choosing. In `secretEnv` a reserved name is
refused when the role is saved; the pod refuses one too, with exit 30
`MalformedSecret`, if it arrives anyway. The list is `AgentEnvNameFor` in
[`api/run/v1/agentenv.go`](../../api/run/v1/agentenv.go).

## `modelCredential`

The name of a stored model key (**Secrets → Model keys**). Runs under the role
use this key instead of the default key of their agent.

```json
"agent": "claude-code",
"modelCredential": "team-a"
```

- A role that sets `modelCredential` must also set `agent`, because a key works
  with some agents only.
- The key must exist and list the role's agent. Otherwise the role is refused
  with `422`.
- If a run asks for a different agent than the role's, and the key does not
  list that agent, the run is refused with `422`.
- The key is chosen when the run is accepted and saved on the run. Editing the
  role later does not change the key of a run that is already waiting.
- A run cannot choose its key itself; only a role can.

## `environments`

Names of prepared toolchains — `go-1.24`, `terraform-1.9` — that every run under
the role mounts. Each name is `^[a-z0-9][a-z0-9._-]{0,62}$`, none repeated, at
most 8; anything else is refused when the role is saved.

```json
{"environments": ["go-1.24", "terraform-1.9"]}
```

- **The role names; the cluster decides what the name is.** Each Kubernetes
  cluster lists its environments in the runtime chart
  (`agents.environments.items`): a PersistentVolumeClaim in the agent
  namespace, or an OCI image mounted as an image volume. The same role works on
  clusters with different storage, and a role cannot reach a volume the
  operator did not list.
- **Placement waits for a cluster that has all of them.** Unlike
  [`clusterSelector`](#clusterselector), this does restrict where a run goes. A cluster reports the
  environments it can mount now — for a claim, only once it is `Bound` — and a
  run is placed only where every one of the role's is. Until then it waits in
  `Queued`. The Clusters page shows each cluster's list, and the role editor
  warns about a name no active cluster reports. A Docker host mounts no
  environments.
- **Read-only, and after the image's own tools.** Each is mounted at
  `/opt/env/<name>`; `/opt/env/<name>/bin`, when there is one, is appended to the
  end of the agent's PATH in the role's order. A tool the image ships — `git`,
  `node`, `gh` — always wins, and the git and forge commands the entrypoint
  runs itself never see the environments at all. Variables a toolchain needs
  (`JAVA_HOME`, `GOROOT`) go in [`env`](#env).
- **Missing is a failure, not a degraded run.** An environment that is not
  mounted or is empty in the pod fails the run in `validate`, exit 30,
  `EnvironmentMissing`, before the model is called.

The agent is told in its system prompt which environments it has, where they
are, and that they are read-only.

## `session`

Present, the role's runs keep a **session**: the pod stays after the agent's
answer, and a person continues the conversation with the
[messages API](rest-api.md#sessions) or the MCP `send_message` tool. Each field
is optional and is held under the installation's limit at admission.

| Field | Default | Range | Installation limit |
|---|---|---|---|
| `idleTimeoutSeconds` | `900` | 60 to 86400 | `HALIPHRON_SESSION_MAX_IDLE_SECONDS`, 3600 |
| `maxLifetimeSeconds` | `7200` | 300 to 86400 | `HALIPHRON_SESSION_MAX_LIFETIME_SECONDS`, 7200 |
| `maxTurns` | `20` | 2 to 1000 | `HALIPHRON_SESSION_MAX_TURNS`, 100 |

`maxTurns` counts the session's answers, the first included. It is not the
top-level `maxTurns`, which bounds the agent's own turns inside each answer.

A request may narrow each bound or turn the session off with `"session": false`,
and may raise none. A session holds its slot, its pod's requests and any locks
its run holds while it waits, so enable it on roles a person talks to, not on
roles a schedule or an alert runs: those runs are one-shot whatever the role
says. The agent's system prompt tells it it is in a session; it ends the session
itself by leaving `/workspace/.haliphron/turn.json` with `"state": "done"`, and
asks questions with `"questions": [{"id", "text", "options"}]`.

```json
{"description": "Answers questions about the payments service and makes the changes agreed",
 "session": {"idleTimeoutSeconds": 600, "maxTurns": 10}}
```

## `reportProgress`

`true` offers the role's runs the MCP tool
[`report_progress`](mcp-tools.md#report_progress), with which the agent says in
one line what it is doing while it works. Absent or `false`, the tool is not in
their list and a call to it is refused.

It is read from the role as it is now, so turning it off stops runs already
working. A child run follows its own role, not its parent's, and a run without a
role never reports. The setting only offers the tool; how often to report is for
the role's `systemPrompt` to say.

```json
{"description": "Implements a change and opens a pull request",
 "reportProgress": true,
 "systemPrompt": "Call report_progress when a new stage of the work starts."}
```

## `delegation`

`true` adds a short text in front of the role's `systemPrompt`. It tells the
agent that it may start other agents through the haliphron MCP server: choose a
role by its description with [`list_roles`](mcp-tools.md#list_roles), start it
with [`run_agent`](mcp-tools.md#run_agent) and always name the `role`, push what
the other agent has to see, and read the result with
[`get_run_result`](mcp-tools.md#get_run_result), or hand the rest of the task to
a run that starts when the others are done, with
[`schedule_agent`](mcp-tools.md#waiting-for-runs). When to do it is for the role's
`systemPrompt` to say.

```json
{"description": "Implements a change and opens a pull request",
 "delegation": true,
 "systemPrompt": "When the pull request is open, have it reviewed by the role that fits best, and fix what matters. At most two reviews."}
```

It is a text and not a permission. Every run is offered these tools, with or
without it, within the limits on
[depth and children](../how-to/call-haliphron-over-mcp.md#let-agents-start-their-own-runs).
[`canStart`](#canstart) is the permission.

A child run follows its own role, not its parent's. The text is left out when
the installation has no `mcpEndpoint`, because its runs do not get the haliphron
server.

## `canStart`

The roles under which an agent of this role may start other runs. The control
plane holds every child to it, over MCP and REST.

| `canStart` | The role's runs may start |
|---|---|
| left out | what the run that started them may start; anything, when a person or a service started them |
| `[]` | nothing |
| `["reviewer"]` | `reviewer` only, and not their own role |

```json
{"description": "Reviews a pull request",
 "canStart": []}
```

It is there for a prompt injection. An agent that reads a repository can be
talked into calling `run_agent`, and without a list it may name the role that
holds production secrets.

- A role without a list passes on the limit of the run that started it. So a
  reviewer that may start only `coder` cannot have `coder` start `sre`.
- A role with a list uses its own, even one wider than that of the run that
  started it. Give a wide list only to a role whose prompt you would trust any of
  its callers to write.
- The role's own name has to be in the list for it to start a run like itself. A
  call to `run_agent` without a `role` asks for exactly that.
- [`schedule_agent`](mcp-tools.md#waiting-for-runs) is not held to it. It continues
  the run under the role it already has.
- The [role limit](rest-api.md#role-limits) of the token holds beside it. A child
  has to pass both.
- `list_roles` offers an agent only what it may start.

The limit is fixed when a run is admitted. An edit of the role reaches the runs
admitted after it. To stop what an earlier one may still start,
[cancel its tree](rest-api.md#post-apiv1runsidcancel-tree).

Names are checked for their form and not for whether the role exists: two roles
may name each other, and one of them is saved first. `[]` together with
`delegation` is refused.

A person, a service token, a schedule, an alert or a chat message is not held to
it. A role with no list that one of them starts may start anything, so every role
that reads text you do not control needs a list. A result travels the other way
too: a role that reads what an infected reviewer wrote is open to the same
injection, whoever started it.

For a role kept as an `AgentRole` manifest, upgrade the runtime chart first. A CRD
that does not know the field drops it, and the role has no limit.

## `toleration`

Mirrors the Kubernetes toleration.

| Field | Type | Values |
|---|---|---|
| `key` | string | at most 253 characters |
| `operator` | string | `Exists` or `Equal` |
| `value` | string | at most 253 characters |
| `effect` | string | `NoSchedule`, `PreferNoSchedule` or `NoExecute` |
| `tolerationSeconds` | integer | |

## `clusterSelector`

Accepted and stored, but this release's placement does not read it. A run is
placed on any `Active` cluster that is not at its quota, runs the run's agent,
reports every one of the role's [`environments`](#environments), and has not
refused the run before — whatever labels it carries. Do not rely on
`clusterSelector` to keep work in one place.

---

## Resolution order

For any one setting, the value that reaches the pod is the first of:

1. the run request
2. the role
3. the installation default

A request can state only `agent`, `model` and `maxTurns` of the role's fields
(plus the timeout, the budget and the repositories, which a role does not
have), and can narrow or turn off its `session`, never widen it. Everything
else — `permissionMode`, `env`, `resources`, `mcpServers`, `environments`,
`image` and the rest — comes from the role or the installation
alone, and the model key from the role or the agent's default, never from the
request.

`toolPolicy` is the exception to "first of": it is intersected with the policy
ceiling rather than overridden by it. `permissionMode` is passed through as the
role states it.

`nodeSelector` and `tolerations` do not merge with the installation's
`agent.nodeSelector` and `agent.tolerations`. A role that sets either replaces
it, so reading a role states where its runs go.

A run's spec is rendered once at admission and handed out byte-for-byte on
every lease afterwards: `agent`, `model`, `image`, `permissionMode`,
`maxTurns`, `env`, `resources`, `mcpServers`, `nodeSelector`, `tolerations`,
`environments` and the intersected `toolPolicy`. The model key is chosen at
admission too, and so is what the run may start (`canStart`). Editing those in a role does not change what an already admitted
run executes — including its later attempts and an operator's retry.

The rest of the role is material, read again from the role each time a lease
is cut: `configFiles`, `plugins`, `systemPrompt`, `delegation` and `secretEnv`. An edit to
them reaches a run that is still queued, and one that is retried or reassigned
to another cluster; a controller's own retries inside one lease keep what that
lease carried.

`reportProgress` is read at neither moment but each time a run lists its tools
or reports.

Deleting a role is a soft delete. Runs admitted under it keep naming it. A run
leased after the deletion still runs its frozen spec, but without the role's
files, plugins, system prompt and secret variables.

## Default roles

The backend seeds one role the first time a process serving the public API
starts: `classificator`, the chat bot's default, which routes a request to the
role that fits it rather than doing the work
([connect a Mattermost bot](../how-to/connect-a-mattermost-bot.md#the-classificator)).
It is seeded once. An edit to it is kept, and deleting it is permanent: the seed
looks for any role of that name ever stored, deleted ones included.
