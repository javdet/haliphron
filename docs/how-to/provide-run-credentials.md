# How to give runs a git token and a model key

An agent run needs two credentials it does not carry itself: a token for the
forge, and a key for the model provider. Both are held by the control plane
and handed to a pod for the life of one run.

A credential reaches the pod only through the per-run Secret, which is
deleted with the run's other objects. Nothing here puts a secret into a role, a
prompt, or a Kubernetes Secret you manage. The git token, though, is handed
over as you stored it, so [scope it](#scope-the-git-token).

## Set the model credential

Every run needs one, so it has a place of its own: **Secrets → Model keys** in
the UI, or its own endpoint. To keep more than one key, see [Use several model
keys](#use-several-model-keys). Choose what kind it is:

| Type | What | Works for |
|---|---|---|
| `api_key` | an Anthropic key (`sk-ant-api…`), an OpenAI key, the key of the provider an opencode run's model names, or a gateway's token | claude-code, codex and opencode |
| `oauth_token` | a Claude Pro/Max subscription token from `claude setup-token` (`sk-ant-oat…`) | claude-code only |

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
A codex or opencode run with a subscription token fails in the `auth` phase
with `CredentialMismatch`. Check that the plan's terms allow automated use before
relying on it for more than trying Haliphron out.

## Use several model keys

You can store more than one key, for example one per team or one per
provider. Each key has a name and a list of agents it works with.

- Each agent (`claude-code`, `codex`, `opencode`) has at most one **default**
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
for and keeps its value. A subscription token can list only `claude-code`.

A key cannot be deleted while it is an agent's default, a role uses it, or an
unfinished run was accepted with it. The answer says which.

If your installation had a single key before, it becomes the key `default`,
for every agent and the default of each, and nothing changes for your runs.

## Store the git token

Most runs need one: a private repository cannot be cloned without it, and no
pull request can be pushed. Until one is stored, every page of the UI asks for
it, and the New run dialog warns when the repository it names would get none.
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

## Scope the git token

The pod gets the stored token unchanged, through the per-run Secret. Nothing
narrows it: its scope and its lifetime are exactly what you gave it, and an
agent that misbehaves holds it for as long as its run does. It is never written
into `.git/config`, and it is never logged.

So scope it yourself. Give it the least that clones, pushes and opens a pull
request on the repositories you intend runs to touch, and no more. See [the
untrusted agent pod](../explanation/the-untrusted-agent-pod.md).

| Token | Permission |
|---|---|
| GitHub, fine-grained | **Contents: Read and write** and **Pull requests: Read and write**, on the chosen repositories |
| GitHub, classic | `repo` |
| GitLab | `write_repository`, and `api` when runs open merge requests |

Haliphron does not read a pull request's state after opening it.

A role whose plugins come from a private marketplace repository needs the
token to read that repository too: the role form reads the marketplace with
it, and a run without a repository clones the marketplace with it.

## Run without a repository

A run that names no `repo` skips the git phases and gets no git token, unless
its role installs plugins from a marketplace: then the token is minted for the
first marketplace, and the pod offers it to that host only. Use a run without a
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
a subscription token on codex or opencode, fails in the `auth` phase with
`CredentialMismatch`, and `status_message` says so.

A missing **git** credential is not refused at admission either. The backend
hands over no token, and the pod of any run that names a `repo` — public
repository or not — stops the same way, before its first phase, with exit code
30, `CompletedWithoutResult` and `MissingSecret` naming `git-token` in the pod's
log. A token that is stored but not good enough fails later, at `clone` or
`push`, also with exit code 30, since git's "could not read Username" or
"Authentication failed" is a refusal a retry would only repeat. See [how to
diagnose a failed run](diagnose-a-failed-run.md).
