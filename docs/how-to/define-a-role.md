# How to define a role

A role is a reusable agent configuration: an agent and a model, a model key, a
tool policy, MCP servers, plugins, environments, resource limits and a set of
files. Define one when you find yourself sending the same settings with every
run.

You need a token carrying `admin`: nothing less changes a role. Reading roles
needs only `runs:read` or `roles:read`; a token limited to some roles sees only
those. To let people without `admin` propose changes, [manage roles through pull
requests](manage-roles-through-pull-requests.md).

In the UI, roles are under **Roles**. The form covers the common fields, and
**Edit as JSON** edits the whole document, including the fields the form does
not show (`nodeSelector`, `tolerations`, `session`).

## Create one

```sh
curl -sX PUT https://haliphron.example.com/api/v1/roles/coder \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{
    "description": "Implements a change and opens a pull request.",
    "agent": "claude-code",
    "model": "anthropic/claude-opus-5",
    "permissionMode": "acceptEdits",
    "maxTurns": 40,
    "resources": {"cpu": "2", "memory": "4Gi", "ephemeralStorage": "20Gi"}
  }'
```

The spec is **camelCase**, unlike the rest of the public API. The name in the
URL is lower-case letters, digits, `-`, `_` and `.`, starting and ending with a
letter or a digit; `Infra Coder` is refused with a 422.

`agent` is `claude-code`, `codex`, `opencode` or `antigravity`. Saving checks the plugins,
the file names, the secret variables, the environment names, the model key and
the lengths of `description` (1 KiB) and `systemPrompt` (32 KiB), and refuses a
mistake with a 422 naming the field. It does not check the `resources`
quantities: a malformed one is found when the first run is dispatched.

Then name it on a run:

```sh
curl -sX POST https://haliphron.example.com/api/v1/runs \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"prompt":"...","repo":"...","role":"coder"}'
```

