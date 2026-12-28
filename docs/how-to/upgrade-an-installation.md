# How to upgrade an installation

The control plane and the target clusters are upgraded independently. A
version divergence between them is a normal state, not a fault — which is what
makes it possible to upgrade a control plane without coordinating an outage
window with every cluster that reports to it.

## Before you upgrade the control plane

Check the controller version range the new backend will accept:

```sh
helm show values deploy/charts/haliphron | grep -A3 ControllerVersion
```

Then check what your clusters are actually running:

```sh
curl -s https://haliphron.example.com/api/v1/clusters \
  -H "Authorization: Bearer $ADMIN_TOKEN"
```

Every cluster's `controller_version` must fall inside
`clusterProtocol.minControllerVersion` to `maxControllerVersion`. A controller
outside the range is told its failure is fatal and stops taking work.

Keep at least N-1 minor supported, or rolling out a new control plane locks
out every controller of the previous release.

## Upgrade the control plane

```sh
helm dependency build deploy/charts/haliphron

helm upgrade haliphron deploy/charts/haliphron -n haliphron --reuse-values \
  --set image.digest=sha256:...

kubectl -n haliphron rollout status deploy/haliphron
```

Migrations run at startup, before the process binds a port, with an advisory
lock serialising replicas. A rollout waits for its schema rather than starting
against half of one — which is why the Deployment has a startup probe with a
long fuse.

`helm upgrade` does not rotate the key encryption key or the bootstrap token.
Both templates read back the Secret they wrote last time.

Runs in flight are unaffected. A controller that cannot reach the control
plane during the rollout drives the work it already holds to completion and
queues its reports.

## Upgrade a target cluster

```sh
helm upgrade haliphron-runtime deploy/charts/haliphron-runtime \
  -n haliphron-system --reuse-values \
  --set image.digest=sha256:...
```

Registration is not repeated. The controller finds the identity Secret it
wrote the first time and reuses the key pair.

A Docker host is not a Helm release: its controller image is changed as
[`deploy/dockerhost/README.md`](../../deploy/dockerhost/README.md) describes,
and running agents are not touched by the restart.

Agent Jobs already running are not touched by a controller restart. The
controller rebuilds its view from the CRs, which is where everything that has
to survive a restart lives.

Upgrade the runtime chart before callers use a feature that needs the new
controller. A controller declares what it carries out on every lease poll, and
a run that needs a feature is leased only to a controller that declares it:

- a run with several repositories (`repos`) needs `extraRepos` (0.7.2);
- a run whose role names `environments` needs `environments` (0.7.3), and a
  cluster that reported every one of them;
- a run whose role keeps a `session` needs `sessions` (0.8.0).

Until its cluster is upgraded, such a run waits in `Queued` rather than
failing. A Docker host never declares `environments`; from 0.8.0 it declares
`sessions`.

Some changes are not fenced that way. A role's `resources.requests` (0.7.6)
reach the pod only through a controller that knows the field; an older one
drops it, and its runs are requested at their limits as before. A values file
that pins `cluster.runtimes` keeps its list across upgrades, so add `opencode`
or `antigravity` to it by hand if the cluster should run them.

### Drain it first if you would rather not

```sh
helm upgrade haliphron-runtime ... --reuse-values --set cluster.capacitySlots=0
```

The control plane stops leasing new work to it. Wait for its running runs to
finish, then upgrade and put the capacity back.

## Upgrade the agent images

The image decides what every run executes, and each agent has one of its own.
Left unset, `agent.images.<agent>` is the release the chart was cut with
(`javdet/haliphron-agent-<agent>:{{ .Chart.AppVersion }}`), so a chart upgrade
moves the agents with it. To pin one instead:

```sh
helm upgrade haliphron deploy/charts/haliphron -n haliphron --reuse-values \
  --set agent.images.claude-code=javdet/haliphron-agent-claude-code@sha256:...
```

Pin by digest. Runs already admitted keep the image their spec was rendered
with; the new digest applies to the next admission.

A role's own `image` is not moved by any of this. An agent image older than
the release that added `repos` (0.7.2) ignores a run's extra repositories and
works in the working repository only, and one older than 0.7.3 neither checks
nor puts on the agent's PATH the environments a role names. Rebuild role
images on the new base before those roles use either. A role pinned to an
image older than 0.7.4 also keeps dropping its `CLAUDE_CODE_*` variables, and
one older than 0.8.0 does not keep a session: it answers once and exits, as a
one-shot run does. From 0.8.1 the entrypoint opens no pull request: a role that relied on one
has to ask the agent for it in its `systemPrompt`, and a role pinned to an
image older than 0.8.1 cannot run a repository under a 0.8.1 controller.

