# Run an agent across several repositories

A change that spans an API and its client, or a service and its deployment
manifests, can be done by one run. You give the run a list of repositories.
The agent works in the first one and finds the others beside it, each cloned
on its base branch. What becomes of a change in each — a branch, a push, a pull
request — is the agent's to do, as in a run with one repository.

## Before you start

- The cluster that will run it must be running the runtime chart from the
  release that added `repos`. A run with several repositories is leased only to
  a controller that declares the `extraRepos` feature; the Docker host
  controller declares it too. On an older cluster the run waits in `Queued`. It
  does not fail.
- Each repository's host needs a git credential, set under **Secrets** in the UI:
  a GitHub App, or a stored token, `git-token` or `git-token-github` /
  `git-token-gitlab` per forge (see [Give runs a git token and a model
  key](provide-run-credentials.md)). The run gets a stored token per host, or an
  App token per owner, so repositories on github.com and on a GitLab instance can
  be mixed in one run. Install the App on every owner: a private extra repository
  of an owner without it cannot be cloned. The agent holds every one of these tokens (see [the agent holds
  the git token](provide-run-credentials.md#the-agent-holds-the-git-token)).
- A role that pins `image` must pin an agent image from that release or later.
  An older image ignores the extra repositories.

## Submit the run

Use `repos` instead of `repo` and `base_branch`:

```sh
curl -sS -X POST "$HALIPHRON/api/v1/runs" \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{
    "prompt": "Add a `region` field to the orders API and use it in the client.",
    "repos": [
      {"url": "https://github.com/acme/orders-api", "base_branch": "main"},
      {"url": "https://github.com/acme/orders-client"},
      {"url": "https://gitlab.example.com/ops/deploy", "base_branch": "release", "name": "deploy", "depth": 0}
    ]
  }'
```

- The **first** entry is the working repository. It is cloned to `/workspace`,
  and that is where the agent starts. It takes no `name` and no `depth`.
- The **others** are cloned to `/repos/<name>`. The name defaults to the URL's
  last segment. The clone is shallow (`depth` 1) unless you ask for `0`, a full
  clone. When `base_branch` is left out, the remote's default branch is used.
- Each is checked out on its base branch. No branch is created for the run.

The agent is told where each repository is, and it may write to all of them.
Plugins, settings and MCP servers come only from the working repository.

From another agent over MCP, pass the same list as `repos` to `run_agent`. A
schedule's or an alert receiver's run template takes it too; in the UI, use
**Add repository** under the repository field.

Say in the prompt what you want done with the changes — one branch name across
the repositories, a pull request in each that links the others, or no pull
request at all. Haliphron pushes nothing and opens nothing by itself.

## Read the result

`GET /api/v1/runs/{id}` returns `repos`: every repository the run was given,
its path and its base branch. The run page shows the same list. What the agent
pushed or proposed is in its result, in its own words; Haliphron records none
of it.

`Succeeded` means the agent's container exited 0, nothing more. Read the result,
and the pull requests the agent says it opened.

## Change the limit

A run may name at most 10 repositories, the working one included, until an
admin changes it. Change it under **Settings → Run limits** in the UI, or with
`PUT /api/v1/run-limits` (`{"max_repos_per_run": 5}`, 1 to 32). There is no
environment variable or Helm value for it. A request over the limit is refused
with a `422` that names the limit. Lowering the limit does not affect runs
already admitted.