A request can override only the role's `agent`, `model` and `maxTurns`; the
rest is the role's. Anything neither states comes from the installation
defaults. A request that changes the agent of a role naming a
[model key](#give-the-role-its-own-model-key) the new agent cannot use is
refused with a 422.

The full field list is in the [role spec
reference](../reference/role-spec.md).

## Restrict what the agent may run

```sh
-d '{
  "permissionMode": "acceptEdits",
  "toolPolicy": {
    "deny": ["Bash(rm:*)", "Bash(curl:*)", "WebFetch"]
  }
}'
```

The role's policy is intersected with the installation's ceiling
(`agent.toolPolicy` on the chart). A deny in the ceiling cannot be lifted by a
role — so put anything that must never happen anywhere in the ceiling, and
per-role restrictions here.

The intersection is computed once, at admission. Neither the controller nor
the pod recomputes it.

## Give the agent extra tools

```sh
-d '{
  "mcpServers": [
    {"name": "jira", "transport": "http", "url": "https://mcp.internal/jira"},
    {"name": "grafana", "transport": "http", "url": "https://mcp.internal/grafana"}
  ]
}'
```

The `mcp-verify` phase proves the servers came up before the agent starts. A
server that does not answer fails the run with exit 30. An antigravity run
speaks streamable HTTP and stdio only: a server of the `sse` transport fails it
too.

Agent pods reach only the CIDRs allowed by the agents' NetworkPolicy, which
excludes the cluster's own private ranges by default. An MCP server on an
internal address is unreachable until you add its CIDR to
`agents.networkPolicy.allowedCIDRs` on the runtime chart.

## Give the role plugins

A plugin bundles skills, agents, hooks and MCP servers, and is installed from a
marketplace — a git repository carrying a `.claude-plugin/marketplace.json`.

```sh
-d '{
  "plugins": {
    "marketplaces": [{"name": "acme", "url": "acme/claude-plugin"}],
    "enabled": ["acme-infra-coder@acme"]
  }
}'
```

`url` is `owner/repo` or an `https://` git URL. `enabled` is always
`plugin@marketplace`, and the marketplace half is the name the **catalogue
declares for itself**, which is not always the repository's: a catalogue in
`acme/claude-plugin` may call itself `acme`. Check it with
`claude plugin marketplace list` after adding the repository locally, or read
the `name` at the top of its `marketplace.json`.

In the UI's role form you only type the repository. For GitHub and GitLab the
backend reads the catalogue's `marketplace.json` with the installation's git
token, fills in the name, and lists the plugins as checkboxes that add the
`@name` part for you. If it cannot read the catalogue, nothing is filled in and
you type the name and the plugin names yourself. You can still change the name.
A name that is already saved is never replaced, but the form warns when it
differs from the one the catalogue declares, because the CLI registers the
marketplace under the catalogue's name.

A run under this role installs them before the agent starts, in the `plugins`
phase, and the run's log names each one.

### Private marketplaces

They work with no extra configuration. The entrypoint fetches each marketplace
with the **run's own git credential** — the same one it uses for the repository
— and hands the local checkout to the CLI, so no credential ever reaches the
agent process.

Two consequences to plan for. That one credential must reach both the run's
repository and the marketplace — a per-repository token that opens only the
former cannot fetch the marketplace ("repository not found" in the run's log).
And the credential is offered **only to the hosts of the run's own
repositories** — or, for a run with no repository, to the host of the role's
first marketplace — so a private marketplace on another forge cannot be
fetched; put it on the same forge, or make it public.

A marketplace that cannot be fetched, or a plugin that will not install, does
not fail the run. The run's log and the pod's stderr say why, the agent starts
without those plugins, and its instructions name what is missing so that it can
say so in its answer.

Pin a version with `ref`, a branch, a tag or a full commit SHA:

```sh
-d '{"plugins": {"marketplaces": [
      {"name": "acme", "url": "acme/claude-plugin",
       "ref": "7c3f1a9e2b4d6f8a0c1e3b5d7f9a2c4e6b8d0f1a"}]}}'
```

A tag or a branch can be moved after the role is saved; a full SHA cannot, so
every run installs exactly what you reviewed. An abbreviated SHA is not a pin.
See [pinning a marketplace](../reference/role-spec.md#pinning-a-marketplace).

### opencode runs

opencode has no marketplaces: the pod copies each `enabled` plugin's skills,
agents, commands and MCP servers to where opencode looks, without its hooks.
opencode's own packages go in `plugins.opencode` (**Plugins → OpenCode
packages** in the form):

```sh
-d '{"agent": "opencode", "plugins": {"opencode": ["opencode-wakatime@1.2.0"]}}'
```

### antigravity runs

Google's Antigravity CLI installs the role's plugins from the same marketplaces:
their skills, agents, commands and MCP servers, without their hooks. Google's own
marketplace needs a Google account, so a run cannot use it.

### Letting a repository choose instead

By default only the role's list is installed. A repository is untrusted input,
whoever starts a run names the repository, and a plugin is arbitrary code
running beside the agent with the role's secrets.

For a role that runs only against repositories you control, you can let each
repository decide its own tooling:

```sh
-d '{"plugins": {"trustRepositorySources": true,
     "marketplaces": [{"name": "acme", "url": "acme/claude-plugin"}],
     "enabled": ["acme-infra-coder@acme"]}}'
```

Then a repository's own `.claude/settings.<role>.json` — its
`extraKnownMarketplaces` and `enabledPlugins` — overrides the role's list.
Falling back, in order: that file, then the role's list, then the repository's
plain `.claude/settings.json`, then nothing. Those files are claude-code's
format, so only a claude-code run reads them; a run of any other agent takes its
plugin list from the role alone.

An opencode run also loads the repository's `opencode.json`, `.opencode/` and
`AGENTS.md` only under a role that trusts the repository. opencode has one switch
for all of them, so without it the repository's `AGENTS.md` is not read either:
put what matters in the role's `systemPrompt`, or turn the trust on.

An antigravity run loads the repository's `.agents/` — hooks, MCP servers,
plugins, agents, skills — only under a role that trusts the repository, because
that CLI runs them without asking. Without the trust its `AGENTS.md` and
`GEMINI.md` are not loaded either, but the agent is told where they are and may
read them. It never reads `CLAUDE.md`.

### If a marketplace is on an internal host

The same NetworkPolicy note as for MCP servers applies: agent pods reach only
the CIDRs `agents.networkPolicy.allowedCIDRs` permits, and the cluster's own
private ranges are excluded by default. A self-hosted forge needs its CIDR
added, or the clone fails.

## Ship configuration files with the role

`configFiles` become a ConfigMap in the target cluster, mounted into
`/haliphron/role/`.

The keys are flat file names, not paths: they become ConfigMap keys verbatim,
and a key containing `/` is refused when the role is saved.

```sh
-d '{
  "configFiles": {
    "settings.coder.json": "{\"outputStyle\":\"concise\"}",
    "CONVENTIONS.md": "Always add a regression test alongside a fix.\n"
  }
}'
```

These are the fallback layer of the entrypoint's role resolution chain. A
repository that carries its own equivalents wins over them, so a role can set
house defaults without overriding a team that has decided otherwise.

## Give the role its own model key

By default a role's runs use the default model key of their agent. To use
another stored key, name it, and name the agent too:

```json
{"agent": "claude-code", "modelCredential": "team-a"}
```

The key must be one made for that agent (see [Use several model
keys](provide-run-credentials.md#use-several-model-keys)). In the role form,
the **Model key** list shows only those keys.

## Give the agent prepared toolchains

```sh
-d '{"environments": ["go-1.24", "terraform-1.9"]}'
```

Each name is a toolchain the cluster operator listed in the runtime chart
(`agents.environments.items`), a volume or an OCI image. Every run under the
role mounts them read-only at `/opt/env/<name>`, with each `bin` at the end of
the agent's PATH; variables a toolchain needs, such as `GOROOT`, go in `env`.
In the form: **Environments**, which warns about a name no active cluster
reports.

A run waits in `Queued` until a cluster reports every one of them, and fails
with exit 30 `EnvironmentMissing` if one arrives empty in the pod. A Docker host
mounts none. See [`environments`](../reference/role-spec.md#environments).

## Pass variables and settings to the agent

```sh
-d '{
  "env": [{"name": "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS", "value": "900000"},
          {"name": "GOFLAGS", "value": "-mod=mod"}],
  "secretEnv": [{"name": "GRAFANA_TOKEN", "secret": "grafana-agent-token"}]
}'
```

`env` sets the container's environment, and the agent's too unless the name
is reserved (`ANTHROPIC_*`, `CLAUDE_*`, `OPENAI_*`, `GIT_*`, `PATH`, …). A
claude-code agent also gets the Claude Code settings, `CLAUDE_CODE_*`, except
those that choose a credential, a provider or an endpoint. The form warns about
a variable the agent will not see. The values are not masked in run logs, so do
not put a credential here.

`secretEnv` gives the agent the value of a stored secret, for a plugin's MCP
server that expands `${GRAFANA_TOKEN}`. The secret must exist when the role is
saved. Its value is masked in run logs. The agent can read it, so give it a
narrow token. The rules and the full
reserved list are in [`env`](../reference/role-spec.md#env) and
[`secretEnv`](../reference/role-spec.md#secretenv).

## Add to the agent's system prompt

```sh
-d '{"systemPrompt": "Answer in English. Work on a new branch named agent/<short-topic>, and open a pull request against the base branch when you are done."}'
```

It is appended after the CLI's own prompt and Haliphron's instructions, never
instead of them, and is at most 32 KiB. Haliphron itself creates no branch and
opens no pull request, so a role whose runs should end in one says so here, or
the run's prompt does. See
[`systemPrompt`](../reference/role-spec.md#systemprompt).

## Let the agent report progress

A run that works for an hour says nothing until its answer. To see what it is
doing, turn progress reports on for the role and say in its instructions when to
report:

```json
{
  "reportProgress": true,
  "systemPrompt": "Call report_progress when a new stage of the work starts."
}
```

The line is shown in the chat thread the run came from, in one post that is
edited, and as `progress` in every read of the run. Each report is one more tool
call, so leave it off for roles whose runs are short. See
[`reportProgress`](../reference/role-spec.md#reportprogress).

## Let people reply to the agent

Add a `session` block, and the pod stays after the agent's answer so that a
person can continue the conversation. See [how to continue a run as a
conversation](continue-a-run-as-a-conversation.md).

## Let the agent hand work to other roles

An agent is offered the tools that start other agents, but nothing tells it to
use them. Turn `delegation` on to tell it how, and say in its instructions when:

```json
{
  "delegation": true,
  "systemPrompt": "When the pull request is open, have it reviewed by the role that fits best, and fix what matters. At most two reviews."
}
```

The agent chooses by the roles' descriptions, so write those for it (see
[List roles over MCP](#list-roles-over-mcp)). Waiting for the other agent counts
against this run's own timeout and holds its slot. For work that takes longer than
a few minutes, tell the role to wait by ending: "start the three reviews, then call
`schedule_agent` with `wait_for_runs` and finish" (see
[Waiting for child runs](../explanation/waiting-for-child-runs.md)). Leave `delegation` off for the reviewer, or the
two may go on starting each other until the depth limit. It needs `mcpEndpoint`
set on the installation. See
[`delegation`](../reference/role-spec.md#delegation).

### Limit which roles it may start

An agent that reads a repository can be talked into starting a run by what it
reads. Name the roles it may start in `canStart`, for every role that works on code
or text you do not control:

```json
{
  "canStart": []
}
```

An empty list is none, which fits a reviewer. A role that has its work reviewed gets
`["reviewer"]`. Left out, there is no limit of the role's own, so check first which
of your roles hold secrets, and then which others can reach them. Upgrade every
backend replica before you rely on it, and the runtime chart too if you keep roles as
manifests. See [`canStart`](../reference/role-spec.md#canstart).

## Keep a role's runs on particular clusters

`clusterSelector` is accepted and stored, but this release's placement does not
read it: a run goes to any `Active` cluster that can run its agent. A role's
[`environments`](#give-the-agent-prepared-toolchains) do restrict placement,
to the clusters that report all of them.

## Size the pod

```sh
-d '{"resources": {"cpu": "4", "memory": "8Gi", "ephemeralStorage": "40Gi"}}'
```

The values are limits. Each resource is also requested at its limit unless the
role says otherwise, which makes the pod Guaranteed: Kubernetes reserves the
whole limit on a node, and the agent is the last candidate for eviction under
node pressure. A role whose runs mostly wait on the model can request less and
pack more runs on a node:

```sh
-d '{"resources": {"cpu": "4", "memory": "8Gi", "requests": {"cpu": "500m", "memory": "2Gi"}}}'
```

The price is eviction: a node short of memory may evict a run using more than
it requested, and the run's work and model spend are lost. A request above its
limit is refused by each controller it is dispatched to (`InvalidSpec`), and
once no cluster is left the run fails with `NoEligibleCluster`. A Docker host
ignores requests. In the form, both are under **Resources**.

Set `ephemeralStorage` for roles that clone large repositories or install
dependencies. Without it the pod's disk is bounded only by the namespace's
LimitRange, and the runtime chart's sets no ephemeral-storage default; a pod
that fills a node's disk shows up as unrelated pods being evicted.

Check the limits against `agents.limitRange.max` on the runtime chart — 8 CPU
and 32Gi by default. A pod above the maximum is refused by admission, not
clamped.

## Change one

`PUT` the whole spec again. There are no merge semantics: a role is edited by
something holding the whole object, and a half-applied merge on a document
whose shape changes with the product is how a run gets the wrong tool policy.

```sh
curl -s https://haliphron.example.com/api/v1/roles/coder \
  -H "Authorization: Bearer $TOKEN" | jq .spec > coder.json
# edit coder.json
curl -sX PUT https://haliphron.example.com/api/v1/roles/coder \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d @coder.json
```

**Most of an edit applies to the next run only.** The agent, model, model key,
image, permission mode, turns, env, resources, MCP servers, tool policy and
environments are fixed when a run is admitted, for all its attempts. The
role's `configFiles`, `plugins`, `systemPrompt` and `secretEnv` are read when a
run is leased, so an edit to them also reaches runs still queued and runs that
are retried. See [resolution
order](../reference/role-spec.md#resolution-order).

## Retire one

```sh
curl -sX DELETE https://haliphron.example.com/api/v1/roles/coder \
  -H "Authorization: Bearer $ADMIN_TOKEN"
```

A soft delete. Runs already admitted under the role keep naming it, and their
history stays readable. A run that is leased after the delete still runs, but
without the role's files, plugins, system prompt and secret variables.

## List what exists

```sh
curl -s https://haliphron.example.com/api/v1/roles \
  -H "Authorization: Bearer $TOKEN"
```

## Set roles up from your own agent

An agent connected to the MCP listener with an `admin` token can do all of the
above with `get_role`, `put_role` and `delete_role`, and can fill a role's
plugins with `inspect_marketplace`. See [MCP tools](../reference/mcp-tools.md#role-configuration).
`put_role` replaces the whole spec, like `PUT`, so ask the agent to read the
role with `get_role` before it changes one. These tools are never offered to an
agent that Haliphron itself started.

## List roles over MCP

Callers can also list roles over MCP with `list_roles`, which is how an agent
discovers what it may start a child run under. It returns only each role's name
and `description`, so the description is the only thing an agent has to choose
by. Write it for that reader: what the role is for, and what it will not do.
