# About waiting for child runs

An agent can start other agents with `run_agent` and then needs what they found.
There are two ways to wait for them.

**In the pod.** `get_run_result` with `wait_seconds` holds the call until the
other run ends. The agent keeps everything it knows, and goes on from where it
was. While it waits, its pod holds a slot on the cluster and its own timeout runs.

**By ending.** `schedule_agent` with `wait_for_runs` writes down what is left to
do and which runs to wait for, and the agent finishes. A new run starts with that
text when those runs are done. Nothing is held in between: the join point is a
row in the database.

The second way exists because of what the first does under load. A cluster has a
fixed number of slots. If every one of them is held by a run that waits, the runs
waited for stay queued, and nothing moves until the waiting ones time out.

## It is exec, not wait

The nearest thing in Linux is not `wait()`, after which a process goes on with its
memory intact. It is a process that replaces itself: the continuation is a new
run, with a new pod, a fresh clone and no memory of the conversation. What it has
is the prompt its parent wrote, the parent's [notes](run-notes.md), whatever was
pushed, and the results of the runs it waited for.

So it has a price. The new run reads the task and the repository again. For
children that take a few minutes, waiting in the pod is usually cheaper and gives
a better answer. For children that take an hour, or that may sit in a queue,
ending is the better way. That is a judgement about the work, so it is left to the
agent and to the role's instructions, and neither way is forced.

There is no signal when a child ends, as there would be in Linux. The control
plane looks at the state of the runs every few seconds. A signal can arrive
before anybody listens for it; a state that is read again cannot be missed.

## What "done" means

A run is done when it has ended, in any status, and its result has been
collected. A failed child does not stop the continuation: it is told the status
and decides what to make of it.

A child may hand on its own work the same way. It then ends `Succeeded` in a
minute, with its task hardly begun. So the wait follows the work and not the run:
the child is done when whatever continues it is done too.

The continuation also waits for its own parent to end. It takes the parent's
place, and two runs working on one task in one repository is what this must never
become.

If the wait takes longer than `give_up_after_seconds`, a day by default, the
continuation starts with what there is and is told which runs are not finished.
Waiting for a lock behaves differently, and expires, because there the thing
waited for is still in use. Here the results that did arrive have been paid for.

## What the continuation may read

An agent reads its own run and the runs it started. The continuation did not start
the runs it waited for, its parent did, so it is given exactly those, and whatever
continued them. It is not given the parent's other children. It can read them and
nothing else: it cannot cancel them.

The platform puts their ids, roles and statuses in front of its prompt, and not
their answers. An answer is text written by a model that may have read a hostile
repository. The agent fetches it as a tool's result, which is where data belongs.

## Limits to plan for

- **Depth.** Each continuation is one level deeper than its parent. With the
  chart's `maxRunDepth` of 4, a loop of "do, review, fix" reaches the limit after
  four hand-offs.
- **Children.** The continuation is one of the parent's children, 10 by default,
  and its place is taken when it is saved. A parent that starts ten runs cannot
  defer.
- **The queue.** The continuation queues like any run, with its parent's priority.
- **Agents that wait in the pod still can.** The deadlock above goes away only as
  far as roles are told to wait by ending.

## The parent's status

The parent ends `Succeeded`, which
[means only that it exited 0](what-succeeded-means.md). Every read of it carries
`continued_by`, and its page in the UI shows the hand-off. A schedule with the
`Forbid` policy counts the handed-on work as the run it came from, so it does not
start a second copy while the first is still waiting.
