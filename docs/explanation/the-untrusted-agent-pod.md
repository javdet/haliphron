# About the untrusted agent pod

There is one security assumption in this system, and everything else follows
from it:

**The agent pod is untrusted code.**

Not "code from a vendor we have not audited". Untrusted in the strong sense: it
executes commands a language model generated, in a repository whose contents
it did not choose, and those contents may contain instructions aimed at the
model. Prompt injection is not an exotic threat here — it is the expected
condition of the input.

Once you accept that, a series of otherwise-annoying decisions become
obviously correct.

## What the pod does not have

**No ServiceAccount token.** The pod cannot talk to the Kubernetes API,
because there is nothing mounted that would let it authenticate. An agent that
talks its way into `kubectl` finds nothing to authenticate with.

**No storage credentials.** In relay mode the pod posts artifacts to the
controller, which holds the volume. In object-store mode the pod gets
presigned links scoped to its own prefix, with a short life. It never holds a
bucket credential.

**No network, by default.** The agents' namespace carries a NetworkPolicy that
denies all ingress and permits egress only to DNS, to the controller's
callback, and to explicitly allowed CIDRs — which exclude the cluster's own
private ranges, and therefore the API server and every internal service.

On a [Docker host](../contracts/docker-host.md) the same promises are kept by
other means: a network of the agents' own, closed by iptables rules whose
effect the controller checks before it takes work, and per-run secret files on tmpfs.

**A namespace of its own**, with Pod Security admission at `restricted`, a
ResourceQuota that bounds a burst of runs, and a LimitRange. Keeping the
controller out of that namespace is not tidiness: the quota could refuse to
schedule it, and the NetworkPolicy would cut it off from the control plane.