## When the CRD schema changes

Nothing to do. The CRD ships in the chart's `templates/`, not `crds/`, so
`helm upgrade` applies schema changes.

Leave `crd.conversionWebhook.enabled` off. It must stay off until the
controller serves `/convert`; turning it on points the API server at a webhook
that is not there, and every read of an `AgentRun` then fails.

## Upgrading within 0.7

The 0.7 releases add migrations `0016` to `0029`. They are applied at startup
like any other, so a rollback past one of them needs the database restored
(see [roll back](#roll-back)). Beyond the chart upgrades above, a few changes
ask for a step of their own:

- **Runtime chart, 0.7.3.** The controller now needs `get` on
  `persistentvolumeclaims` for environments, and the chart's RBAC grants it.
  An installation that manages the controller's RBAC itself
  (`rbac.create: false`) has to add the rule.
- **Runtime chart, 0.7.6.** The CRD gains
  `spec.runtime.resources.requests`. Upgrade the runtime chart before roles
  set `resources.requests`; see above.
- **Model keys, 0.7.3.** Nothing to do: the single model key of an earlier
  installation becomes the key named `default`, the default of every agent it
  works with (a Claude subscription token: claude-code only), so no run's key
  changes. Further keys, and a role's `modelCredential`, are optional; see
  [use several model keys](provide-run-credentials.md#use-several-model-keys).
- **Slack, 0.7.0 and 0.7.1.** Following a thread without a mention needs the
  `message.channels`, `message.groups` and `message.mpim` events, and files
  attached in chat need the `files:read` scope. Without them the bot keeps
  answering mentions and names the files as not available.
- **Slack, 0.7.4.** The prompt's `sender_email` needs the `users:read.email`
  scope. Add it to the app's manifest and reinstall the app to the workspace;
  until then `sender_email` is empty and nothing else changes. See [connect a
  Slack bot](connect-a-slack-bot.md#create-the-slack-app).
- **Mattermost, 0.7.4.** `sender` and a run's `created_by` are now the
  account's username rather than the name the post displayed. The server's
  **Show Full Name** and **Show Email Address** settings decide whether the
  bot sees `sender_name` and `sender_email`.
- **Tokens, 0.7.4.** Existing tokens keep reaching every role. Limiting one is
  a deliberate step; see [manage installation
  credentials](manage-installation-credentials.md#give-a-team-a-token-limited-to-its-roles).
- **Telegram, 0.7.5.** New and off by default. Enabling it in the chart needs
  `telegram.allowedChats`; see [connect a Telegram
  bot](connect-a-telegram-bot.md).

## Upgrading to 0.8

0.8.0 adds migrations `0030` and `0031`, applied at startup. A rollback past
them needs the database restored (see [roll back](#roll-back)).

- **Audit log, migration `0030`.** The audit log becomes a table partitioned by
  month. The migration copies nothing, so it is quick however many records
  there are: the existing table becomes the first partition in place. Nothing
  is ever dropped until `backend.auditRetention` is set to an age of at least
  `30d`; it then drops the months wholly older than that.
- **Retention values.** `backend.runRetention` and `backend.auditRetention`
  take a Go duration (`2160h`) or a number of days (`90d`), and the backend now
  refuses to start on anything else. Before, `90d` was silently read as unset:
  an installation that set it that way starts deleting runs older than 90 days
  on its first reap. Check the value before upgrading. When
  `backend.runRetention` is not set, the install notes now warn that every
  finished run is kept for ever.
- **Sessions, runtime chart and agent image.** The CRD gains `spec.session` and
  `status.session`, and the controller declares `sessions`. Upgrade the runtime
  chart, and rebuild role images on the 0.8.0 base, before a role is given a
  `session`; see [the role's `session`](../reference/role-spec.md#session).
  Roles without one run exactly as before.

## Upgrading to 0.8.1

0.8.1 adds migrations `0032` and `0033`, applied at startup. A rollback past
them needs the database restored (see [roll back](#roll-back)).

- **Upgrade the agent image with the controllers.** The entrypoint no longer
  commits, pushes or opens a pull request, and the controllers no longer set
  `HALIPHRON_TARGET_BRANCH`. An agent image older than 0.8.1 refuses a run with
  a repository from a 0.8.1 controller (`MissingConfiguration`), so move the
  control plane, every runtime chart, every Docker host and every role image
  in one window. Runs that were mid-flight on an old image finish as they were.
- **Pull requests are the agent's.** A run no longer opens one by itself. Ask
  for it in the prompt or in the role's `systemPrompt`; the agent names the
  branch and the pull request. Clients that send `create_pr` or
  `target_branch` are refused with `422`: drop the fields. Migration `0033`
  drops the stored pull request links and strips the two fields from saved
  schedules, deferred runs and alert receivers.
- **The agent holds the git token.** A stored token now reaches the agent,
  which can push and open pull requests with it — and can be talked into
  leaking it. Before upgrading, replace a broad, non-expiring stored token with
  a fine-grained one scoped to the repositories runs need, or configure a
  GitHub App (migration `0032`), which mints a token per run that expires
  within the hour; see [provide run credentials](provide-run-credentials.md).

## Upgrading to 0.8.2

0.8.2 changes only the control plane and adds no migration; the runtime charts,
Docker hosts and agent images can stay on 0.8.1.

- **Two new token scopes, `roles:read` and `roles:write`.** Existing tokens
  keep exactly what they had: `runs:read` still reads roles, and writing one
  still takes `admin` unless a token is minted with `roles:write`. A client that
  checks the scope list a token reports should accept the two new values.
- **Apache License 2.0.** The images are labelled `Apache-2.0`.

## Upgrading to 0.8.3

0.8.3 changes only the control plane and adds no migration; the runtime charts,
Docker hosts and agent images can stay on 0.8.1 or 0.8.2.

- **A local retry keeps its git token.** A run whose attempt failed with class
  `infra` or `git` keeps its GitHub App tokens for fifteen minutes after it
  failed, so the controller's retry, which clones with the token its lease
  carried, no longer meets a token revoked during the pause before it. A run
  that fails that way for good has its tokens revoked fifteen minutes later
  rather than within a minute.

## Upgrading to 0.8.4

Migrations `0034`, `0035` and `0036` run at startup. The runtime chart and the
agent images can follow later.

- **Only `admin` changes a role.** The `roles:write` scope is gone. Migration
  `0034` turns it into `roles:read` on every token that had it, so such a token
  still reads roles and is refused when it saves one. Minting a token with
  `roles:write` is a `422`. To let a team keep changing its roles, [manage them
  through pull requests](manage-roles-through-pull-requests.md).
- **A repository no longer chooses plugins by default.**
  `plugins.trustRepositorySources` is now `false` when a role does not set it,
  and for a run without a role. Set it to `true` on the roles that rely on a
  repository's `.claude/settings*.json` for plugins, or on its `opencode.json`,
  `.opencode/` or — for opencode runs — `AGENTS.md`. The control plane tells the
  pod the decision in every lease, so it applies to older agent images too, from
  the first lease after the upgrade.
- **Roles can be manifests.** Off until you turn it on in both the runtime chart
  and the control plane. The runtime chart installs a second CRD, `agentroles`.
- **A list of allowed repositories.** Migration `0036` adds it, off. Nothing
  changes until an admin turns it on; see [restrict runs to allowed
  repositories](restrict-runs-to-allowed-repositories.md). With it on, runs must
  name repositories by `https://` URL, and queued runs, schedules and alert
  receivers that name a repository off the list stop starting.

## Upgrading to 0.8.5

No migration. The change is in the agent image: rebuild role images built on it.
The control plane, the runtime chart and Docker hosts can stay on 0.8.4 as long
as the agent image they start is 0.8.5.

- **The values of a role's `env` are no longer masked in run logs.** Only the
  values of its `secretEnv` are. Before you upgrade, look for credentials in the
  `env` of your roles and move them to
  [`secretEnv`](../reference/role-spec.md#secretenv).
- A connected MCP server whose name is also a masked value no longer fails the
  run with `MCPServersUnavailable`.

## Upgrading to 0.8.6

Migrations `0037` to `0039` run at startup. `0037` and `0038` add the tables for
progress reports and for the limits of a Claude subscription; `0039` lets a run
and a cluster name the agent `antigravity`. Upgrade the runtime chart as well:
its CRDs have the new fields and the new agent.

- **Each agent has an image of its own.** `javdet/haliphron-agent` is no longer
  published; `javdet/haliphron-agent-claude-code`, `-codex`, `-opencode` and
  `-antigravity` replace it. In the values, `agent.images.<agent>` replaces
  `agent.image`, and the chart does not render while the old value is there.
  `--reuse-values` carries it over from the previous chart even if you never set
  it, so upgrade the control plane this once with:

  ```sh
  helm upgrade haliphron deploy/charts/haliphron -n haliphron \
    --reset-then-reuse-values --set agent.image=null
  ```

  That flag needs Helm 3.14. If you pinned the image, pin the new ones in the
  same command. Without the chart, `HALIPHRON_AGENT_IMAGE_<AGENT>` replaces
  `HALIPHRON_AGENT_IMAGE`, and the backend does not start while the old one is
  set.
- **A Docker host with its own control plane**: run `install.sh` again with
  `--agent-image <agent>=<image>` for each agent.
- **Images of your own.** A role's `image` built on the old image keeps working
  for the agents that image has. Rebuild it on the image of the role's agent when
  you next change it. A role with an `image` and no `agent` takes the agent from
  the request, and the image then has to carry that one.
- **To run antigravity**, upgrade the runtime chart first: its CRD refuses the
  agent until then. Add `antigravity` to `cluster.runtimes` if your values set
  the list. Then [store a Gemini key](provide-run-credentials.md#use-a-gemini-key-for-antigravity),
  and read there what the CLI sends to Google.
- **Progress reports are off for every role.** Turn them on with
  [`reportProgress`](../reference/role-spec.md), and say in the role's
  instructions how often to report.
- **The limits of a Claude subscription** appear after the first run with the new
  agent image, controller and control plane. With an older one of them they are
  absent.

## Upgrading to 0.8.7

No migrations and no CRD changes. The fixes are in the agent images, which the
control plane's chart names; if you pinned `agent.images.<agent>`, or a role has
an `image` of its own, move those as well.

- **The cost of sessions drops to what they cost.** claude-code runs with more
  than one turn were charged for their earlier turns again. Runs already recorded
  keep the old cost, so a graph over the upgrade shows a step down.
- **codex runs work without a model gateway and without a repository**, their
  result is the agent's answer instead of the raw event stream, and their
  sessions go on after the first turn.

## Upgrading to 0.9.0

Migrations `0040` to `0042` run at startup. The runtime chart's `AgentRole` CRD
has two new fields, `delegation` and `canStart`. The controller and the agent
images have no changes of their own.

- **Upgrade every backend replica before you use what is new.** A replica of
  0.8.7 ignores a role's `canStart` and starts whatever an agent asks for, and it
  does not stop a cancelled tree from starting more runs.
- **Roles kept as `AgentRole` manifests**: upgrade the runtime chart before you
  put `canStart` or `delegation` in one. The older CRD drops the field without an
  error, and the role has no limit.
- **No role is limited until you set
  [`canStart`](../reference/role-spec.md#canstart).** Set it on every role that
  reads text you do not control, a reviewer of pull requests for one; `[]` lets
  it start nothing. A role that starts runs of its own kind has to list itself.
- **The token in an agent's pod reaches less over REST.** It reads its own run,
  the runs it started and the ones it waited for; of a role it gets the name and
  the description; it does not read schedules or alert receivers, retries
  nothing, and cancels only its own run and the ones it started. The rest answers
  `403` or `404`. If a role's instructions have the agent call the REST API for
  any of that, change them. Tokens you issued work as before.
- **A schedule counts the work its last run deferred.** With `Forbid` it skips
  while that work waits or runs, and with `Replace` it cancels it, so a schedule
  whose runs use `schedule_agent` may start less often than before.

## Upgrading to 0.9.1

Migration `0043` runs at startup; no CRD changes. The fixes are in the control
plane, the cluster controller and the agent images, and each works without the
others. The agent images come with the control plane's chart: if you pinned
`agent.images.<agent>`, or a role has an `image` of its own, move those as well.
The Docker host controller has no changes of its own.

- **The cluster's own retry of a failed attempt works.** The second attempt used
  to start with a revoked MCP token and end with `MCPServersUnavailable`. Expect
  runs that failed after an eviction or a lost node to recover now.
- **A failure is announced after the last attempt.** Chat replies, MCP tasks, waits
  for a result and runs waiting for this one hold until the retry has ended, and
  the run keeps its resource locks meanwhile. If the retry never starts, that takes
  at most 15 minutes.
- **A retry may start a little later.** The controller first waits for the old pod
  to go, for at most its grace period and a minute.
- **claude-code runs stopped at their timeout, or cancelled, show their cost.** They
  were recorded as $0, so spending in the analytics goes up. Runs already recorded
  are not corrected.

## Roll back

```sh
helm rollback haliphron -n haliphron
```

Check the schema first. Migrations are not reversed by a Helm rollback, and an
older backend against a newer schema is not a supported combination. If the
upgrade included a migration, restore the database alongside the rollback.

The runtime chart rolls back cleanly: it holds no schema.

## After either upgrade

```sh
curl -s https://haliphron.example.com/api/v1/clusters \
  -H "Authorization: Bearer $ADMIN_TOKEN"
```

Every cluster should be `Active` within one heartbeat interval. One that has
gone `Unreachable` and stays there has been locked out by the version range,
or cannot reach the cluster entrypoint.

Then submit one run end to end. A control plane that answers `/api/v1/runs`
and a cluster that is `Active` still tell you nothing about whether work
flows.
