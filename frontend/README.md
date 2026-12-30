# haliphron-frontend

The control plane's web UI: a React + TypeScript bundle served by an nginx that
also proxies `/api` to the backend.

## Why the proxy

The backend sends no CORS headers. Its callers are scripts, controllers and
agents, and adding a browser-shaped authentication model to it was not part of
building this. So the UI lives on the API's own origin instead: nginx serves
`index.html` and forwards `/api` to the backend Service, and the browser makes
one same-origin request with no preflight. The Vite dev server does the same
thing with a proxy, so development and production have the same shape.

## Authentication

There is no OIDC and no session — the public API accepts one credential, a
bearer token with scopes (`runs:read`, `runs:write`, `roles:read`,
`admin`; `admin` implies the others). The UI asks for one, verifies it against a one-row run listing,
and keeps it in `localStorage`. A 401 from anywhere puts the prompt back.

This is the part to revisit first. A browser holding an `admin` token is a
browser holding the keys to every cluster, and the honest fix is an identity
provider in front of the API. [src/auth/TokenGate.tsx](src/auth/TokenGate.tsx)
is the one component that has to change when that arrives.

## What it covers

| Page | What it does |
|---|---|
| Runs | Filter by status, role, agent, issue and text; submit a run, against one repository or several (**Add repository**); delete a finished run; page with the `before` cursor. A run with several repositories shows "+N" |
| Run | Status, accounting, source; result, logs and the attempt ledger; for a run with several repositories, where each was cloned and from which base; the files attached to it; the locks it holds and the runs it deferred or was deferred from; the run's MCP token, revocable while live; cancel, cancel tree (while anything the run started or deferred is not over, whatever the run's own state), retry, delete (the token goes with the run) |
| Schedules | Create, edit, enable/disable and delete schedules (cron, timezone, concurrency policy, starting deadline, the run template); run now; next fire and what the last fire did |
| Schedule | One schedule's definition and template, and every run it started |
| Alerts | Alertmanager receivers: create, edit and delete (role, template, suppression window, the chat channel to answer in); show the `hla_` credential once at create |
| Alert receiver | One receiver's definition, the alerts suppressed now (clear them), its notifications and its runs; rotate the credential |
| Jira | Jira triggers: create, edit and delete (site, projects, role, template, limits); show the address and the `hlh_` header value for the Jira rule once at create |
| Jira trigger | One trigger's definition, its events with why each started nothing, and its runs; rotate the credential |
| Locks | The resource locks agents hold, with each holder's status, force-release (admin); the deferred runs waiting on them, cancel one |
| Clusters | Registered clusters with heartbeat, slots and the environments each can mount; revoke; delete a revoked one no run ran on; mint bootstrap tokens; make one the source of role manifests |
| Statistics | Runs per cluster and status over 24 hours, 7 days, 30 days or all time; duration and queue-wait p50/p95; active runs, free slots and heartbeat per cluster; finished runs and spend per role and per model key |
| Roles | Create, edit and soft-delete role specs, including opencode's own packages (**Plugins → OpenCode packages**), **Environments**, **Resources** (limits and requests), progress reports, delegation and the roles it can start; copy one as an `AgentRole` manifest. `session`, `nodeSelector` and `tolerations` only through **Edit as JSON** |
| Secrets | The model keys (several, and which one each agent uses by default), the git token and the GitHub App, each with its own card; list, add and rotate the rest. Values are never shown because the API never returns them |
| Integrations | The Mattermost, Slack and Telegram bots: enable, credentials (write-only), allowed chats |
| Settings | API tokens minted by hand: list, mint, limit to roles (at mint or later), revoke, remove revoked or expired ones; run and per-run token retention; run limits (how many repositories one run may name); the list of allowed repositories (admin only); analytics retention and size limit |

Not covered yet, though the API has it: the conversation of a run with a
session, the progress line of a working run, and how much of a Claude
subscription is left.

Not covered, because the API has none of it: workflows (not built) and the
audit log (the backend writes one, but no endpoint serves it). Logs are polled
rather than streamed — the API pages over chunks and offers no SSE.

## Working on it

```sh
npm install
npm run dev        # Vite on :5173, proxying /api to $HALIPHRON_API (:8080)
npm run typecheck  # strict tsc; there is no separate lint step
npm run build      # production bundle into dist/
```

Without a control plane to point at, there is a stand-in:

```sh
npm run build && npm run mock   # http://127.0.0.1:8099, token: dev
```

[mock/server.mjs](mock/server.mjs) answers the API's shapes from memory and
serves the built bundle from the same origin, which is the arrangement the
packaged nginx produces. It is a development convenience, not a test fake:
nothing asserts against it.

From the repository root the same steps run in a container — `make
frontend-check`, `make frontend-build`, `make frontend-image`.

## Deploying

`frontend.enabled=true` in the control-plane chart adds the Deployment and
Service and points the `api` entrypoint's Ingress or HTTPRoute at the UI, which
proxies through to the backend. Two values matter:

- `frontend.cspConnectSrc` — in object-store mode the backend answers a result
  with a redirect to a presigned link on the bucket's origin, and the page's
  `connect-src` has to allow it. `'self'` is right for relay mode.
- `backend.mode` — the UI only installs alongside an API listener. Asking for
  it on an `mcp` or `cluster` release fails the render rather than shipping a
  UI whose every request 502s.

## Contract drift

`src/api/types.ts` is transcribed by hand from `backend/restapi`, because the
backend publishes an OpenAPI document for the cluster and runtime contracts but
not for the public API. Nothing checks the two agree. Generating the client
from a published spec is the durable fix; until then, a change to a `json:` tag
in `backend/restapi` is a change here too.
