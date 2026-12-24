# sandbox-lab

A small, E2B-shaped sandbox control plane, built to learn agent infrastructure by deciding, breaking and
measuring: an API that gives AI agents their own isolated computer (Docker first, then smolvm and Firecracker microVMs, on Kubernetes and AWS),
keeps working when things crash, and knows its own limits.

**Focus:** sandbox lifecycle failures: what happens to an agent's processes, its leftovers and its state when
things crash, hang or restart.

**Who did what:** design decisions, predictions, experiments and analysis by Ritika Gupta; code written by
Claude (Anthropic) to her decision records in `decisions/`.

## Findings

Each row was measured on one Mac (Apple silicon, Docker Desktop).

| What we found | Number | Module | Command | Code used |
| --- | --- | --- | --- | --- |
| When the API crashes, its sandboxes keep running and nobody can delete them through it | 5 of 5 still running; the restarted API listed 0 and answered 404 to a delete (1 run) | L0 | `python3 modules/L0-what-is-a-sandbox/break_kill_api.py` | [`1ae944c`](https://github.com/RitikaxG/sandbox-lab/tree/1ae944c) |
| Creating a sandbox through Docker's SDK is faster than through the `docker` command | median 100 ms vs 128 ms (50 runs each) | L0 | `python3 modules/L0-what-is-a-sandbox/measure_create.py 50 docker`, then `docker-cli` | [`f767d02`](https://github.com/RitikaxG/sandbox-lab/tree/f767d02) |
| A smolvm microVM takes longer than a Docker container to start, run one command and be removed | median 234 ms Docker; smolvm 714 ms from a packed file, 791 ms by branching a running machine, 1,785 ms from an image (10 runs each) | L0 | `python3 modules/L0-what-is-a-sandbox/measure_smolvm_ways.py` | [`00ec43a`](https://github.com/RitikaxG/sandbox-lab/tree/00ec43a) |
| When the caller disconnects, the API notices and stops the command | noticed in 1.0–1.3 ms, stopped in 67–86 ms (3 runs) | L1 | `python3 modules/L1-commands-and-processes/break_disconnect.py` | [`7d01324`](https://github.com/RitikaxG/sandbox-lab/tree/7d01324) |
| A child process started with `setsid` survives the kill that stops its command | still running in 3 of 3 runs, and reported as a leftover | L1 | `python3 modules/L1-commands-and-processes/break_setsid.py` | [`7d01324`](https://github.com/RitikaxG/sandbox-lab/tree/7d01324) |
| Without a process limit, one sandbox's fork bomb freezes Docker for every sandbox | no answer from Docker for about 12 minutes, until a restart; with a limit of 1,000 processes, `docker ps` answered in 129 ms (1 run each) | L1 | `python3 modules/L1-commands-and-processes/break_forkbomb.py --pids-limit 1000` (`0` = no limit: **freezes Docker**) | [`7d01324`](https://github.com/RitikaxG/sandbox-lab/tree/7d01324) |
| A CPU cap protects the neighbours of a busy sandbox | a neighbour's command took 5.6–5.7× as long with no cap, 1.2–1.3× with a cap of 2 CPUs (3 runs each) | L1 | `python3 modules/L1-commands-and-processes/check_cpu_neighbour.py` (`--no-cap` for the first) | [`3ba6a8e`](https://github.com/RitikaxG/sandbox-lab/tree/3ba6a8e) |
| Postgres's Repeatable Read doesn't enforce "at most 3 sandboxes per user" | two creates at once: 4 sandboxes, no error (1 run) | L2 | `python3 modules/L2-state-that-survives/isolation_levels.py` | `main` |
| After Postgres refuses a write (error `40001`), retrying only the write loses the other request's update | balance 6 instead of 3, no error; retrying from the read gives 3 (1 run each) | L2 | `python3 modules/L2-state-that-survives/isolation_levels.py` | `main` |

Run each command from the repo root, with the code at the commit in the last column. The API has needed Postgres since L2, so the L0 and L1
scripts that start it don't run unchanged on `main`.

## The same failures in real projects

The failures measured here also show up in the open-source sandbox tools I contribute to.

| Failure | In this lab | In a real project |
| --- | --- | --- |
| A child process outlives the command that started it | a `setsid` child survives the kill in 3 of 3 runs | A timed-out command in smolvm didn't return on time while an escaped child held its output. Fix merged: [smolvm#2047](https://github.com/smol-machines/smolvm/pull/2047) |
| A failure leaves something behind | the API crashes and leaves 5 sandboxes running | A smolvm run that failed before its VM started left its data folder behind. Fix merged: [smolvm#1996](https://github.com/smol-machines/smolvm/pull/1996) |
| Acting on a check that is no longer true | two creates both count 2 sandboxes, and both add one | Cancelling one Cua create deleted another create's running sandbox. I reported it and proposed the fix: [cua#10086](https://github.com/trycua/cua/issues/10086); the maintainers wrote and merged it: [cua#10221](https://github.com/trycua/cua/pull/10221) |

**Articles**
- [My sandbox said "stopped". The process was still running](https://medium.com/@ritikaxg/my-sandbox-said-stopped-the-process-was-still-running-db3a23c9b406)
- [What actually happens when you create a sandbox for an AI agent](https://medium.com/@ritikaxg/what-actually-happens-when-you-create-a-sandbox-for-an-ai-agent-448583c50a71)
- [How does a coding agent actually get into your browser?](https://medium.com/@ritikaxg/how-does-a-coding-agent-actually-get-into-your-browser-c0a3d5eb46db)

## How each module works

1. See it: look inside a real system first.
2. Question: the failure this module is about.
3. Learn the options from the best sources (`modules/*/sources.md`).
4. Decide: a decision record in `decisions/`.
5. Build (Claude), then a decision review (Ritika).
6. Predict, then break: predictions are written before every experiment (`modules/*/predictions.md`).
7. Measure, then scale it on a simulated runtime.
8. Flip the decision and measure the option that was rejected.
9. Postmortem in `postmortems/`.

## Modules

| # | Module | Status |
| --- | --- | --- |
| L0 | What is a sandbox? | done ([notes](modules/L0-what-is-a-sandbox/), [postmortem 001](postmortems/001-api-crash-leaves-orphans.md)) |
| L1 | Commands and processes | done; some fixes from its postmortem still to build ([notes](modules/L1-commands-and-processes/), [postmortem 002](postmortems/002-commands-that-dont-stop-cleanly.md)) |
| L2 | State that survives | in progress ([notes](modules/L2-state-that-survives/)) |
| L3 | Reconciler, leases, cleanup | — |
| L4 | Kubernetes: the reconciler becomes a controller | — |
| L5 | Observability, load, alerts, on-call | — |
| L6 | Warm pools, cold start, snapshots | — |
| L7 | MicroVM isolation: smolvm and Firecracker | — |
| L8 | Desktop sandbox, an agent, evals, transcripts | — |
| L9 | Tenants and auth | — |
| L10 | Nodes and scheduling at scale | — |
| L11 | Real cloud: Terraform, autoscaling, drain | — |
| L12 | Durable runs and deploys | — |

Raw numbers from L0 and L1 are in `results/`, one file per experiment; L2's so far are in its notes.