**No way to report on itself directly.** The pod reports to the controller,
which reports to the backend. What a run did, whether it ended and what it cost
never reach the control plane straight from a pod. This is why the callback
exists at all rather than the pod posting its result straight to the API. The
one thing an agent does call directly is the MCP listener, as a client with [a
token of its own](#the-token-that-calls-haliphron-back).

## What it does have, and for how long

The pod needs a model key and, when it has a repository, a git token. Both
arrive in a per-run Kubernetes Secret with an owner reference, so they are
deleted with the run's objects. A role may add credentials of its own through
[`secretEnv`](../reference/role-spec.md#secretenv); the agent can read those, and
naming one is the role's decision to accept that.

**The git token is the one credential the agent itself holds, and that is
deliberate.** Haliphron clones and does nothing else with git: a branch, a
commit, a push and a pull request are the agent's to make, and none of them
can be made without the token. So the agent's git uses the run's credential
helper, and its `gh` and `glab` read the token at each call. Keeping the token
from the agent was tried — the entrypoint once pushed and opened the pull
request itself — and real tasks defeated it: an agent has to choose its branch,
fetch and push in between, and decide whether a pull request is wanted at all.

That moves the control from *who holds the token* to *what the token can do*.
With a GitHub App the backend mints a token per run that opens the run's
repositories only, lives an hour, is refreshed while the run lives and is
revoked when it ends. Everywhere else — GitLab today, GitHub without an App,
any other forge — the pod gets the token an operator stored, as wide and as
long-lived as that token is, and the agent holds it. The operator is told so
where the token is configured: a stored token should be fine-grained, limited to
the repositories runs work in, and short-lived. Per-run GitLab tokens are
planned, not built.

The token is never written into `.git/config` — it goes through a credential
helper instead — never put in an environment variable, and never logged. That
keeps it out of accidents, not out of an agent that means to read it. A run
with several repositories gets one token per host, and the helper answers only
the hosts of the run's own repositories: a fetch from any other host gets no
credential. Nor is the lease body that carried it ever logged: that message is the one place in the system
where secret material travels in the clear, and there is no debug mode that
prints it. A test asserts so, which is the only way a rule like that survives
contact with someone debugging at two in the morning.

Everything the pod uploads goes through a redactor first. The agent's own
child process gets an environment that was **built** rather than inherited:
the model key, the MCP headers, and the variables its role names — never the
git token as a variable (it is reached through the helper), the callback token
or a presigned link, and never a role variable
that would choose a credential, a provider or an endpoint. A process that
inherits its parent's environment inherits whatever happened to be in it.

A role may also give the agent prepared toolchains — `environments` — and
those are mounted **read-only**, with their `bin` at the end of the agent's
PATH and never on the PATH of the git commands the entrypoint runs itself. A
run cannot change a toolchain the next run will use.

## The token that calls Haliphron back

Where the installation sets `mcpEndpoint`, the pod holds one more credential: a
per-run token, with which the agent starts other runs, reads their results,
takes locks and writes notes. It opens the REST API as well as MCP, so the
question is what an agent that has been talked into misusing it can do.

It can read its own run, the runs it started and the ones it waited for. It can
cancel its own run and the ones below it. It cannot read a stranger's run, the
spec of a role, a schedule or an alert receiver; it cannot retry a run, change a
role, or write to a [session](../how-to/continue-a-run-as-a-conversation.md).
Those limits are applied by the token and not by the tool list, because hiding a
tool stops only an agent that is not trying.

What is left is starting runs, and that is the dangerous part. A child runs under
a role, and a role may carry secrets its parent does not have. An injected
reviewer that can start the role with the production credentials has reached
them. Two limits stand in the way:

- the **role limit** of whoever started the first run, which every descendant
  keeps;
- the role's own [`canStart`](../reference/role-spec.md#canstart), the list of
  roles its agent may start. A role without a list passes on the limit it was
  started under, so it is no way round.

Neither is on by default. A role has no `canStart` until an admin writes one, and
until then an agent that a person started without a role limit may start any role.

## What the repository may decide

The repository is input, and whoever starts a run names it. So a repository does
not choose the plugins that run beside the agent, unless its role says so with
[`trustRepositorySources`](../reference/role-spec.md#pluginspec). An
installation can go further and [list the repositories runs may
name](../how-to/restrict-runs-to-allowed-repositories.md). That narrows whose
text the agent reads. It does not make the text safe.

## Why artifact keys are refused rather than sanitised

This is the sharpest example of the mindset, and it is worth walking through.

An agent asks to upload an artifact under a key. The key might be
`../escaped.md`. The tempting response is to sanitise it:
`filepath.Clean("/" + key)`.

That produces `/escaped.md`. Nothing has escaped the volume — the sanitisation
worked, in the sense it was written to work — and the object has silently left
the run's prefix. It is now somewhere it does not belong, under a name nobody
will connect to the run that wrote it.

So keys are **refused**, never repaired. There is one allow-list,
`runv1.ArtifactKey`, and it is called by both the controller's callback
handler and the backend's ingest.

One allow-list, deliberately, because two would be worse than one. A key that
one side accepts and the other refuses produces an object that is spooled,
forwarded, rejected and dropped — with the pod already gone and the result
unrecoverable. The shared constant is not code reuse for its own sake; it is
the thing that makes the two sides unable to disagree.

## The limits of this

An honest account has to name what the model does not cover.

**There is no filtering by hostname, and there cannot be.** NetworkPolicy
matches IP addresses, and FQDN-based policies are not available on every CNI.
An agent that can reach a permitted CIDR can reach any host inside it. The
default allows the public internet minus the private ranges — which is a real
boundary, and a coarse one. This is a known and accepted limitation, not an
oversight.

**The model provider and the forge are reachable by definition.** An agent
that can open a pull request can open a bad pull request, and an agent that
can push can push to any branch its token may write. The controls here are the
token's scope and the forge's branch protection, not the network.

**A wide-open token undoes most of this.** Everything above constrains what a
pod can reach. None of it constrains what a git token with organisation-wide
write access can do once the agent has it — and with a stored token, the agent
has it.

**Resource exhaustion is bounded, not prevented.** The quota and LimitRange
stop one run from taking a cluster down. They do not stop an agent from
burning its whole budget doing something useless. A pod with no
`ephemeralStorage` limit is bounded only by the LimitRange default, and one
that fills a node's disk shows up as unrelated pods being evicted — which is
a genuinely confusing failure to debug.

## Why failing loudly is part of the model

The `mcp-verify` phase proves the MCP servers came up before the agent starts.
If they did not, the run fails with exit 30.

It would be friendlier to continue without them. It would also be worse. An
agent missing the tools it was promised does not stop and say so — it
cheerfully does the wrong thing with what it has, and you pay for a full run
to discover that. An explicit refusal costs one pod start.

The same instinct runs through the whole entrypoint. `validate` fails before
anything costs money. A prompt whose digest does not match never reaches the
model. A spec the cluster would silently prune is refused rather than run,
because a run with a quietly dropped setting is worse than a run that did not
happen.

## Related

- [About the architecture](architecture.md)
- [How to give runs a git token and a model key](../how-to/provide-run-credentials.md)
- [Credentials and the key encryption key](credentials-and-the-key-encryption-key.md)
