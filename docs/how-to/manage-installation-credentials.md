# How to manage installation credentials

An installation has two credentials nobody has to invent, and both are
generated on the first install: the key encryption key, and the first admin
token. This is how to read them out, replace them, and end them.

## Read them out after installing

Do this before anything else. Both are readable by anyone who can read Secrets
in the release namespace.

```sh
# the key encryption key
kubectl -n haliphron get secret haliphron-kek \
  -o jsonpath='{.data.kek}' | base64 -d; echo

# the first admin token
kubectl -n haliphron get secret haliphron-bootstrap \
  -o jsonpath='{.data.token}' | base64 -d; echo
```

Put the key somewhere that is not this cluster.

## Mint your own admin token, then revoke the bootstrap one

Use the bootstrap token once, to mint the token you will actually work with.
See [credentials and the key encryption
key](../explanation/credentials-and-the-key-encryption-key.md).

```sh
curl -sX POST https://haliphron.example.com/api/v1/tokens \
  -H "Authorization: Bearer $BOOTSTRAP" \
  -H 'Content-Type: application/json' \
  -d '{"name":"ops","scopes":["admin"]}'
```

The token is returned once. Only its digest is stored.

Then find the bootstrap row and revoke it:

```sh
curl -s https://haliphron.example.com/api/v1/tokens \
  -H "Authorization: Bearer $NEW_ADMIN_TOKEN"

curl -sX DELETE https://haliphron.example.com/api/v1/tokens/$BOOTSTRAP_TOKEN_ID \
  -H "Authorization: Bearer $NEW_ADMIN_TOKEN"
```

**Revoking is final.** The backend will not reinstate a revoked or expired
bootstrap row on the next start. If you revoke it and have no other admin
token, nothing can call the endpoint that issues one.

**Leave the revoked row in place.** `POST /api/v1/tokens/{id}/remove` deletes
other revoked or expired tokens, but it refuses the bootstrap row. The row is
what tells the next start that the value in the Secret has been spent.

## Issue narrower tokens

Give each caller the least it needs. `admin` implies the other two scopes.

```sh
# a CI job that only submits work
curl -sX POST https://haliphron.example.com/api/v1/tokens \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"ci","scopes":["runs:write"],"ttl_seconds":7776000}'

# a dashboard that only reads
curl -sX POST https://haliphron.example.com/api/v1/tokens \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"grafana","scopes":["runs:read"]}'
```

Omitting `ttl_seconds` means the token does not expire.

## Give a team a token limited to its roles

A token without `admin` can be limited to a list of roles. The team holding it
sees and starts only runs of those roles, and sees only those roles in the
lists. Runs of other roles, and runs without a role, are hidden from it.

```sh
curl -sX POST https://haliphron.example.com/api/v1/tokens \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"payments-team","scopes":["runs:read","runs:write"],
       "allowed_roles":["payments-coder","payments-reviewer"]}'
```

Every role named must already exist.

**Include the roles its agents start.** A run started with a limited token
keeps that limit, and so does the agent's own token. If `payments-coder`
starts `payments-reviewer` through `run_agent`, both have to be in the list.
Otherwise the child is refused.

To change the list later, keep the token and send the whole new list. `null`
lifts the limit:

```sh
curl -sX PATCH https://haliphron.example.com/api/v1/tokens/$TOKEN_ID \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d '{"allowed_roles":["payments-coder","payments-reviewer","payments-docs"]}'
```

The change applies from the token's next request. Runs already started keep
the limit they were started under. In the UI, the same choice is under
**Settings → API tokens**: when you mint a token, or with **Roles** on an
existing token.

## Let a team read or edit its own roles

Add `roles:read` to let the token read the whole spec of its roles, or
`roles:write` to let it edit them too, over REST (`PUT /api/v1/roles/{name}`) or
MCP (`put_role`). They act on the roles in `allowed_roles`, or every role
without a limit.

```sh
curl -sX POST https://haliphron.example.com/api/v1/tokens \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"payments-team","scopes":["runs:read","runs:write","roles:write"],
       "allowed_roles":["payments-coder","payments-reviewer"]}'
```

`roles:write` is not a lesser `admin`:

- It edits a role that exists. Creating and deleting roles stays with `admin`.
- It cannot change `secretEnv` or `modelCredential`. Wire the managed secrets
  and the model key into the role yourself; the team then changes the prompt,
  model, tools, plugins and files around them.
- Everything else it may change reaches only the runs of those roles, which the
  team could start anyway. That includes `permissionMode`, `image` and
  `mcpServers`: grant `roles:write` to a team you would let choose them.

Each edit made this way is in the audit log as `role.edited`. For read-only
access, `roles:read` alone reads roles without reaching runs.

## Install a fresh bootstrap token

A spent token stays spent, and `helm upgrade` does not rotate one: the
template reads back the Secret it wrote last time. To install a different one,
give it a different value and roll the Deployment.

```sh
kubectl -n haliphron create secret generic haliphron-admin \
  --from-literal=token="hlt_$(openssl rand -hex 16)"

helm upgrade haliphron deploy/charts/haliphron -n haliphron --reuse-values \
  --set bootstrapToken.existingSecret=haliphron-admin
```

A different token is a new row. The old one stays revoked.

To install none at all — right for an installation whose tokens already exist,
wrong for a first install:

```sh
helm upgrade haliphron ... --set bootstrapToken.enabled=false
```

## Put a clock on the bootstrap token

`bootstrapToken.ttl` expires it. It is unset by default; prefer revoking the
token to dating it.

```sh
helm upgrade haliphron ... --set bootstrapToken.ttl=72h
```

## Supply your own key encryption key

The key wraps the data key of every managed secret, and it is not stored in the
database. Losing it is unrecoverable, not inconvenient — see [credentials and
the key encryption key](../explanation/credentials-and-the-key-encryption-key.md).

```sh
kubectl -n haliphron create secret generic haliphron-kek \
  --from-literal=kek="$(openssl rand -base64 32)"

helm upgrade haliphron deploy/charts/haliphron -n haliphron --reuse-values \
  --set encryption.existingSecret=haliphron-kek \
  --set encryption.autoGenerate=false
```

Setting both `encryption.key` and `encryption.existingSecret` is a render
failure, not a precedence question.

**Do not rotate this key in place.** A new key does not re-wrap anything; it
leaves every managed secret in the database wrapped under bytes nobody has.

## Under GitOps, state the key explicitly

The auto-generated key is read back from the cluster on every later render, and
`helm template` cannot perform a cluster lookup. Under Argo CD, Flux, or
`helm template | kubectl apply`, every render would produce a different key and
the last one would win.

Set `encryption.existingSecret` (or `encryption.key`) there, and leave
`encryption.autoGenerate` off.

The same applies to the bootstrap token: `helm template` and `--dry-run`
render one that is never installed.

## Run without a key encryption key

```sh
helm upgrade haliphron ... \
  --set encryption.autoGenerate=false
```

With no key and no `existingSecret`, the backend starts and logs `no key
encryption key is configured; managed secrets are unavailable`. Every value
you try to store — a model key, a git token, a chat bot's token from the UI —
is refused with `409 no_kek`. A secret can still be stored as a
[reference](provide-run-credentials.md#reference-a-secret-you-already-manage),
but the backend never resolves one, so a reference never reaches a pod either.
Runs then get no model key and no git token. This shape suits trying out the
API, not running agents.

## What survives an uninstall

`helm uninstall` leaves the KEK Secret behind, by
`helm.sh/resource-policy: keep`. A reinstall under the same release name
adopts it and the managed secrets are readable again.

Deleting it is a `kubectl delete secret` typed on purpose.
