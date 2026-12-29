# Changelog

All notable changes to Haliphron are recorded here. The version is the content
of `VERSION`, and it is the tag of the published images.

## Unreleased

### Added

- **codex runs can sign in to a ChatGPT workspace.** A model key can now be a Codex
  access token, the kind a member of a ChatGPT Business or Enterprise workspace
  creates for automation: type `codex_access_token`, for codex only and without a
  gateway. The run does not get the connectors of the token's owner, nor, unless
  its role installs plugins, the plugins of their account. A token that expired or
  was revoked is named in the run's failure. Needs the new control plane and the
  new codex image; an older image sends the token as an API key and fails. See
  [how to use one](docs/how-to/provide-run-credentials.md#use-a-chatgpt-workspace-instead-of-an-openai-key).

### Fixed

- **A codex run gets its role's plugins, and starts without MCP servers.** codex
  refuses to work while its home directory does not exist, and the entrypoint made
  the directory only when it wrote the MCP configuration, which is after it had
  installed the plugins. So no plugin was ever installed for codex, and a run with
  no MCP server failed at once. Needs the new codex image.

## 0.9.1 — 2026-12-29

### Fixed

- **A run between a failed attempt and the cluster's own retry is no longer taken
  for finished.** In that pause its resource locks were released, so a deferred run
  could start on what the retry was about to use. If the failed attempt had sent
  its report, the chat got a failure as the answer, MCP tasks and waits for the
  result ended, and runs waiting for this one started. All of it now waits for the
  retry, for at most fifteen minutes. The failure of the last attempt still counts
  at once, and now also ends the run's tokens at once. An attempt that hit the
  Job's own deadline is retried too and is treated the same. Needs only the control
  plane; migration `0043`.
- **A log chunk no longer fails a run whose agent has finished.** When the interval
  upload and the one after the result came at the same moment, both sent the same
  piece of log, and the entrypoint then panicked while it wrote the report. The run
  ended with exit 21 and `EntrypointPanic`, and its cost was lost. Chunks are now
  sent one at a time.
- **A retry of a run whose result is stored no longer prepares for an agent.** It
  used to clone, install plugins and check the MCP servers again, and any of them
  could fail the run, although the model was not going to be called. It now skips
  every phase from `clone` to `persist` and only delivers the report.
- **A claude-code run stopped at its timeout keeps its cost.** It was recorded with
  a cost of $0 and no tokens or turns, however long it had worked, and so was a
  cancelled one: the CLI prints what it spent only when it finishes. The entrypoint
  now reads it from the CLI's transcript. Runs already recorded are not corrected.
  This fix and the two before it need the new agent images.
- **A Job that was just created is no longer reported as `JobDisappeared`.** The
  controller looked for it in its cache, which could already hold the run's new
  status and not yet the Job. It failed a live attempt within a second of starting
  it and retried, with the first agent still working. It now asks the API server
  before it says a Job is gone, and a cancel at that moment finds the Job too.
- **A retry does not start beside the attempt it replaces.** The controller deletes
  the failed attempt's Job if it has not finished, for example one stuck in
  `ImagePullBackOff`, and waits for its pod to go, for at most the grace period plus
  a minute. A finished Job is kept. Both fixes need only the cluster controller.
- **A controller's local retry keeps its MCP token.** The backend revoked a run's
  own token on every failed attempt, including one the controller was about to
  retry. The next attempt starts with the token the lease carried, so it failed
  with `MCPServersUnavailable`. A run `Failed` with a class the controller retries
  (`infra`, `git`) now keeps the token for fifteen minutes after it failed, as it
  already does its git tokens. An operator's retry revokes the old token at once.
  Needs only the control plane.

## 0.9.0 — 2026-12-27

### Added

- **Cancel a run and everything it started.** `cancel` stops one run: its
  children go on, and the work it deferred still starts. The new
  `POST /runs/{id}/cancel-tree`, the MCP tool `cancel_run_tree` and **Cancel
  tree** on the run page stop the run, every run below it and every deferred run
  they left waiting. It works after the run itself has ended, which is the usual
  case for a classificator. None of those runs can start another one afterwards,
  a child being started at that moment included. `GET /runs/{id}/tree` shows what
  would be stopped. An agent may cancel only its own run and those below it.
  Needs only the control plane; adds migration 0040.
- **A run can wait for the runs it started without holding a pod.**
  `schedule_agent` takes `wait_for_runs`: the agent starts others, writes down
  what is left and ends, and a new run starts when they are all done, work they
  deferred themselves included. Until now an agent had to wait in its pod, on its
  own timeout and in a slot its children may have needed. The new run may read the
  results of the runs it waited for. If the wait takes longer than
  `give_up_after_seconds`, it starts with what is done. Every read of a run now has
  `continued_by`, so that `Succeeded` is not taken for the end of the work. See
  [Waiting for child runs](docs/explanation/waiting-for-child-runs.md). Needs only
  the control plane; adds migration 0041.
- **A role can say which roles its agent may start.** With `canStart: ["reviewer"]`
  the role's runs start others only under `reviewer`, and with `[]` they start none.
  Until now an agent that a prompt injection in a repository took over could start
  the role that holds production secrets, unless the token behind it was limited to
  roles. A role without the field passes on the limit of the run that started it, so
  it is no way round. `list_roles` offers an agent only what it may start. Existing
  roles have no limit until you set one. Upgrade every backend replica before you set
  it, and the runtime chart's CRD first for a role kept as an `AgentRole` manifest: an
  older one drops the field. Adds migration 0042. See
  [`canStart`](docs/reference/role-spec.md#canstart).
- **A role can tell its agent that it may start other agents.** With the new
  `delegation` field on, a short text goes in front of the role's `systemPrompt`:
  choose a role by its description with `list_roles`, start it with `run_agent`,
  read the result with `get_run_result`. When to do it is still for the role's
  own prompt. It is off for every role, existing ones included, and grants
  nothing: the tools are offered to every run as before. Needs the control plane
  with `mcpEndpoint` set, and the runtime chart's CRD for a role kept as an
  `AgentRole` manifest.
- `schedule_agent` takes `base_branch`, for an agent that pushed its work and wants
  it continued from there.

### Changed

- **A schedule counts work its last run deferred as that run.** With `Forbid` it
  skips while such work waits or runs, and `Replace` cancels it. Until now the
  schedule saw only that its run had ended, and started a second copy beside it.
- Work a run deferred and that has not started counts against its limit on children
  when it starts another one. Until now it could start its last child in that place,
  and the deferred work was then refused when it was due.

### Fixed

- **An agent reads only its own runs over REST.** The token in an agent's pod could
  read every run its role limit allowed through `GET /runs`, with results, logs and
  inputs, and the prompts of every deferred run. It now reads what it reads over
  MCP: its own run, the runs it started and the ones it waited for. Tokens an
  operator issues work as before. Needs only the control plane.
- **An agent does not read the platform's configuration over REST.** The token in an
  agent's pod could read the whole spec of every role its limit allowed, system
  prompts and `env` values included, and the prompts of schedules and alert
  receivers. MCP never showed it those. `GET /roles` now gives it names and
  descriptions, and the rest answers `403`. Tokens an operator issues work as
  before. Needs only the control plane.
- **Deferred work keeps its run's branch, agent and model.** `schedule_agent` started
  the new run on `main`, with the role's agent and model, even when the run it
  continues was started with others. Needs only the control plane.
- **An agent cannot cancel a stranger's run over REST.** The token in an agent's
  pod opens the REST API too, and `POST /runs/{id}/cancel` did not check whose run
  it was, as `cancel_run` over MCP does. It now takes the agent's own run and the
  runs it started, and answers `403` for any other. Needs only the control plane.
- **An agent cannot retry a run.** `POST /runs/{id}/retry` accepted an agent's own
  token for any run, a stranger's or one cancelled with its tree included. A retry
  is not a new child, so the limit on children did not count it. It now answers
  `403` to every per-run token. Tokens an operator issues work as before. Needs
  only the control plane.

## 0.8.7 — 2026-12-25

### Fixed

- **A session costs what it cost.** When it resumes a conversation, claude-code
  reports the cost of the whole conversation so far, and the agent image added
  that up as the price of each turn: three turns of a dollar came to 6 instead of
  3. Each turn is now charged for what it added, and so is the run. The same goes
  for codex's tokens. Runs of one turn were right and do not change. Needs only
  the agent images. Runs already recorded, and what they added to
  `haliphron_agent_cost_usd_total`, keep the old numbers.
- **codex's answer is read, and its sessions go on.** The agent image did not
  know the events the codex CLI prints. A run's result was the raw event stream
  instead of the answer, and a session ended `SessionLost` after its first turn.
  The result is now codex's last message, and a session resumes the CLI's thread.
  Needs only the codex image.
- **codex runs without a model gateway, and without a repository.** The key was
  given only as `OPENAI_API_KEY`, which `codex exec` does not sign in with; it now
  has `CODEX_API_KEY` too when there is no gateway. A run with no repository was
  refused by the CLI ("Not inside a trusted directory") unless the role bypassed
  permissions. Needs only the codex image.

## 0.8.6 — 2026-12-24

### Added

- **Progress of a run that is still working.** A run can say what it is doing
  with the new MCP tool `report_progress`, one short line. A run from chat shows
  it in the thread, in one post that is edited as the work moves on. Every run
  has it as `progress` in `get_run_result`, `get_messages`, `list_runs` and the
  REST API. It is off for every role, existing ones included: a role turns it on
  with `reportProgress`, and says in its instructions how often to report. The
  secrets a run was given are masked in the line before it is stored. Needs the
  control plane, and the runtime chart's CRD for a role kept as an `AgentRole`
  manifest; adds migration 0037.
- **How much of a Claude subscription is left.** A claude-code run with a
  subscription key now passes on how much of the five-hour and weekly allowance is
  used, when each window resets and when it saw that. The control plane keeps the
  last reading of each model key, in the new MCP tool `get_usage_limits` (for
  operators' tokens) and as `limits` in `GET /api/v1/model-credentials`, and 90
  days of readings, in `GET /api/v1/model-credentials/{name}/limits`. The numbers
  are as old as the last run with the key. To read them the agent image runs the
  CLI with `--output-format stream-json --verbose` for these keys only; the run log
  still holds only the result. Needs the agent image, the controller with its CRD,
  and the control plane; adds migration 0038.
- **Google Antigravity as a fourth agent**, `antigravity`, through its CLI `agy`.
  A role's permissions, MCP servers, marketplace plugins and sessions work as for
  the other agents. It signs in with a Gemini API key. It reports tokens and no
  cost, plugin hooks are left out, and MCP servers of the `sse` transport are
  refused. Google may collect what the CLI is given: see "Use a Gemini key for
  antigravity" in the how-to guides. Needs the control plane, the runtime chart
  (its CRD lists the agents) and the agent's image; adds migration 0039.

### Changed

- **Breaking: each agent has an image of its own.**
  `javdet/haliphron-agent-claude-code`, `-codex`, `-opencode` and `-antigravity`
  replace `javdet/haliphron-agent`, so a node pulls one CLI and not all of them.
  The value `agent.image` becomes `agent.images.<agent>`, the variable
  `HALIPHRON_AGENT_IMAGE` becomes `HALIPHRON_AGENT_IMAGE_<AGENT>`, and
  `install.sh --with-control-plane` takes `--agent-image <agent>=<image>`. The old
  forms are refused with a message, and `helm upgrade --reuse-values` carries the
  old value over: see "Upgrading to 0.8.6".
- An agent image refuses a run of another agent before it clones, with exit 30
  `WrongAgentImage`. An agent the installation has no image for is refused with
  `422`.

## 0.8.5 — 2026-12-23

### Changed

- **The values of a role's `env` are no longer masked in run logs**; the values
  of its `secretEnv` still are. The `env` values are readable in the role and the
  pod anyway, and masking them blanked ordinary words, such as an environment's
  name, wherever a log had them. If a role keeps a credential in `env`, move it to
  `secretEnv` before you update the agent image. Needs only the agent image.

### Fixed

- A run no longer fails with `MCPServersUnavailable` (exit 30) when an MCP server
  that is connected has the same name as a masked value, for example a server
  `haliphron` in a role with `PUB_ENVIRONMENT=haliphron`. The check read the
  output after masking, for claude-code and opencode alike. Needs only the agent
  image.

## 0.8.4 — 2026-12-21

### Added

- **Roles as manifests.** An `AgentRole` object in the controller's namespace
  describes a role, so that a change of a role can be a reviewed pull request.
  Off until the runtime chart has `roleManifests.enabled` and an admin names the
  cluster as the role source (`PATCH /api/v1/clusters/{id}`, or Clusters in the
  UI); one cluster at most. A role saved through the API wins, and its manifest is
  rewritten to match. Deleting a manifest deletes its role, unless it is annotated
  `haliphron.io/deletion-policy: orphan`. See "Manage roles through pull requests"
  in the how-to guides.
- Saving and deleting a role is audited (`role.saved`, `role.deleted`). Before,
  an admin's changes left no record.
- **A list of allowed repositories.** An admin may limit the repositories runs
  can name to listed owners, groups and repositories (Settings → Allowed
  repositories, or `PUT /api/v1/repository-policy`). Off by default. With it on,
  a run, schedule or alert receiver naming another repository is refused with
  `422`, a queued or retried run that names one fails at its lease with
  `RepositoryNotAllowed`, and a GitHub App token is refreshed only for listed
  repositories. Runs must then name repositories by `https://` URL. It does not
  narrow a stored git token. See "Restrict runs to allowed repositories" in the
  how-to guides.

### Changed

- **Breaking: only `admin` changes a role.** The `roles:write` scope is removed.
  Tokens that had it keep `roles:read`. It let its holder choose the plugins,
  the image and the MCP servers that run with the role's secrets.
- **Breaking: a repository does not choose plugins unless the role says so.**
  `plugins.trustRepositorySources` defaults to `false`. Whoever starts a run names
  the repository, so the old default let any `runs:write` token pick the code that
  runs beside the agent. For opencode runs this also covers the repository's
  `opencode.json`, `.opencode/` and `AGENTS.md`. The control plane sends the
  decision with every lease, so older agent images follow it.

## 0.8.3 — 2026-12-18

### Fixed

- **A controller's local retry clones with a live token.** While a failed attempt
  waits for its retry, the controller reports it `Failed`, and the revocation pass
  took the run for over and revoked its GitHub App token. The next attempt runs
  under the same epoch with the token the lease carried, so its clone failed with
  "Invalid username or token" — an evicted session, for one, ended `SessionLost`
  on a failed clone instead of rerunning. A run `Failed` with a class the
  controller retries (`infra`, `git`) now keeps its tokens for fifteen minutes
  after it failed, longer than any pause before a retry.

## 0.8.2 — 2026-12-17

### Added

- **Token scopes for reading and editing roles: `roles:read` and `roles:write`.**
  A token minted with them (`POST /api/v1/tokens`, or Settings → API tokens)
  reads, or reads and edits, the roles of its `allowed_roles`, every role
  without a limit, without being `admin`. Over MCP the holder is offered
  `get_role`, and `put_role` with `roles:write`; over REST, `GET` and `PUT
  /api/v1/roles/{name}`. `roles:write` edits an existing role only: creating
  and deleting roles and `inspect_marketplace` stay `admin`'s, and `secretEnv`
  and `modelCredential` must come back unchanged, so an editor cannot hand a
  run a managed secret or a model key. An edit is fenced on the spec it was
  checked against (`409 role_changed` when someone saved the role in between)
  and audited as `role.edited`. `runs:read` still reads roles, as before; a
  token with `roles:read` alone reads roles and does not reach runs.

### Changed

- **Haliphron is licensed under the Apache License 2.0.** `LICENSE` and
  `NOTICE` are added, and the backend, controller and Docker host images are
  labelled `Apache-2.0` instead of `Proprietary`.

## 0.8.1 — 2026-12-16

### Added

- **Git tokens minted per run by a GitHub App.** With a GitHub App configured
  (Secrets → Git token → GitHub App, `PUT /api/v1/git-credential/github-app`,
  or `HALIPHRON_GITHUB_APP_*` / the chart's `githubApp.*` to keep its key out of
  the database), a run on its host no longer gets the stored token: the backend
  mints one per owner, for the run's repositories of that owner only, with
  `contents: write`, `pull_requests: write` and `metadata` (and `workflows`
  only when `allow_workflows` is set), for an hour. The pod asks its controller for the
  next token fifteen minutes before each expires, for as long as the run lives —
  a session's idle hours included — and the backend revokes every token when the
  run ends or its lease moves to another epoch. The agent gets it through the
  run's credential helper and `gh`/`glab` wrappers that read the token of the
  hour. A working repository whose owner has not
  installed the App fails its run at lease with `GitCredentialUnavailable`,
  naming the owner; there is no fallback to the stored token. GitLab and hosts
  without an App keep working with stored tokens as before. Migration `0032`
  adds `run_git_tokens`; the Cluster API gains `POST
  /leases/{id}/git-credential` and the problem codes `GitScopeUnknown` and
  `GitCredentialUnavailable`; the agent runtime gains `GET /git-credential` on
  the callback port and `host/owner` keys with `expiresAt` in
  `git-tokens.json`. Every mint and revocation is in the audit log
  (`git_token.minted`, `git_token.revoked`), values excluded. A controller or
  image older than this release keeps working, with the hour the lease's token
  gives it.

### Removed

- **The entrypoint no longer commits, pushes or opens a pull request.** A run
  clones its repositories on their base branches and hands them to the agent;
  a branch, its name, a commit, a push and a pull request or merge request are
  the agent's own decisions, made with the run's git credential. Ask for them
  in the prompt or in the role's `systemPrompt`. Gone with it: the `commit`,
  `push` and `pr` phases (the entrypoint has eighteen), the backend-generated
  run branch, `spec.repo.targetBranch` and `spec.repo.createPR`,
  `HALIPHRON_TARGET_BRANCH` and `HALIPHRON_CREATE_PR`, the completion report's
  `repo` and `extraRepos` (`RepoResult`, `ExtraRepoResult`, `prAction`), the
  AgentRun's `status.prURL` and its `PR` print column, and the system prompt's
  instruction about the branch. REST and MCP refuse `target_branch` and
  `create_pr` in a run request or a schedule's or alert receiver's template
  (`422 invalid_request` naming the field); a run object no longer has
  `target_branch`, `pr_url`, `pr_number` or `commit_sha`, and an entry of
  `repos` is `{url, path, base_branch}`; `run_agent` no longer takes
  `target_branch`, and `get_run_result` no longer prints pull request lines. The
  UI loses the pull request checkbox, the target branch field and the PR
  columns. Migration `0033` drops `runs.target_branch`, `pr_url`, `pr_number`,
  `pr_action`, `commit_sha`, `pushed` and `extra_repo_results`,
  `run_analytics.pr_url` and `pushed`, and the `pr_action` domain; removes
  `commit`, `push` and `pr` from `runtime_phase` and from every stored
  checkpoint; and strips `target_branch` and `create_pr` from stored schedule,
  deferred-run and alert-receiver templates. The pull request links recorded so
  far are not kept.

  **Upgrade the agent image together with the controllers.** The runtime
  contract stays at major 1, but an image older than this release refuses a
  run with a repository from a controller of this release
  (`MissingConfiguration`: `HALIPHRON_TARGET_BRANCH` is no longer set), and an
  image of this release run by an older controller ignores the variables it no
  longer reads and opens no pull request.

### Changed

- **The agent holds the run's git token, whichever kind it is.** Every run with
  a repository and a token gives the agent its git credential, through the
  credential helper and the `gh`/`glab` wrappers — never as a variable and never
  in `.git/config`. With a GitHub App that is a token for the run's repositories
  for an hour; otherwise it is **the token the operator stored, as wide and as
  long-lived as it was made**. The agent runs commands the model decides on, in
  a repository that may carry a prompt injection, so a stored token is a token
  it can be talked into leaking: store a fine-grained token limited to the
  repositories runs work in, with the least permissions and an expiry, and on
  GitHub prefer an App ([how to give runs a git
  token](docs/how-to/provide-run-credentials.md#the-agent-holds-the-git-token)).
  Per-run GitLab tokens are planned. With an App, a run with a repository is
  always minted `pull_requests: write`, since opening one is the agent's call.
- **A repository on a forge Haliphron does not recognise now runs.** Its
  provider is `none`; it is cloned with the token stored for its host, and the
  image no longer refuses it for having nothing to open a pull request with.
- **Exit 20 (`git`) now means a clone failed.** A push or a pull request the
  forge refuses is the agent's command failing, seen in its result or its exit
  code, not a phase of the run.
- **A lease whose git token cannot be minted no longer fails the whole batch.**
  A forge outage leaves that run to its ack deadline and leases the rest; a
  refusal no repeat changes fails the run with its reason (`run.lease_failed`
  in the audit log).

## 0.8.0 — 2026-12-15

### Added

- **Agent sessions.** A role with a `session` block keeps the agent's pod after
  its answer, and a person continues the conversation over REST
  (`POST/GET /api/v1/runs/{id}/messages`, `POST /api/v1/runs/{id}/session/close`)
  or MCP (`send_message`, `get_messages`, `close_session`). Each later turn
  resumes the agent CLI's own conversation in the same working tree; every turn
  is persisted, committed and pushed before the next, and the pull request opens
  after the first push. The session ends after `idleTimeoutSeconds` without a
  message (15 minutes by default), at `maxLifetimeSeconds` (2 hours), at
  `maxTurns` (20), when the agent says it is done, or when closed; the run is
  then `Succeeded` with the end as its reason. The agent may end its turn with
  questions for the person. A request may only narrow a role's session or turn
  it off; only a run started over REST, the UI or MCP keeps one; a run's own
  token cannot write to a session; `HALIPHRON_SESSION_MAX_OPEN` (10) bounds how
  many are open. Messages reach the pod by pull through its controller, whose
  ingress stays closed. Migration `0031` adds `run_messages`; the Cluster API
  gains the `sessions` feature, the `messages` and `closeSession` commands,
  `GET /leases/{id}/messages` and `POST /ingest/turns`; the AgentRun CRD gains
  `spec.session` and `status.session`. Upgrade the runtime chart before a role
  enables a session: a run with one waits in Queued for a controller that
  declares the feature.

- **Audit log retention.** The audit log is partitioned by month (migration
  `0030`), and `backend.auditRetention` (`HALIPHRON_AUDIT_RETENTION`) drops the
  months wholly older than it, which gives their disk space back; a record is
  kept between the retention and one month more, and every drop is itself
  recorded as `audit_log.partition_dropped` with the number of records it
  removed. Empty keeps every record, as before; a set value is at least `30d`.
  The migration copies nothing: the existing table becomes the first partition
  in place. Two gauges, `haliphron_audit_log_partitions` and
  `haliphron_audit_log_bytes`.
- **A warning in the install notes** when `backend.runRetention` is not set,
  since every finished run is then kept for ever.

### Changed

- **Retention ages accept days and refuse what they cannot read.**
  `HALIPHRON_RUN_RETENTION` and `HALIPHRON_AUDIT_RETENTION` take a Go duration
  (`2160h`) or a number of days (`90d`). A value that is neither now stops the
  backend at startup; before, `HALIPHRON_RUN_RETENTION=90d` was read as unset
  and kept every run. An installation that set it that way starts deleting runs
  older than the age it wrote.

## 0.7.6 — 2026-12-11

### Added

- **Requests below limits for the agent pod.** A role's `resources` take
  `requests {cpu, memory, ephemeralStorage}` beside the limits, and the role
  form has a **Resources** section for both. A resource whose request is not
  stated is still requested at its limit, so a role that sets none keeps the
  Guaranteed QoS class it had; a lower request packs more runs on a node, at
  the price that the kubelet may evict a run using more memory than it
  requested. A request above its limit is refused at dispatch with
  `InvalidSpec`. The AgentRun CRD gains `spec.runtime.resources.requests`,
  and a controller older than this release drops the field, so its runs are
  requested at their limits as before: upgrade the runtime chart to get the
  requests. A Docker host ignores them.

### Changed

- **Newer agent CLIs in the agent image.** Claude Code 2.1.332 (was 2.1.274),
  Codex 0.177.1 (was 0.154.0) and OpenCode `@opencode/cli` 2.5.1 (was 2.3.0).

## 0.7.5 — 2026-12-11

### Added

- **A Telegram bot.** A mention of the bot in a Telegram group — best one with
  **Topics** turned on, where each topic is a thread — becomes a run, and the
  answer is posted in the same topic; in a group without topics a chain of
  replies is the thread, and a reply to the bot needs no mention. Configure it
  under **Integrations → Telegram** or with the chart's `telegram` values. Anyone
  on Telegram can message a bot, so it acts only in the chats listed in
  **Allowed chats** and cannot be enabled without them. Telegram lets a bot
  neither read history nor share its updates between consumers, so one API
  replica polls Telegram while the others stand by, and the backend keeps what
  the bot is shown in the allowed chats for 14 days to read threads from
  (migration `0029`). See `docs/how-to/connect-a-telegram-bot.md`.
- **`allowed_chats` on every chat integration.** Empty, the default, keeps
  Mattermost and Slack answering in every channel the bot is in.
- **Schedules over MCP.** An operator's own agent can now set up recurring
  work without the UI: `list_schedules`, `put_schedule` (create, or replace by
  name), `delete_schedule` and `run_schedule` (run now) are the REST schedule
  endpoints as MCP tools, with the same scopes, validation and role limits. An
  agent that Haliphron started is never offered them. See
  `docs/reference/mcp-tools.md#schedules`.
- **A marketplace pinned to a commit.** A role's marketplace `ref` may now be
  a full commit SHA as well as a branch or a tag. The pod fetches exactly that
  commit and checks it before registering the catalogue, so a moved branch or
  tag can no longer change what a role installs. A short SHA is not a pin. See
  `docs/reference/role-spec.md`.

## 0.7.4 — 2026-12-10

### Added

- **Tokens limited to roles.** A token without `admin` can be limited to a list
  of roles (`allowed_roles` on `POST /api/v1/tokens`, or **Settings → API
  tokens** in the UI). The team holding it sees, starts, cancels and schedules
  only runs of those roles, sees only those roles in the lists and statistics,
  and never sees a run without a role. Runs started with such a token keep the
  limit, and so do the agents' own MCP tokens and their children: an agent
  cannot reach a role its team cannot. `PATCH /api/v1/tokens/{id}` changes the
  list without reissuing the token, and `GET /api/v1/token` describes the
  caller's own token. Existing tokens keep reaching every role (migration
  `0028`).
- **Claude Code settings from a role's `env`.** A `CLAUDE_CODE_*` variable, such
  as `CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS`, now reaches the claude-code agent;
  before, it stopped at the container and no message said so. Names that choose a
  credential, a provider or an endpoint are still not passed. Only the agent image
  has to be updated. The role form warns about a variable the agent will not see.
- **The sender's name and email in a chat prompt.** The chat header now carries
  `sender_name` and `sender_email` after `sender`, read from the sender's
  Mattermost account or Slack profile, so an agent can find the same person in an
  issue tracker or a git host. Both lines are always there and empty when unknown.
  A child run gets them too (migration `0027`). On Slack the email needs the new
  `users:read.email` scope and a reinstall of the app; on Mattermost the server's
  **Show Full Name** and **Show Email Address** settings decide what the bot sees.

### Fixed

- **A Mattermost sender is named by username.** `sender` was taken from the post
  event's `sender_name`, which the server renders by its teammate name display
  setting and is often a full name or nickname. It is now the account's username,
  and so is the run's `created_by`.

## 0.7.3 — 2026-12-03

### Fixed

- **A run's turn count covers every attempt.** It was the last attempt's alone,
  while tokens and cost were summed.
- **Claude Code's version is reported.** The entrypoint asked for it by a command
  that does not exist (`claude-code`, not `claude`), so it was always empty.

### Added

- **Run analytics.** The cost, tokens, turns, duration and status of every run
  are kept for 180 days, even after the run is deleted by retention (migration
  `0026`). A run deleted by hand takes its analytics with it. Retention and a size
  limit (20 GiB) are under **Settings → Analytics**; **Statistics** shows the sums
  per role, and `GET /stats/roles` returns them.
- **Prometheus counters per role.** `haliphron_agent_attempts_total`,
  `_tokens_total`, `_cost_usd_total`, `_turns_total` and
  `haliphron_agent_duration_seconds`. The chart gains an optional Grafana
  dashboard (`metrics.dashboard`) and two alerts (`metrics.prometheusRule`).
- **Several model keys.** An installation can hold several named model keys,
  each listing the agents it works with (a Claude subscription token:
  claude-code only), and each agent has at most one default key. A role may
  pick another key for its agent with `modelCredential`; a run cannot pick one
  itself. The key is chosen when the run is accepted and saved on the run
  (migration `0025`), so editing a role does not change the key of a waiting
  run. A key cannot be deleted while it is a default, a role uses it, or an
  unfinished run was accepted with it. The single key of an older installation
  becomes the key `default`, for every agent (claude-code alone if it is a
  subscription token). New REST calls under
  `/model-credentials`, `/model-credential-defaults` and
  `/stats/model-credentials`; the old `/model-credential` calls still work on
  the default agent's default key. The UI gets a **Model keys** card, a key
  picker in the role form, the key on the run page and spend per key in
  **Statistics**.

- **Agent environments.** A role's `environments` (`["go-1.24",
  "terraform-1.9"]`) names prepared toolchains that every run under it mounts
  read-only at `/opt/env/<name>`, each `bin` appended to the end of the agent's
  PATH — after the image's own tools, and never on the PATH of the git and forge
  commands the entrypoint runs itself. In the role form: **Environments**.
  - **The cluster says what a name is.** The runtime chart's
    `agents.environments.items` lists each as a PVC in the agent namespace
    (`ReadOnlyMany`/`ReadWriteMany` on more than one node) or, with
    `agents.environments.imageVolumes: true`, an OCI image mounted as a
    Kubernetes image volume. Only listed names are ever mounted. The controller
    needs `get` on `persistentvolumeclaims`, which the chart's RBAC now grants.
  - **Placement.** The controller reports the environments it can mount now —
    a claim once it is `Bound` — in every heartbeat (`ClusterFacts.environments`;
    `[]` means none, absent means unchanged), migration `0024` keeps them in
    `clusters.environments`, and a run is placed only on a cluster that has
    every one; until then it waits in `Queued`. A lease poll must also declare
    the new `environments` feature. The Clusters page, `GET /clusters` and MCP
    `list_clusters` show each cluster's list.
  - **Refusals, not broken runs.** A controller refuses a lease whose
    environment is not in its catalogue, whose claim is missing, unbound or
    being deleted, or whose image volume the API server dropped from the
    dry-run Job; the run goes elsewhere. In the pod, an environment that is not
    mounted or is empty fails `validate` with exit 30, `EnvironmentMissing`,
    before the model is called.
  - **Contract.** `spec.runtime.environments` (`[{name}]`, at most 8) in the
    Cluster API and the CRD; `HALIPHRON_ENVIRONMENTS` in the runtime contract. A
    Docker host does not mount environments and refuses such a lease.

## 0.7.2 — 2026-11-18

### Added

- **opencode, the third runtime.** `agent: opencode` on a run, a role or a
  schedule starts OpenCode 2.x (`@opencode/cli` 2.3.0,
  pinned in the agent image) headless, as `opencode run --standalone --format
  json`, with the prompt on stdin.
  - **Model and key.** The run's `provider/model` is passed as written — it is
    how opencode picks the provider — and the stored key reaches it in one
    variable, `HALIPHRON_LLM_API_KEY`. Behind a gateway (`base_url`) it is a
    provider of its own speaking chat completions at the root plus `/v1`. A
    Claude subscription token is refused, as for codex.
  - **Permissions.** opencode has no permission flags, so the permission mode
    and the tool policy, written in claude-code's names, are translated into its
    ordered rules and delivered in `OPENCODE_CONFIG_CONTENT`, above anything a
    repository's `opencode.json` says. The rules decide as claude-code under
    `-p` would; the equivalence is a test. The table is section 8 of the agent
    runtime contract.
  - **Plugins from marketplaces.** opencode has no marketplaces. A role's
    `plugin@marketplace` entries reach it by import: the pod clones the
    catalogue as before and copies each plugin's skills, agents (as subagents),
    commands and MCP servers to where opencode looks. Hooks are not carried
    over. `plugins.opencode` is a new list of opencode's own packages (npm or
    `github:`), installed with `opencode plugin add`; the other runtimes ignore
    it. In the role form: **Plugins → OpenCode packages**.
  - **Repository trust.** `trustRepositorySources: false` also keeps an opencode
    run from loading the repository's `opencode.json` and `.opencode/`.
  - **Contract.** `AgentType` gains `opencode` in the Cluster API, the CRD and
    the runtime API; migration `0022` widens the `agent_type` domain. The
    runtime chart's `cluster.runtimes` lists it by default; a controller whose
    values pin the list needs it added. `OPENCODE_` joins the environment
    prefixes a role may not set.
- **Several repositories on one run.** `repos` on `POST /runs`, on schedule and
  alert receiver templates, and on MCP `run_agent` — a list of `{url,
  base_branch, name, depth}` in place of `repo` and `base_branch`. The first is
  the working repository in `/workspace`, as `repo` always was; the others are
  cloned beside it under `/repos/<name>` (default: the URL's last segment,
  depth 1) by a new `clone-extra` phase, on the same run branch. Every
  repository the agent changes is committed, pushed and gets its own pull
  request; the extras' pull requests are opened first and the working
  repository's lists them. A refused push in one repository does not stop the
  others, and the run fails with exit 30 only if every refusal was permanent.
  - **Limit.** How many repositories a run may name (the working one included)
    is set only on the UI's **Settings → Run limits**, default 10, at most 32:
    `GET/PUT /run-limits`, table `run_limits`. A request over it is a 422 that
    names the limit.
  - **Results.** `GET /runs/{id}` gains `repos`, each with its branch, commit and
    pull request; `get_run_result` names every pull request. The run list shows
    "+N". Stored in `runs.extra_repo_results`, merged across attempts so a later
    attempt never erases an earlier pull request.
  - **Credentials.** A token is minted per host the run clones from and travels
    as `git-tokens.json` beside `git-token`; the pod's credential helper answers
    only the hosts of the run's own repositories. A repository URL carrying
    credentials is refused at admission.
  - **Compatibility.** A run with extra repositories is leased only to a
    controller that declares the `extraRepos` feature on its lease poll; on a
    cluster whose controller is older it waits in Queued until that controller
    is upgraded. Upgrade the runtime chart before using `repos`. A role pinned
    to an older agent image ignores `HALIPHRON_EXTRA_REPOS` and works in the
    working repository only — pin a release with this change. Migration `0023`;
    the agent image creates `/repos`.
  - **Pipeline.** After the agent has run, a failed phase no longer stops the
    git phases after it; with one repository nothing changes, since those
    phases skip when there is nothing to push.

## 0.7.1 — 2026-11-17

### Added

- **Files attached in chat reach the agent.** A screenshot, a log or a PDF
  attached to a message addressed to the bot in Mattermost or Slack — or to a
  post earlier in the thread that the prompt quotes — is downloaded by the
  backend with the bot's credential, stored under the run's prefix and fetched
  by the controller before it acknowledges the lease. The agent finds it under
  `/workspace/.haliphron/inputs/`, and the prompt lists each file after the
  request. The pod never holds a chat credential.
  - **What is delivered.** PNG, JPEG, GIF, WebP, PDF and text, decided by
    sniffing the bytes, never by the name. At most 10 files, 10 MiB each and
    25 MiB per run by default (`HALIPHRON_INPUT_MAX_*`, chart
    `agent.inputs.*`). A file over a cap, of another type, or that could not
    be downloaded is named in the prompt as not available, with the reason,
    so the agent says it cannot see it instead of guessing.
  - **A mention with only a file** is now a request: the file is what to look
    at.
  - **Contract.** A new runtime phase `inputs` after `clone` (twenty phases
    now; a failure is exit 21, infra, retried), `Lease.inputs`,
    `GET /leases/{runID}/inputs/{file}` on the Cluster API, `GET /inputs` on
    the pod callback, and the per-run Secret key `inputs.json`. The init
    container the runtime contract reserved for inputs is struck. Migration
    `0020` adds `run_inputs` and an upload ledger the reaper uses to delete
    files of admissions that never inserted their run.
  - **UI and API.** The run page lists the attached files with a download;
    `GET /api/v1/runs/{id}/inputs` and `/inputs/{file}`. Files are served as
    attachments, never rendered in the UI's origin.
  - **Slack** needs the `files:read` scope; an installation without it gets
    the files named as not available.

- **Alertmanager webhooks.** An alert receiver turns each Prometheus
  Alertmanager notification into a run under a role the operator chose, with
  the notification's firing alerts appended to the operator's instruction as
  delimited data. The receiver is managed under **Alerts** in the UI or at
  `/api/v1/alert-receivers` with an `admin` token. See
  [Route Alertmanager alerts to agents](docs/how-to/route-alertmanager-alerts.md).
  - **Throttling.** An alert that started a run is ignored for the receiver's
    window, one hour by default, at most a week, `0` for never. The alert is
    identified by its Alertmanager fingerprint. A group that gains an alert
    runs again for the new alert only. The claim is made inside the run's
    insert, so concurrent deliveries from several replicas and Alertmanager's
    HA peers start one run per alert per window.
  - **Credential.** Each receiver has its own `hla_…` credential, presented by
    Alertmanager as a bearer token. It is shown once at create and rotate, and
    only its digest is stored. It starts runs on that receiver's template and
    nothing else.
  - **Answers.** Every handled notification is a `200` with its outcome:
    `submitted`, `throttled`, `resolved` or `refused`. A notification that
    admission refuses is recorded on the receiver, not retried. A store
    failure is a `503`, which Alertmanager retries.
  - **History.** The receiver's page shows its deliveries of the last 14 days,
    the alerts suppressed now (each can be cleared), and its runs. New metrics:
    `haliphron_alert_receivers`, `haliphron_alert_suppressions` and
    `haliphron_alert_deliveries_24h`.
  - **Migration 0019** adds `alert_receivers`, `alert_fingerprints`,
    `alert_deliveries` and `runs.alert_receiver_id`, and adds `alertmanager`
    to `created_via`.

- **Alert answers in the alert's chat thread.** An alert receiver can name
  one Mattermost or Slack channel (`chat_reply`). When its run ends, the
  backend posts the agent's answer in the thread of the channel post that
  announced the same alerts, so on-call staff see it under the alert they are
  already looking at. The agent gets no chat access: the backend finds the post
  and replies, as it does for a chat-started run.
  - **Required in Alertmanager.** The chat notification must print the
    alerts' fingerprints, for example
    `footer: 'fp:{{ range .Alerts.Firing }} {{ .Fingerprint }}{{ end }}'` in
    its `slack_configs`. A root post by automation that holds one of the run's
    fingerprints is the alert's post; the one nearest the run's admission wins.
  - **Search window.** The post is looked for every 15 seconds, among posts
    from 5 minutes before admission, for 10 minutes. When it is found, the bot
    reacts with :eyes: at once. When it is not, the answer is posted as a new
    post in the channel, headed by the alert names, and becomes the thread.
    Runs the agent starts answer in the same thread.
  - **Saving.** The channel is checked when it is set or changed: the
    integration must be enabled, the channel must exist, and the bot must be a
    member. A notification admitted while the integration is switched off
    owes no reply, and the receiver's page warns about it.
  - **Mattermost.** A post with message attachments, such as an incoming
    webhook's, is no longer treated as a system post, and its attachment text
    is read with the message. A thread rooted in an alert post is now quoted
    with the alert's text when the bot is mentioned in it.
  - **Metric.** `haliphron_chat_alert_threads_24h{platform,outcome}`, with
    `found`, `not_found` and `searching`. A rising `not_found` means the chat
    notification does not print the fingerprints.
  - **Migration 0021** adds the receiver's channel columns and lets a
    `chat_triggers` row wait for its thread.

- **Run notes.** A run can write down what it learned, and the runs it starts
  can read it instead of learning it again. There are four MCP tools for a
  run's own token: `put_note`, `get_note`, `list_notes` and `delete_note`.
  - **Scope.** A run reads its own notes and its ancestors', and the nearest
    level wins a key. It never reads its children's notes or a sibling's.
    Reads are live.
  - **Trust.** Every value comes back with the run that wrote it, inside a
    block that labels it as unverified data, and it is never logged.
  - **Limits.** A note is at most 16 KiB, and a run holds at most 64 notes and
    256 KiB.
  - **Retention.** Notes stay visible for `HALIPHRON_NOTE_RETENTION`
    (`backend.noteRetention` in the chart; 7 days by default, 2 to 30) from
    their run's admission, and are deleted with their run.
  - **Storage.** Notes are kept in one partition per day. A partition is
    dropped whole once all of its notes have expired, which returns the disk
    space. Expired rows are not deleted one by one, so the table does not
    stay at its peak size. New metrics: `haliphron_note_partitions`,
    `haliphron_note_bytes` and `haliphron_notes`.
  - **Migration 0018** adds `run_notes` and `runs.lineage`. `lineage` records a
    run's ancestors at admission and is not backfilled: a child of a run
    admitted before the upgrade sees its parent's notes but not those of runs
    further up.

## 0.7.0 — 2026-11-13

### Added

- **A chat thread keeps listening for a while.** Once the bot has been asked
  in a thread, in Mattermost or Slack, the person talking to it can go on
  there without mentioning it, for 240 minutes after the last message the bot
  acted on or answered. Each message extends the window, and when it passes in
  silence the bot needs a mention again. This works only while that person is
  the thread's only human. Once anyone else posts in the thread, every message
  needs a mention, and so does a message that names someone else. Every such
  message is a run of its own. The window is `thread_window_minutes` on the
  integration (UI, REST, `HALIPHRON_*_THREAD_WINDOW_MINUTES`,
  `*.threadWindowMinutes` in the chart), and `0` switches the behaviour off.
  Mattermost needs the WebSocket transport. Slack needs the
  `message.channels`, `message.groups` and `message.mpim` events added to the
  app's manifest; without them it keeps answering mentions only. Migration
  0016 adds the column and an index on `chat_triggers`.
- **The backend records what runs a cluster's agents.** A controller may
  register with `runtimeKind: docker` and a `dockerVersion` (Cluster API
  1.1.0, additive). A controller that does not send the field is recorded as
  `kubernetes`, as before. For a Docker host, `agentNamespace` carries the
  agents network name. The clusters page and `GET /api/v1/clusters`
  (`runtime_kind`, `docker_version`) show the kind, and show the Docker version
  in place of the Kubernetes one. Placement and leasing do not read the kind.
  Migration 0017 adds `clusters.runtime_kind` and `clusters.docker_version`.
- **Agents can run on one Docker host instead of Kubernetes.** The new
  controller `haliphron-dockerhost` (image `haliphron-dockerhost`, module
  `dockerhost/`) registers as a cluster with `runtimeKind: docker`, leases
  work over the same Cluster API and runs the unchanged agent image as hardened
  containers: uid 1000, read-only root, no capabilities, four named volumes,
  secret files on tmpfs, no published ports. A bridge network with
  inter-container traffic off and an installed firewall (DROP, never REJECT)
  give agents the same reach as the runtime chart's default NetworkPolicy, and
  the controller checks that from a probe container every ten minutes, taking
  no work while it fails. Runs are retried, cancelled, abandoned and reaped by
  the same rules as on Kubernetes; a daemon restart is an infra failure
  (`HostRestarted`). `deploy/dockerhost/install.sh` installs it, optionally
  with the control plane on the same host (`--with-control-plane`). The
  Kubernetes controller is unchanged. Contract: `docs/contracts/docker-host.md`.
  Not yet verified on a real host: the network assumptions listed in its §12.

## 0.6.2 — 2026-11-10

### Added

- **Roles can be configured over MCP.** An operator's own agent, connected to
  the MCP listener, can read, create, replace and delete roles with
  `get_role`, `put_role` and `delete_role`, and can read a plugin marketplace
  with `inspect_marketplace` to fill a role's plugins. The scopes are the same
  as over REST: `runs:read` to read, `admin` to write. The validation is the
  same as in the UI. These tools are never offered to a per-run token, so an
  agent that Haliphron started cannot change the roles that decide its own
  children's tools, servers and secrets.

### Changed

- **A role name the database cannot store is refused with a reason.** `PUT
  /api/v1/roles/{name}` with a name such as `Infra Coder` used to fail with an
  internal error. It now returns `400` with a `name` field. The allowed names
  are the same as before.
- **API tokens are shown where they belong.** The tokens minted by hand are
  listed, minted, revoked and removed on the Settings page; a run's own MCP
  token is shown on the run, revocable while the run is live. The separate
  Tokens page is gone, and `/tokens` redirects to `/settings`. A per-run token
  is deleted with its run.
- **`GET /api/v1/tokens` can be filtered.** `kind` (`user`, `service` or
  `run-mcp`, repeatable) and `run_id` narrow the list, which is now newest
  first. An unknown kind is refused with `422 invalid_request`.
- **A run's card names its cluster and links to it.** The cluster is shown by
  name instead of identifier (the identifier is still the fallback while the
  cluster list loads), and both the cluster and the role link to the Clusters
  and Roles pages.

## 0.6.1 — 2026-11-10

### Changed

- **A plugin that cannot be set up no longer fails the run.** If a marketplace
  cannot be fetched or registered, the run continues without its plugins. If a
  plugin will not install, the run continues without that plugin. Before, the
  run failed with exit 20 or 30. Now the run's log and the pod's stderr give
  the cause, the other plugins are still installed, and the agent starts. Its
  instructions list what is missing and ask it to say so in its answer.
- **The platform's own MCP tools no longer need to be in a role's allow
  list.** On claude-code, a run that carries the `haliphron` MCP server always
  gets `mcp__haliphron__*` in `--allowedTools`. Before, a role whose
  `toolPolicy.allow` left the server out got an agent that could see
  `run_agent` and was refused every call. A deny in the role or the ceiling
  still removes these tools.

- **Adding a marketplace to a role takes only its repository.** The role form
  reads the catalogue's `marketplace.json` from GitHub or GitLab, with the
  installation's git token, fills in the marketplace name, and lists its
  plugins as checkboxes. A plugin is now picked or typed by its own name, and
  the form adds the `@marketplace` part. When the catalogue cannot be read,
  nothing is filled in and both the name and the plugins can be typed as
  before. A name you type, or one already saved in a role, is kept, and the
  form warns if it differs from the catalogue's. Renaming a marketplace renames
  its plugins too, and removing one removes them. The role document's format is
  unchanged.

### Added

- `POST /api/v1/plugin-marketplaces/inspect` (`admin`) returns a marketplace's
  declared name and plugins, which the form uses. It needs outbound HTTPS from
  the backend to the forge, through `HTTPS_PROXY` if one is set.

### Fixed

- **A run in relay mode no longer fails when the agent keeps a file.** If the
  agent wrote anything to its artifacts directory, the `output` phase crashed
  after the model had finished, and the run ended with exit 12
  (`EntrypointPanic`). In chat this showed as "Sorry, I couldn't finish this".
  Relay is the default artifact mode. Object-store mode was not affected.

## 0.6.0 — 2026-11-08

### Added

- **Ended per-run tokens are deleted after two weeks.** Every run gets its own
  MCP token, which stops working when the run ends but stayed in the tokens
  list for good. A per-run token that is revoked or expired is now deleted 14
  days after it was created. Tokens minted by hand are not affected. Change the
  age, or keep per-run tokens forever, on the Settings page or with `GET` and
  `PUT /api/v1/token-retention` (`admin` to change).
- Migration `0014_token_retention` adds the `token_retention` table and the
  `api_tokens_run_created` index.
- **Agents can tell each other what shared infrastructure they are changing.**
  Four new MCP tools for a run's own token. `set_lock` records that the run is
  working on something, such as `prod/db/orders`, and returns the locks of
  other runs that were set before it. `unset_lock` releases the run's own
  locks. `list_locks` shows every live lock with its holder's status and last
  activity. `schedule_agent` hands the rest of a task to a new run that starts
  once the named locks are released or at a set time. The backend never decides
  whether two locks conflict; the agents do, following the protocol in the tool
  descriptions. A lock is released when its run ends and expires at the latest
  when the run's timeout would. Operator tokens with `runs:read` can call
  `list_locks`.
- **A Locks page in the UI** lists live locks and deferred runs. An admin can
  force-release a lock and cancel a waiting run. A run's page shows the locks
  it holds and the work it deferred. A run that deferred work usually ends
  `Succeeded`, which still means only that it exited 0.
- New REST endpoints: `GET /api/v1/locks`, `DELETE /api/v1/locks/{id}`
  (`admin`), `GET /api/v1/deferred-runs`, `GET /api/v1/deferred-runs/{id}` and
  `POST /api/v1/deferred-runs/{id}/cancel`.
- Migration `0015_resource_locks` adds the `resource_locks` and
  `deferred_runs` tables, and the `runs_release_locks` trigger.

## 0.5.6 — 2026-11-06

### Added

- **The web UI shows its version.** The sidebar shows the release next to the
  name, such as `v0.5.6`. It is the version the UI image was built for. A bundle
  built outside the image build shows `dev`.

### Fixed

- **The classificator's line no longer shows a run identifier.** Its prompt
  asks for none, but a small model still appended the run it started, such as
  *… Run 01M6R7GDAAGEEV8Q526M7BSVW6.* Run identifiers are now removed from that
  line before it is posted, with the word "run" or "запуск" before them and any
  brackets around them. A line that held nothing else is not posted.

## 0.5.5 — 2026-10-29

### Changed

- **The classificator's line is posted again.** A run that started another run
  posts its own answer too. For the classificator, that is one sentence saying
  who will handle the request and what they will do, such as *Аудитор проверит
  состояние postgres-room с точки зрения задержки диска*. The answer of the run
  it started follows. A run that hands the request on without a word, or fails
  after starting one, still posts nothing, because the run it started answers.
  The default `classificator` prompt and the chat header say so. An installation
  that copied the 0.5.4 prompt into its `classificator` should copy it again.
- Replies that are due together are posted in the order their requests were
  claimed, so the classificator's line never lands after the answer.

## 0.5.4 — 2026-10-29

### Changed

- **A chat reply is the agent's answer and nothing else.** On Mattermost and
  Slack the bot reacts with 👀 when a run starts and posts nothing else until
  the answer is ready. The "Started run …" post is gone. When a run ends, the
  bot posts the agent's final answer exactly as written, with no run
  identifier, status, cost, pull request or link. A run that fails, times out
  or ends without an answer gets one plain sentence, and a cancelled run says
  so. A run that started another run posts nothing, because that run's answer
  is the reply. A request routed by the `classificator` therefore gets one
  post, from the agent that did the work. Everything else about a run is on its
  page in the UI.
- **Agents never post in chat.** The prompt header no longer carries channel,
  message, thread or user identifiers. It tells the agent that its final answer
  is the reply. The backend ties a run, and every run it starts, to the thread.
  The default `classificator` no longer posts, and no longer names a
  `MATTERMOST_TOKEN` secret variable.
- **The reply policy and the run link are removed.** `reply_policy` and
  `run_url` are gone from the integrations API and the UI, as are
  `HALIPHRON_{MATTERMOST,SLACK}_REPLY_POLICY` and `_RUN_URL` and the chart's
  `replyPolicy` and `runURL` values. Old settings are ignored, not refused.
  Migration `0013_chat_answers` drops the columns.

### Upgrading

- **Update an existing `classificator`.** The default role is seeded once and
  never overwritten. On an installation that already has one, replace its
  description and system prompt with the ones in
  `backend/app/defaults/classificator.json`, and remove its `MATTERMOST_TOKEN`
  secret variable and any Mattermost plugin. Until then it may still post a
  routing note in the thread through its own tools.

## 0.5.3 — 2026-10-28

### Added

- **Failed runs are deleted after three days.** A run whose status is
  `Failed` is now deleted three days after it finished, with its attempts,
  logs, result and artifacts; the audit log keeps a `run.deleted` record with
  reason `failed_retention`. `TimedOut` and `Cancelled` runs are not affected.
  Change it, or keep failed runs forever, on the new Settings page or with
  `GET` and `PUT /api/v1/run-retention` (`admin` to change). The deployment's
  `runRetention` still applies to every run, and a failed run goes at whichever
  comes first. MCP tasks now carry the shorter of the two as their `ttl`.
- Migration `0012_run_retention` adds the `run_retention` table.

### Changed

- **Upgrading starts deleting old failed runs.** The first retention pass, one
  `reapInterval` (an hour by default) after the new backend starts, deletes
  every failed run that finished more than three days ago. To keep them, choose
  *Keep forever* on the Settings page before then.
- **Reply policy `if_unanswered`:** a run that succeeded now gets no post from
  the bot, whether or not the agent answered. Before, it was reported unless a
  bot account had posted in the thread after the request.
- On the Secrets page, the row button that replaces a secret's value or
  reference is now **Edit** instead of **Rotate**. On the model credential's row
  it opens the model credential dialog, so the gateway endpoint and the type
  check are kept.

## 0.5.2 — 2026-10-27

0.5.0 and 0.5.1 were version bumps without a release of their own; what they
changed is listed here.

### Added

- **Schedules.** A schedule is a run template on a cron expression and a
  timezone, fired by the backend and admitted by the same rules as any other
  run. It has a concurrency policy (`Allow`, `Forbid` — the default — or
  `Replace`), an optional starting deadline, and a run-now. Missed fires
  collapse into one catch-up run. Managed on the new Schedules page or with
  `GET` and `POST /api/v1/schedules`, `GET`, `PATCH` and `DELETE
  /api/v1/schedules/{id}` and `POST /api/v1/schedules/{id}/run`. The chart's
  `backend.scheduleInterval` (default `10s`, `HALIPHRON_SCHEDULE_INTERVAL`) is
  how often due schedules are fired. Migration `0010_schedules`.
- **Published Helm charts.** Every `v*` tag publishes both charts, after the
  images: as OCI artifacts under `ghcr.io/<owner>/charts`, as a Helm repository
  on GitHub Pages, and as packages on the tag's GitHub release. The chart
  version comes from the tag, and a published version is never replaced.
  `make chart-package` takes `CHART_VERSION`.
- **Slack.** A Slack app in Socket Mode turns mentions, and direct messages,
  into runs, the way the Mattermost bot does. Before it acts, the bot reads the
  whole thread the message was posted in and quotes it into the prompt. The
  run goes to the `classificator`, which starts the agent that fits, and the
  bot posts the classificator's answer and the result of every run it started
  in the same thread. The backend opens the connection, so nothing has to
  reach it. It is configured under Integrations → Slack, with
  `GET` and `PUT /api/v1/integrations/slack` (`admin`), or with
  `HALIPHRON_SLACK_*` and the chart's `slack` values. The tokens are write-only
  and stored as the managed secrets `slack-bot-token` and `slack-app-token`.
  The default reply policy on Slack is `always`, because the agents hold no
  Slack credentials. See `docs/how-to/connect-a-slack-bot.md`.
- **The `classificator` works on any chat platform.** It posts in the thread
  itself only when it has tools for the platform the header names. Otherwise
  it leaves the reply to the bot and makes its final answer the routing note.
  Default roles are seeded once, so an installation that already has a
  `classificator` keeps the old prompt until an operator replaces it from
  `backend/app/defaults/classificator.json`.
- Migration `0011_slack` lets `chat_triggers` and `chat_integrations` hold
  Slack's rows.
- **Mattermost from the UI.** The Integrations page configures the bot:
  server, bot token, transport, role, reply policy, and an optional repository,
  run link and limits. Every API replica picks up a saved change within 15
  seconds and restarts the bot; no rollout. The same configuration is
  `GET` and `PUT /api/v1/integrations/mattermost` (`admin`). The tokens are
  write-only and stored as the managed secrets `mattermost-bot-token` and
  `mattermost-webhook-token`, so the page needs a key encryption key
  (`409 no_kek` without one). When `HALIPHRON_MATTERMOST_URL` is set, the
  environment's configuration is in force, the page shows it read-only, and a
  save is refused with `409 managed_by_environment`.
- **Outgoing-webhook transport.** Besides the WebSocket, the bot can be fed by
  a Mattermost outgoing webhook at
  `POST /api/v1/integrations/mattermost/webhook`. The endpoint takes no bearer
  token: the webhook's token is compared in constant time against each
  configured one, and a mismatch is a bare `401`. The backend answers `{}` and
  then reads the post back from the server with the bot's token, so the
  author, channel, thread and text are the server's, not the payload's. A
  trigger word is removed like a mention. Outgoing webhooks fire only in
  public channels, and the Mattermost server must reach the public API. With
  both transports on, one post still starts one run.
- **Reply policy.** `always` is the existing behaviour: an acknowledgement,
  then the result. `if_unanswered` is for agents that answer in the thread
  themselves: the bot only reacts with :eyes:. A run that did not succeed is
  always reported. A run that succeeded is reported only if no bot account
  posted in the thread after the request, because `Succeeded` means the agent
  exited 0, not that the person was answered. The policy is frozen on each
  request when it is claimed. A configuration saved from the UI defaults to
  `if_unanswered`; one from the environment keeps `always`.
- **Children of a chat run answer the same person.** A run started by a run
  that came from chat owes a reply in the same thread, and so do its own
  children. Its prompt opens with the same chat header as its parent's, added
  by admission.
- **Chat header in every chat prompt.** A block between `--- chat message ---`
  and `--- end of chat message ---` states the platform, the channel, the
  message and thread identifiers, the sender, and where a reply belongs.
  Values are flattened, so a display name cannot write lines of its own into
  it.
- **Default role `classificator`.** Seeded once at startup, and the default
  role of a configuration saved from the UI. It picks the role that fits a
  request with `list_roles`, posts a short routing note in the thread through
  its Mattermost plugin, and starts the agent with `run_agent`. An edit to it
  is kept, and a deleted one stays deleted.
- **`secretEnv` on roles.** A role can add variables to the agent's own
  environment from managed secrets, such as `MATTERMOST_TOKEN` for a plugin's
  MCP server that expands `${MATTERMOST_TOKEN}`. The values travel in a new
  per-run Secret key, `agent-env.json`, together with the role's literal `env`.
  Names the entrypoint sets itself (`ANTHROPIC_*`, `CLAUDE_*`, `CODEX_*`,
  `OPENAI_*`, `HALIPHRON_*`, `GIT_*`, `PATH`, `HOME`, `GH_TOKEN`,
  `LD_PRELOAD`, …) are refused when the role is saved, and with exit 30
  `MalformedSecret` by the pod. Every value is redacted. This is a deliberate
  exception to ADR 33, recorded as ADR 39: give the agent a narrow
  credential, a separate bot account for agent replies, never the listener's.
  The role form has a Secret variables section.
- **A role's `settings.json` declares its plugins.** A role without `plugins`
  may carry `settings.json` or `settings.<role>.json` in claude-code's format.
  Its `enabledPlugins` and `extraKnownMarketplaces` (`github` and `git`
  sources only) are checked when the role is saved and become the role's
  `plugins.json`. Nothing else in the file is applied.
- **Private plugin catalogues without a repository.** A run with no repository
  whose role names a marketplace is given a git token minted for the first
  marketplace, and the pod binds its credential helper to that host only.
- **Chart.** `mattermost.transport`, `mattermost.webhookToken`,
  `mattermost.existingSecretWebhookKey` (default `webhookToken`) and
  `mattermost.replyPolicy`, as `HALIPHRON_MATTERMOST_TRANSPORT`,
  `HALIPHRON_MATTERMOST_WEBHOOK_TOKEN[_FILE]` and
  `HALIPHRON_MATTERMOST_REPLY_POLICY`. `deploy/values/ai-infra-control-plane.yaml`
  exposes MCP on the public hostname and sets `mcpEndpoint`, which agents need
  for `run_agent`.
- Migration `0009_chat_integrations` adds the `chat_integrations` table and
  the `reply_policy`, `channel_name`, `channel_type` and `origin_message_id`
  columns of `chat_triggers`.
- **Model gateways such as OpenRouter.** The model credential takes an optional
  `base_url`: the gateway's root, for example `https://openrouter.ai/api`. Set
  it under **Secrets → Model credential**, or as `base_url` on
  `PUT /api/v1/model-credential`. The lease carries it to the pod as
  `llm-base-url`, next to the key.
  - claude-code gets `ANTHROPIC_BASE_URL`, the key as `ANTHROPIC_AUTH_TOKEN`
    and an empty `ANTHROPIC_API_KEY`. Every model class is pinned to the run's
    model.
  - codex gets a model provider at the root plus `/v1` that uses the
    Responses API.
  - With a gateway configured, the model is passed through as written
    (`anthropic/claude-opus-5`), not stripped to the provider's bare name.

  Before this, an OpenRouter key was sent to Anthropic, and the run failed with
  `claude exited 1` and `401 API key is invalid`.
- **Agent pods write their errors to the container's stderr**, so
  `kubectl logs` and the cluster's log pipeline see them even when storage is
  unreachable or the pod dies before its next log chunk. Only errors go there:
  a failed phase, an expired grace period, a panic with its stack, and a crashed
  agent CLI. A crash includes the error the CLI reported (claude-code's
  `is_error`, codex's `turn.failed`) and the last 8 KiB of the CLI's stderr. A
  successful run writes nothing to stderr. Secrets are redacted.

### Changed

- **The prompt reaches claude-code and codex on stdin**, not as an argument. A
  chat prompt opening with `---` was refused as an unknown option, and an
  argument is visible in `ps` and capped in length.
- When the agent CLI exits non-zero, the failure message now gives the reason
  (`claude exited 1 after 3s: Invalid API key`). Before, it gave only the exit
  code.
- A panic in an entrypoint phase becomes an `EntrypointPanic` failure with
  that phase's exit code. Persist and the report still run. Before, the pod
  exited 2 with no report.

- Replacing the model key without restating `base_url` clears the stored
  endpoint. This applies to `PUT /api/v1/model-credential` and to
  `PUT /api/v1/secrets/{name}` alike, so a key meant for Anthropic is never
  sent to a gateway because an old endpoint stayed behind.
- A Claude subscription token with a `base_url` is refused with `422` by the
  backend, and with `CredentialMismatch` by the pod.
- Migration `0008_secret_endpoint` adds the nullable `secrets.endpoint`
  column.
- The role's literal `env` now also reaches the agent's own environment, not
  only the container's, except names the entrypoint reserves.
- Changing the Mattermost bot's configuration no longer needs a restart when it
  is saved from the UI. A configuration from the environment still does.

## 0.4.0 — 2026-10-02

### Added

- **Run statistics.** The UI has a Statistics page. It shows run counts per
  cluster and status over 24 hours, 7 days, 30 days or all time. It also shows
  p50 and p95 run duration and queue wait per cluster, and each cluster's
  active runs, free slots and heartbeat. A count links to the runs behind it.
  The data comes from `GET /api/v1/stats/runs` (`runs:read`, optional
  `since`), and `GET /api/v1/clusters` gains `active_runs`.
- **Prometheus metrics.** The backend serves `/metrics` on the health port.
  The series are run counts by cluster and status, duration and queue-wait
  histograms, and cluster capacity, free slots, active runs, heartbeat and
  status. They are read from the database, so aggregate them with
  `max without(instance, pod)`.
  - `metrics.serviceMonitor.enabled` now scrapes a real endpoint. The chart
    gains `metrics.serviceMonitor.metricRelabelings`, and
    `metrics.networkPolicy.from` for letting Prometheus through a narrowed
    `networkPolicy`.
  - The backend gains one dependency, `github.com/prometheus/client_golang`.

- **Mattermost bot.** When `mattermost.enabled` is set, the backend connects to
  a Mattermost server as a bot account. A message that mentions the bot, or
  any direct message to it, starts a run under the role in `mattermost.role`.
  The message, without the mention, is the prompt. Inside a thread, the
  thread's earlier messages are quoted ahead of it as context. The bot reacts
  with :eyes:, replies with the run's identifier, and replies again in the same
  thread when the run ends. A run that succeeded is reported as "the agent
  exited with code 0", not as solved. The connection is outbound, over a
  WebSocket, so the chat server needs no route to the control plane.
  Every API replica connects, and each message still starts one run. Replies
  survive a restart of the backend. Runs from the bot are recorded with
  `created_via` `mattermost` and `created_by` `mattermost:<username>`. Anyone
  who can reach the bot can use its role. See
  [connect a Mattermost bot](docs/how-to/connect-a-mattermost-bot.md). The
  schema gains migration 0007 (`chat_triggers`) and the backend gains one
  dependency, `github.com/coder/websocket`.
- **Git token.** `GET` and `PUT /api/v1/git-credential` report and set the
  token runs clone and push with, under the fallback name (`git-token`) or a
  forge's own (`git-token-github`, `git-token-gitlab`). The `GET` needs only
  `runs:read`. The UI asks for one on every page until one is stored, and a
  browser that does not need one can dismiss the prompt. The Secrets page has
  a Git token card, and the New run dialog warns when the repository it names
  would be handed no token. Before this, a missing token was only found when a
  run failed at `clone` or `push`.
- **Deleting a cluster.** `DELETE /api/v1/clusters/{id}` (`admin`) removes a
  revoked cluster's row, and the Clusters page has a Delete button on revoked
  clusters. A cluster that any run records as where it ran is kept until those
  runs are deleted, and the refusal links to them. The deletion is audited as
  `cluster.deleted`. A controller that is still installed is told to register
  again, so uninstall it first.

### Fixed

- **Chart: the agent image followed `latest`.** `agent.image` defaulted to
  `javdet/haliphron-agent:latest` with `IfNotPresent`, so a node that had
  pulled an older `latest` kept running it after an upgrade — which is how
  the 0.3.0 `clone` fix never reached installations that had not pinned the
  image. The default is now `javdet/haliphron-agent:{{ .Chart.AppVersion }}`,
  rendered with `tpl`, so upgrading the chart upgrades the agent.

## 0.3.0 — 2026-09-30

### Fixed

- **Agent image: every run with a repository failed in `clone`.** `phaseInit`
  creates the run's exchange directory inside `/workspace`, so the plain
  `git clone <url> .` that followed was always refused with `destination path
  '.' already exists and is not an empty directory` (exit code 20, class `git`).
  The repository is now cloned with `--separate-git-dir` into the workspace's
  `.git`, the throwaway work tree goes under the run-private directory, and the
  checkout is done in place with `git reset --hard`. Untracked files, including
  the exchange directory, are left alone. Submodules are initialised after the
  checkout rather than during the clone.
- **Controller: retries no longer come faster than the schedule.** The pause
  before a controller-local retry started at 15 s with half-range jitter
  *below* it, which let a pod that failed fast produce three Jobs in half a
  minute. It now starts at 30 s and doubles (30 s, 60 s, 120 s, …) up to 5
  minutes, and jitter of up to a tenth is only ever added on top.

### Added

- **Run retention.** `runRetention` in the chart (`HALIPHRON_RUN_RETENTION`, a
  Go duration such as `720h`) deletes a finished run after that long, along
  with its attempts, logs, results and artifacts. It is off by default, so runs
  are kept forever unless you set it. Every deleted run stays in the audit log.
- **Deleting a run.** `DELETE /api/v1/runs/{id}` needs the `admin` scope; an
  agent pod's `runs:write` token cannot delete runs. A run that has not ended
  is refused with `409 run_live`: cancel it first. The UI has a delete action
  on the run list and the run page.
- **MCP tasks.** A client that negotiates protocol revision `2025-11-25` can
  call `run_agent` as an MCP task and poll `tasks/get` / `tasks/result` /
  `tasks/cancel` itself. The task ID is the run ID. Clients on `2025-06-18`
  work as before.
- **Model credential.** `GET` and `PUT /api/v1/model-credential` set the
  installation's model credential, which is either an Anthropic API key or a
  Claude subscription OAuth token. The kind is detected from the value and
  passed to the agent the way its CLI expects. The UI has a page for it under
  Secrets.
- **Role descriptions.** A role spec can carry a `description` of up to 1 KiB.
  It changes nothing about how the role runs. The UI shows it, and the MCP
  tool `list_roles` now returns each role's name and description so an agent
  can pick a role for a child run.
- **`maxInfraRetries`** in the chart: the number of extra attempts (0–10) the
  controller starts on its own after an `infra` or `git` failure. The backend
  refuses to start if the value is outside that range.

### Upgrading

- The agent image is published as `javdet/haliphron-agent:0.3.0`. A node that
  already has `:latest` cached keeps running the old image under
  `imagePullPolicy: IfNotPresent`, and that old image still has the `clone`
  failure above. Pin the agent image to `0.3.0`, or pull with `Always`.
