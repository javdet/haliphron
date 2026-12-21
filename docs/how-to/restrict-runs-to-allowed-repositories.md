# Restrict runs to allowed repositories

Whoever may start a run chooses its repository. The agent works in that
repository and reads what it says: `CLAUDE.md`, skills, hooks, and any prompt
injection in it. The agent also gets the role's secrets and the run's git
token. So a stolen `runs:write` token is enough to start an agent on any code
the thief chooses.

The list of allowed repositories limits which repositories a run may name. It
is off until an admin turns it on.

## What it stops, and what it does not

With the list on:

- A run, schedule, deferred run or alert receiver that names a repository off
  the list is refused when it is created. This applies to every way of asking:
  REST, MCP, a chat bot, an agent starting a child, a schedule's fire and an
  alert. The refusal names the repository but not the list.
- A queued run that names such a repository fails when a cluster leases it,
  with reason `RepositoryNotAllowed`. So does a retried run. No git token is
  minted for it.
- A run already started keeps running. A GitHub App token is renewed only for
  the repositories still on the list.

The list does **not**:

- **Narrow a stored git token.** The agent holds the run's token. A stored token
  opens whatever its account can reach, so an agent can be told to clone and
  push to any of those repositories in the middle of a run. On GitHub, use the
  App: its tokens open only the run's own repositories. On other forges, store a
  token limited to the repositories on the list. See
  [Give runs a git token and a model key](provide-run-credentials.md).
- **Limit what the prompt says.** A stolen token can still start a run on an
  allowed repository with any prompt. Limit tokens to roles (`allowed_roles`)
  and keep their lifetime short.
- **Check a role's plugin marketplaces.** Only an admin writes a role, so a
  marketplace in a role is already an admin's decision.

## Before you start

- An `admin` token, or the UI as an admin.
- The URLs of the repositories your runs use. With the list on, runs must name
  repositories by their `https://` URL. `git@` and `ssh://` URLs are refused,
  even for a listed repository.

## Turn the list on

In the UI, open **Settings → Allowed repositories**. Tick **Only allow the
repositories listed below**, enter one entry per line, and save.

Or over the API:

```sh
curl -X PUT https://haliphron.example.com/api/v1/repository-policy \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d '{"enabled": true, "allowed": ["github.com/acme", "gitlab.example.com/platform/api"]}'
```

The answer lists the entries in the form they are stored and compared in.

An entry is an owner or a group (`github.com/acme`), or a repository
(`github.com/acme/app`). It allows itself and everything under it, by whole path
segments:

| Entry | Allows | Does not allow |
|---|---|---|
| `github.com/acme` | `https://github.com/acme/app`, `https://github.com/Acme/App.git` | `https://github.com/acme-tools/app` |
| `gitlab.example.com/platform/api` | `https://gitlab.example.com/platform/api`, `…/platform/api/client` | `…/platform/api-v2` |

Case, a trailing `/`, `.git` and port `443` do not matter. There are no
wildcards, and an entry needs at least one path segment below the host: a bare
`github.com` would allow every repository on GitHub.

The list applies to the next request on every replica. Runs without a
repository are not affected.

## Check what it refuses

```sh
curl -X POST https://haliphron.example.com/api/v1/runs \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"prompt": "x", "repo": "https://github.com/someone-else/app"}'
```

```json
{"error": {"code": "invalid_request", "field": "repo",
  "message": "https://github.com/someone-else/app is not on this installation's list of allowed repositories"}}
```

The backend logs a warning for each refusal, with who asked and how. Many of
them from one token are worth a look.

## Before you narrow the list

Removing an entry also affects work that is already waiting:

- Queued runs and retries on the removed repositories fail when a cluster takes
  them.
- Schedules and alert receivers that name them stop starting runs. A schedule's
  fire is recorded as refused, and an alert delivery as refused, with the
  reason.
- A run already started keeps its pod and its current token. Its App token is
  not renewed for the removed repositories, so its git access to them ends
  within the hour.

Every save is in the audit log as `repository_policy.saved`, with the list
before and after.

## A renamed repository

GitHub and GitLab redirect a renamed repository's old URL, and git follows the
redirect. If a listed repository moves under an owner that is not on the list,
the old URL still clones. Remove entries for repositories that were renamed or
transferred.

## Turn it off

Save with **Only allow the repositories listed below** unticked, or send
`"enabled": false`. The entries are kept, so you can turn the list back on
later.
