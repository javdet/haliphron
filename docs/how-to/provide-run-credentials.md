# How to give runs a git token and a model key

An agent run needs two credentials it does not carry itself: a token for the
forge, and a key for the model provider. Both are held by the control plane
and handed to a pod for the life of one run.

A credential reaches the pod only through the per-run Secret, which is
deleted with the run's other objects. Nothing here puts a secret into a role, a
prompt, or a Kubernetes Secret you manage. A git token you store is handed over
as you stored it — **to the agent itself**, not only to the platform (see [the
agent holds the git token](#the-agent-holds-the-git-token)) — so [scope
it](#scope-the-git-token), or, for GitHub, [let a GitHub App mint one per
run](#mint-a-token-per-run-with-a-github-app) instead.

## Set the model credential

Every run needs one, so it has a place of its own: **Secrets → Model keys** in
the UI, or its own endpoint. To keep more than one key, see [Use several model
keys](#use-several-model-keys). Choose what kind it is:

| Type | What | Works for |
|---|---|---|
| `api_key` | an Anthropic key (`sk-ant-api…`), an OpenAI key, a Gemini API key, the key of the provider an opencode run's model names, or a gateway's token | claude-code, codex, opencode and antigravity |
| `oauth_token` | a Claude Pro/Max subscription token from `claude setup-token` (`sk-ant-oat…`) | claude-code only |
| `codex_access_token` | an access token of a ChatGPT Business or Enterprise workspace (`at-…`) | codex only |

```sh
curl -sX PUT https://haliphron.example.com/api/v1/model-credential \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"type":"api_key","value":"sk-ant-api03-..."}'
```

A value whose shape contradicts the declared type is refused with `422`: a
subscription token pasted as an API key would otherwise be sent to the model as
one and fail in the pod with a `401`.

This endpoint sets the default key of the installation's default agent. When
that agent has no default key yet, it creates the key `default`, stored as the
secret `llm-api-key` (see [Use different names](#use-different-names)), for
every agent the key works with, and makes it the default of each one that has
none. Until a key is set, every page of the UI says so.

### Go through OpenRouter or another gateway

Store the gateway's key as an `api_key`, with the gateway's root as
`base_url`. In the UI, fill in **Gateway endpoint** in the same dialog.

```sh
curl -sX PUT https://haliphron.example.com/api/v1/model-credential \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"type":"api_key","value":"sk-or-v1-...","base_url":"https://openrouter.ai/api"}'
```

Then name models by the gateway's own names. For OpenRouter that is its slug,
`anthropic/claude-opus-5` or `openai/gpt-5.5`. With a gateway configured the
pod passes the model through as written, and without one it drops the
`provider/` part for the provider's own API.

What the pod does with it:

- **claude-code** gets `ANTHROPIC_BASE_URL` set to the root,
  `ANTHROPIC_AUTH_TOKEN` set to the key and `ANTHROPIC_API_KEY` set to an
  empty string. If `ANTHROPIC_API_KEY` held the key, the CLI would send it
  instead. Every model class (`ANTHROPIC_DEFAULT_OPUS_MODEL`, `…_FABLE_…`,
  `…_SONNET_…`, `…_HAIKU_…`, `ANTHROPIC_SMALL_FAST_MODEL`) is pinned to the run's model. The
  CLI's background calls would otherwise use bare Anthropic names, which the
  gateway does not route.
- **codex** gets a model provider declared on its command line, with
  `base_url` set to the root plus `/v1` and `wire_api = "responses"`, and that
  provider selected. This codex speaks only the Responses API, so the gateway
  must serve `/v1/responses`. OpenRouter does.
- **opencode** gets a provider of its own, `haliphron-gateway`, speaking the
  chat completions API at the root plus `/v1`, with the run's model declared on
  it and selected as `haliphron-gateway/<model as written>`. The gateway must
  serve `/v1/chat/completions`. OpenRouter and LiteLLM do.
- **antigravity** gets `GOOGLE_GEMINI_BASE_URL` set to the root and speaks the
  Gemini API there, so the gateway must serve
  `/v1beta/models/<model>:streamGenerateContent`. A gateway with only an
  OpenAI-style API does not work for it.

Without a gateway, opencode picks the provider from the model's qualifier —
`anthropic/claude-opus-5` goes to Anthropic, `openai/gpt-5.1` to OpenAI — so the
stored key must be that provider's.

The endpoint travels in the lease as `llm-base-url`, next to the key. Replacing
the key without restating `base_url` clears it. That way a key meant for
Anthropic is never sent to a gateway because an old endpoint stayed behind.

A run that reached the wrong place fails with `claude exited 1` and a result
summary of `401 API key is invalid`. That is an OpenRouter key sent to
Anthropic, which means `base_url` is not set.

### Use a Claude subscription instead of an API key

On a machine signed in to the plan:

```sh
claude setup-token        # prints sk-ant-oat01-...
```

Then store it with `"type":"oauth_token"`, or choose **Claude subscription
(OAuth)** in the UI. A subscription token cannot have a `base_url`. The pod hands it to claude-code as
`CLAUDE_CODE_OAUTH_TOKEN` and sets no `ANTHROPIC_*` key, which the CLI would
otherwise prefer.

Runs then count against the plan's usage limits rather than an API bill, and
the `cost_usd` a run reports is what the CLI computed, not what was charged.
A run of another agent with a subscription token fails in the `auth` phase
with `CredentialMismatch`. Check that the plan's terms allow automated use before
relying on it for more than trying Haliphron out.

### Use a ChatGPT workspace instead of an OpenAI key

A codex run can sign in with a Codex access token, and then runs under the
ChatGPT workspace of the member who created it instead of an API key. OpenAI
offers these tokens for ChatGPT Business and Enterprise workspaces, once an
administrator allows them; see [OpenAI's
page](https://learn.chatgpt.com/docs/enterprise/access-tokens). A Plus or Pro
plan needs an API key. The `auth.json` that `codex login` writes is not
supported: codex rewrites it as it runs, and OpenAI allows only one job at a
time to use it.

Create the token in the workspace, then store it for codex and make it the
default:

```sh
curl -sX PUT https://haliphron.example.com/api/v1/model-credentials/chatgpt \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"type":"codex_access_token","value":"at-...","agents":["codex"]}'
curl -sX PUT https://haliphron.example.com/api/v1/model-credential-defaults/codex \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"credential":"chatgpt"}'
```

In the UI, choose **Codex access token**. The token cannot have a `base_url`.

**The agent can read this token**, as it can any model key, and whoever has it
can run Codex as its creator. Before you use one:

- Create it from an account made for this, with no connectors and no plugins.
  Haliphron turns the account's connectors off in a run. It can keep the
  account's plugins out only when the role installs none of its own.
- Give it a short expiry, and note the date. Nothing here warns you before it:
  from then on, codex runs fail with `OpenAI did not accept the Codex access
  token`. Store the new token under the same name to replace it.

The pods need to reach `chatgpt.com` and `auth.openai.com`. The workspace's own
Codex policies apply to the runs, and it decides which models they may use.
Agent images older than this feature send the token as an API key and fail with
a `401`, so upgrade them first.

### Use a Gemini key for antigravity

An antigravity run signs in with a Gemini API key, stored as an `api_key` for the
agent `antigravity` (see [Use several model keys](#use-several-model-keys)).
Signing in with a Google account or through Vertex AI is not supported. Without a
gateway its models are Gemini models, `google/gemini-…`.

Know what leaves the pod before you give this agent private code:

- **Google's terms for Antigravity let it collect the interactions**, have people
  read them and use them to improve its models. The switch against that is a
  setting of a Google account, and a run with a key has none: we found no switch
  for it. The terms of the Gemini API apply as well.
- The CLI also calls `play.googleapis.com/log`; what it sends there is not
  documented. It works without that address, so you may block it in your egress.

A run reports tokens and no cost, and the tokens of the subagents it started are
not among them.

## Use several model keys

You can store more than one key, for example one per team or one per
provider. Each key has a name and a list of agents it works with.

- Each agent (`claude-code`, `codex`, `opencode`, `antigravity`) has at most one **default**
  key. Its runs use that key. A key you add is nobody's default until you make
  it one.
- A role can pick another key for its agent with
  [`modelCredential`](../reference/role-spec.md#modelcredential).
- A run itself cannot pick a key. Only a role can.

In the UI: **Secrets → Model keys → Add key**. Choose the agents with the
checkboxes, and pick each agent's default from the list above the table.

With the API:

```sh
# A key for claude-code only
curl -sX PUT https://haliphron.example.com/api/v1/model-credentials/team-a \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"type":"api_key","value":"sk-ant-api03-...","agents":["claude-code"]}'

# An OpenAI key, and make it the default for codex
curl -sX PUT https://haliphron.example.com/api/v1/model-credentials/openai \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"type":"api_key","value":"sk-proj-...","agents":["codex"]}'
curl -sX PUT https://haliphron.example.com/api/v1/model-credential-defaults/codex \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"credential":"openai"}'
```

Then point a role at a key:

```json
{"agent": "claude-code", "modelCredential": "team-a"}
```

The key is chosen when a run is accepted and saved on the run. The run page
shows it (`model_credential` in `GET /api/v1/runs/{id}`), and **Statistics →
Spend by model key** adds up runs and cost per key.

A `PUT` with only `agents` (and `description`) changes which agents a key is
for and keeps its value. A Claude subscription token can list only
`claude-code`, and a Codex access token only `codex`.

A key cannot be deleted while it is an agent's default, a role uses it, or an
unfinished run was accepted with it. The answer says which.

If your installation had a single key before, it becomes the key `default`,
for every agent and the default of each, and nothing changes for your runs.

## Store the git token

Most runs need one: a private repository cannot be cloned without it, and the
agent cannot push a branch or open a pull request without it. Until one is
stored, every page of the UI asks for it, and the New run dialog warns when the
repository it names would get none.
Set it under **Secrets → Git token**, or through its own endpoint:

```sh
curl -sX PUT https://haliphron.example.com/api/v1/git-credential \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"value":"github_pat_..."}'
```

It is stored as the secret `git-token` (see [Use different
names](#use-different-names)), and a plain `PUT /api/v1/secrets/git-token`
does the same thing. The dedicated endpoint also refuses a pasted value with
whitespace in it, and a reference, which a lease would fail on.

The prompt offers **Not needed**, which only stops this browser showing it.
Today every run that names a `repo` needs a stored git token, public
repositories included: without one the pod stops before its first phase (see
[Check that a run got them](#check-that-a-run-got-them)). Only an installation
whose runs never name a repository can do without one.

A stored value is encrypted under a data key of its own, wrapped by the
installation's key encryption key. The API never returns it again — listing
secrets shows names, kinds and timestamps only.

Storing a managed secret needs a key encryption key. If the installation has
none, this fails; see [how to manage installation
credentials](manage-installation-credentials.md#supply-your-own-key-encryption-key).

## Confirm they are there

```sh
curl -s https://haliphron.example.com/api/v1/model-credentials \
  -H "Authorization: Bearer $TOKEN"

curl -s https://haliphron.example.com/api/v1/git-credential \
  -H "Authorization: Bearer $TOKEN"
```

The first lists every model key with its `type`, its agents, which agents it
is the default for, and a `problem` when a stored key cannot reach a pod — a missing key encryption key, or a reference
the backend does not resolve. The second lists `git-token`,
`git-token-github` and `git-token-gitlab`, each with `configured` and, when it
cannot reach a pod, a `problem`. A git token that is a reference is worse than
none: no lease can be built with it, so the run is never started (see
[below](#reference-a-secret-you-already-manage)).

## Rotate one

The same `PUT` with a new value. Runs already in flight keep the credential
they were given; the next lease carries the new one. In the UI, it is
**Edit** on the secret's row under **Secrets**: the dialog takes a new value
or reference, since the current one cannot be read back.

```sh
curl -sX PUT https://haliphron.example.com/api/v1/secrets/git-token \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"value":"ghp_new..."}'
```

## Reference a secret you already manage

A secret can be stored as a pointer (`{"ref":"vault://…"}`) instead of a value,
and then needs no key encryption key. But the backend never resolves a
reference, so a model key or git token stored that way can never reach a pod:
the lease cannot be built, the run is never acknowledged, and after repeated
ack timeouts it fails with `AckTimeoutExhausted`. The listing in [Confirm they
are there](#confirm-they-are-there) reports such a key with a `problem`. Store
the value.

A secret is either managed or referenced. Sending both `value` and `ref` is
refused with `422`.

## Use a different token per forge

An installation with both GitHub and GitLab repositories does not have to
share one credential between them. A per-provider name is tried first, and the
plain name is the fallback:

```sh
curl -sX PUT https://haliphron.example.com/api/v1/git-credential \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"provider":"github","value":"github_pat_..."}'

curl -sX PUT https://haliphron.example.com/api/v1/git-credential \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"provider":"gitlab","value":"glpat-..."}'
```

These are stored as `git-token-github` and `git-token-gitlab`. In the UI,
choose **GitHub only** or **GitLab only** in the Git token dialog. A token
whose prefix names the other forge is refused.

The provider is derived from each repository's URL. With only `git-token`
stored, both forges use it.

A run with [several repositories](run-across-several-repositories.md) gets one
token per host it clones from, so repositories on github.com and on a GitLab
instance can be mixed in one run. The pod's credential helper answers only the
hosts of the run's own repositories. A repository URL with credentials in it
(`https://user:token@…`) is refused at admission: put the token here instead.

## Use different names

If `llm-api-key` and `git-token` clash with something you already have, change
what the backend looks for:

```sh
helm upgrade haliphron deploy/charts/haliphron -n haliphron --reuse-values \
  --set secretNames.llmApiKey=prod-openrouter \
  --set secretNames.gitToken=prod-forge-pat
```

Store the secrets under the new names before you roll the Deployment.

## The agent holds the git token

Haliphron clones the run's repositories and does nothing else with git. It
creates no branch, commits nothing, pushes nothing and opens no pull request:
the agent does each of those itself, when its task calls for it, and names its
branch and its pull request. To do that the agent is given the run's git
credential — whichever kind it is:

- **A token minted for the run** by a [GitHub
  App](#mint-a-token-per-run-with-a-github-app): the run's repositories only,
  an hour at a time, revoked when the run ends.
- **A token you stored**, for GitLab, for GitHub without an App, and for any
  other forge: handed to the agent exactly as you stored it, as wide as the
  account that made it and for as long as it lives.

The agent gets it through the run's git credential helper and through `gh`
and `glab` wrappers that read it at each call — never as an environment
variable, never in `.git/config`, never in a log. That keeps it out of
accidents, not out of the agent's reach: the agent has a shell, and can read
the file the helper reads.

> **Warning — a stored token is given to the agent.** The agent runs commands
> the model decides on, in a repository that may contain a prompt injection: a
> README, an issue or a comment written to make it do something else. A token
> the agent holds is a token it can be talked into using elsewhere or sending
> out. Store only a token you would accept losing: a fine-grained one, limited
> to the repositories your runs work in, with the least permissions below and a
> short expiry. On GitHub, prefer a GitHub App, whose tokens open one run's
> repositories for an hour. Per-run tokens for GitLab are planned, not built.

What protects your default branch is the forge, not Haliphron: branch
protection and required reviews, and a token that cannot bypass them.

## Scope the git token

This is about a token you store. A [GitHub App](#mint-a-token-per-run-with-a-github-app)
scopes its tokens per run on its own.

The pod gets the stored token unchanged, through the per-run Secret, and the
agent uses it (see [above](#the-agent-holds-the-git-token)). Nothing narrows
it: its scope and its lifetime are exactly what you gave it, and an agent that
misbehaves holds it for as long as its run does.

So scope it yourself. Give it the least that clones, pushes and opens a pull
request on the repositories you intend runs to touch, no more, and an expiry
you will rotate before. See [the untrusted agent
pod](../explanation/the-untrusted-agent-pod.md).

| Token | Permission |
|---|---|
| GitHub, fine-grained | **Contents: Read and write** and **Pull requests: Read and write**, on the chosen repositories only, with an expiry |
| GitHub, classic | `repo` — every repository the account can reach; avoid it |
| GitLab | a project or group access token with `write_repository`, and `api` when agents open merge requests, with an expiry |
| Another forge | the narrowest token that clones and pushes the run's repositories |

A run whose repository is on a forge Haliphron does not recognise is cloned
with the token stored for that host like any other; its agent has git, and no
forge CLI configured for it.

A role whose plugins come from a private marketplace repository needs the
token to read that repository too: the role form reads the marketplace with
it, and a run without a repository clones the marketplace with it.

## Mint a token per run with a GitHub App

With a GitHub App configured, the backend stops handing out a stored token for
GitHub repositories and mints one for each run instead: for that run's
repositories only, with the permissions below only, for an hour at a time. The
pod gets a fresh one before each expires, for as long as the run lives — a
session that waits hours for the next message included — and the token is
revoked when the run ends. A token that leaks from an agent opens a handful of
repositories for at most an hour.

The agent gets it like any run's git token: git in the agent's shell uses it
through the run's credential helper, and `gh` is a wrapper that reads the
current token at each call, so a push three hours into a session goes out with
the token of the hour.

GitLab, GitHub without an App, and other forges keep working with stored
tokens, which the agent then holds — see [the warning
above](#the-agent-holds-the-git-token).

### Create the App

On GitHub: **Settings → Developer settings → GitHub Apps → New GitHub App**
(for an organisation, its own settings page). Then:

1. **Webhook**: clear **Active**. Haliphron never receives events from it.
2. **Repository permissions**:

   | Permission | Access | Why |
   |---|---|---|
   | Contents | Read and write | clone, and the agent's pushes |
   | Pull requests | Read and write | the agent's pull requests |
   | Metadata | Read-only | required by GitHub for any repository access |
   | Workflows | Read and write | only if runs may change `.github/workflows/` — see below |

3. **Where can this GitHub App be installed?** Only on this account, unless
   runs use repositories of several organisations.
4. Create it, note the **App ID**, and under **Private keys** generate a key:
   a `.pem` file downloads.
5. **Install App**, on every owner whose repositories runs use. Choose **Only
   select repositories** to bound what any run can reach.

### Give it to Haliphron

In the UI: **Secrets → Git token → GitHub App**. Or through the API:

```sh
jq -n --arg key "$(cat my-app.private-key.pem)" \
  '{app_id: "123456", private_key: $key}' |
curl -sX PUT https://haliphron.example.com/api/v1/git-credential/github-app \
  -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' -d @-
```

The backend signs a request with the key before it stores anything, and
refuses an App id and key GitHub does not accept. The answer lists the owners
the App is installed on. For GitHub Enterprise Server add `"host":
"ghe.example.com"`.

The key is stored as the managed secret `git-token-github-app`, encrypted like
any other. To keep it out of the database — in Vault, through External Secrets
— give it to the backend's Deployment instead, which takes precedence and makes
the UI read-only:

| Variable | Meaning |
|---|---|
| `HALIPHRON_GITHUB_APP_ID` | the App ID or its client ID |
| `HALIPHRON_GITHUB_APP_PRIVATE_KEY_FILE` | path to the `.pem` (or `HALIPHRON_GITHUB_APP_PRIVATE_KEY` with the PEM itself) |
| `HALIPHRON_GITHUB_APP_HOST` | a GitHub Enterprise Server host; github.com when unset |
| `HALIPHRON_GITHUB_APP_ALLOW_WORKFLOWS` | `true` to grant `workflows: write` |

In the chart these are `backend.githubApp.*`; see [Helm values](../reference/helm-values.md).

Either way the installation needs a key encryption key: a minted token is held,
sealed, until it is revoked.

### What a run's token can do

- **Contents**: write when the run has a repository, read when it only installs
  plugins from a marketplace.
- **Pull requests**: write when the run has a repository: opening one is the
  agent's decision.
- **Metadata**: read.
- **Workflows**: only with `allow_workflows`. Without it GitHub refuses any
  push that adds or changes a file under `.github/workflows/`, and the agent's
  push is refused. That is deliberate: a workflow runs with the repository's
  secrets, and an agent that can change one can reach them. Turn it on only for
  repositories whose CI you would let the agent rewrite.

A token is minted per owner, for that owner's repositories of the run. A
private plugin marketplace of the same owner rides in the same token. An extra
repository or a marketplace of an owner the App is not installed on is cloned
without a token, which works for a public one; the working repository of such
an owner fails the run with `GitCredentialUnavailable` and says which owner to
install the App on. The run never falls back to a stored token.

### When the token cannot be refreshed

The pod asks for the next token fifteen minutes before the current one
expires, and again every thirty seconds if that fails. If the backend or the
controller stays unreachable past the expiry, git commands after it fail with a
401: the agent's own, which it sees as any refused command. A controller older than this
release cannot relay the request at all: its runs get the hour of the token
their lease carried.

The run page's audit log (`git_token.minted`, `git_token.revoked`) shows which
repositories each token opened, with which permissions, and when it ended.

## Run without a repository

A run that names no `repo` skips the clone and its agent gets no git token.
When its role installs plugins from a marketplace, a token is minted (or the
stored one used) for the first marketplace, and the entrypoint offers it to
that host only, for the plugins phase; the agent does not get it. Use a run without a
repository for work that produces a result rather than a branch:

```sh
curl -sX POST https://haliphron.example.com/api/v1/runs \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"prompt":"Summarise the incident timeline below: ..."}'
```

## Check that a run got them

A missing model key — no default key for the run's agent, and none named by its
role — is not refused at admission. The pod stops before its first phase,
before anything costs money, with exit code 30 and failure class `config`:

```sh
curl -s https://haliphron.example.com/api/v1/runs/$RUN_ID \
  -H "Authorization: Bearer $TOKEN"
```

Because the pod stops before it can report, `status` reads
`CompletedWithoutResult` and the message (`MissingSecret`, naming
`llm-api-key`) is only in the pod's log. A key of the wrong kind for the agent,
a Claude subscription token on another agent than claude-code or a Codex access
token on another than codex, fails in the `auth` phase with
`CredentialMismatch`, and `status_message` says so.

A missing **git** credential is not refused at admission either. The backend
hands over no token, and the pod of any run that names a `repo` — public
repository or not — stops the same way, before its first phase, with exit code
30, `CompletedWithoutResult` and `MissingSecret` naming `git-token` in the pod's
log. A token that is stored but cannot clone fails at `clone`, also with exit
code 30, since git's "could not read Username" or "Authentication failed" is a
refusal a retry would only repeat. A token that clones but cannot push fails
nothing of Haliphron's: the agent's push is refused, and the agent says so in
its result — or exits non-zero, exit code 10, if it treats that as fatal. See [how to
diagnose a failed run](diagnose-a-failed-run.md).
