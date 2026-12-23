# PRD: Cross-node orchestration for the govern mesh

- **Status:** Draft for review
- **Date:** 2026-06-09
- **Owner:** iggy
- **Related:** `MESH.md`, `docs/adr/0001-masterless-mesh-with-libp2p.md`,
  `docs/adr/0002-closed-mesh-membership-and-operator-auth.md`

> **Update 2026-11-21 — read with ADR 0002.** The mesh foundation this PRD builds on is
> being reworked. Where this document conflicts with ADR 0002, ADR 0002 wins:
>
> - **Target resolution (§5.1, §6.1):** the conductor resolves targets from the local
>   **membership table** (hostnames, PeerIDs, roles, fact summary) instead of broadcasting
>   a `facts` query first. Full-fact selectors can still query targets over RPC.
> - **Open question 3 (fact path stability):** answered by **roles** in member and
>   admission records — the stable, Salt-grain-like alias layer.
> - **Dispatch (§5.3):** targeted RPC becomes the *only* dispatch path for the whole mesh,
>   not just orchestration; GossipSub carries membership only.
> - **Async endpoints / RunID (§6.6):** built on ADR 0002's job IDs (its phase 3, now
>   implemented: `StartJob`/`QueryJob`, `mesh job …`). Steps can start jobs async and poll
>   them; probes can use `JobOptions{Follow: true}`.
> - **Security (§10, Phase 6):** operator-signed commands and admission control move to
>   the foundation (ADR 0002 phase 2). Orchestration steps are signed by the operator key
>   that started the run.
> - **Reboot/rejoin (§7):** the persisted membership table plus connection maintenance
>   makes "PeerID left and came back" directly observable, easing `wait_for_rejoin`.
> - **Scale:** the fleet is < 25 nodes; ignore hundreds–thousands caveats.

## 1. Summary

Add **orchestration** to the govern mesh: the ability to run an ordered,
health-gated sequence of steps (apply laws, run commands, eventually reboot)
across many nodes — one at a time, in groups, or all at once — with the run
pausing between steps until targeted nodes report healthy, and aborting (by
default) when too many fail.

The driving use-case: an operator with a 15+ node homelab wants to push updates
and roll restarts across the fleet without taking everything down at once and
without babysitting each box. SaltStack's `orchestrate` runner and Kubernetes
rolling-update/readiness-probe semantics are the reference points.

This is explicitly **not** a one-shot feature. It is phased (§9). v1 delivers
on-demand, single-node-conducted, health-gated rolling applies/exec. Scheduling
and event triggers are deferred but the design reserves clean seams for them.

## 2. Goals

- Define orchestrations declaratively (YAML, consistent with laws files).
- Sequence steps with three rollout strategies: **one-at-a-time**, **in groups
  (batches / `maxUnavailable`)**, and **all-at-once**.
- Steps can: **apply specific laws**, **apply all laws**, or **run an exec
  command**. (Reboot is modeled but its rejoin handling is post-v1 — §7.)
- **Health gating** between steps using both **built-in signals** (step applied
  cleanly; node reachable) and **user-defined probes** (script/command run over
  RPC, k8s-readiness-style, with timeout + retries).
- **Target selection** by `all`, hostname, PeerID, **and arbitrary facts**
  (distro family, etc.) — fact targeting is new (§6.1).
- **Configurable failure policy** per orchestration: `halt` (default),
  `continue`, or a `maxFailures`/canary threshold.
- Run **on demand** as a one-off (named orchestration or ad-hoc).
- **Conductor is the initiator node**, and run state is **persisted so a run
  survives a conductor restart and can resume**.
- Preserve the masterless model: no leader, no quorum, no shared cluster state.
  Any node can conduct; the conductor holds authority only over the run it
  started, only while it runs.

## 3. Non-goals (v1)

- **Scheduling / cron.** Deferred (§9 Phase 4). v1 must not paint us into a
  corner: a one-off run is just "fire this orchestration now," which is exactly
  what a scheduler would later invoke. No distributed scheduler is built now.
- **Event-driven triggers** (e.g. "kernel package updated → roll reboots").
  Deferred (§9 Phase 5); the orchestration object and trigger seam are designed
  with it in mind.
- **Reboot-and-rejoin as a first-class gate.** Out of scope for v1 per decision,
  but see §7 — the engine is built so it drops in as the first fast-follow.
- **Shipping law content to nodes.** v1 assumes laws are already present on each
  node's disk (synced by git/rsync/whatever you already do), exactly like
  `mesh apply --files` today.
- **Strong consistency / multi-conductor coordination.** Two operators starting
  conflicting runs is an operator-discipline problem in v1 (§11 lists a guard).

## 4. Background: what exists today

From `pkg/mesh` and the ADR:

- **Transport:** libp2p host, stable Ed25519 PeerID, Noise/TLS. (`host.go`)
- **Two dispatch styles** (`service.go`):
  - **Broadcast** over GossipSub `govern/commands/v1`, results collected on
    `govern/results/v1` by command ID until a timeout.
  - **Targeted RPC** over direct streams `/govern/rpc/1.0.0` (request/reply).
- **Command model** (`types.go`): `Command{ID,Type,Payload,Target,Origin,...}`
  with types `exec`, `facts`, `apply_laws`. `Target{Hostnames,PeerIDs,All}`,
  evaluated **locally** by each receiver against its own identity.
- **Control socket** (`http.go`): localhost HTTP; the CLI POSTs a command, the
  node fans out. `Client` wraps it.
- **CLI** (`cmd/mesh-commands.go`): `status`, `nodes`, `exec`, `facts`, `apply`.
- **Laws** (`pkg/laws`): `ParseFiles(path)` returns a topo-sorted dependency
  graph of `LawNode`s; each `Law.Ensure(dryRun bool) error` is idempotent.
- **Facts** (`pkg/facts`): `facts.Facts` struct (Hostname, Distro{Family,...},
  Network, Storage, Services, Ceph, hardware, …).

Key gaps orchestration must fill:

1. **No sequencing / no run state.** Everything is fire-and-forget, one command,
   collect-until-timeout. Orchestration is the inverse: ordered, stateful,
   gated. This is the central design tension (§5).
2. **No fact-based targeting.** `Target` is hostname/PeerID/all only.
3. **No health/readiness concept.** `CommandResult.Success` exists, but there is
   no probe abstraction or "wait until healthy."
4. **No authorization.** Any mesh member can already broadcast executable
   commands (ADR open item). Orchestration *amplifies* this risk (§10).

## 5. Design overview

### 5.1 The conductor (initiator node, persisted + resumable)

When you launch an orchestration, the node you launch it on becomes the
**conductor for that run**. The conductor:

1. Resolves the orchestration spec (named file on disk, or ad-hoc).
2. Resolves the **target set** by querying facts across the mesh (existing
   `facts` broadcast) and evaluating selectors (§6.1).
3. Walks steps in order. For each step, partitions targets into **waves**
   per the rollout strategy (1 / batch-size / all).
4. For each wave: dispatches the step (targeted RPC — see §5.3), collects
   results, then runs the **health gate** (§6.3) against that wave's nodes,
   retrying/​waiting per the probe config.
5. Applies the **failure policy** (§6.4) to decide proceed / halt / continue.
6. Persists run state to its data dir after every state transition (§5.2) so a
   crash/restart resumes rather than restarts.

This keeps the mesh masterless: the conductor is just a node running a loop over
RPCs; it holds no authority beyond the run it started, and the authority
evaporates when the run ends. Any node can conduct; nothing is elected.

### 5.2 Run state & persistence

A run is identified by a `RunID` (UUID). State lives under
`<data-dir>/orchestrations/runs/<RunID>.json` (atomic write: temp + rename),
written after each transition. Shape (illustrative):

```
RunState {
  RunID, OrchestrationName, StartedAt, UpdatedAt
  Spec            (the resolved orchestration, inlined for reproducibility)
  TargetSet       []NodeRef   // PeerID+hostname snapshot at resolve time
  Phase           pending|running|paused|succeeded|failed|aborted
  CurrentStep     int
  Steps []StepState {
     Name, Status, Waves []WaveState {
        Nodes []NodeRef
        Dispatch  map[PeerID]CommandResult
        Health    map[PeerID]HealthResult
        Status    pending|dispatched|healthy|failed
     }
  }
  Failures []{ PeerID, Step, Reason }
}
```

On startup the conductor scans for runs in `running`/`paused` and offers to
resume (or resumes automatically if launched with `--resume <RunID>`). Resume is
**idempotent-by-design**: re-dispatching an `apply_laws` step is safe because
`Ensure` is idempotent; re-dispatching an `exec` step is at-most-once-ish and
flagged as such (the operator opts in via `exec.idempotent: true` or accepts
re-run on resume). This is documented as a sharp edge, not hidden.

> **Why persist (vs. ephemeral initiator):** a 15-node rolling reboot can run for
> many minutes; an operator's SSH session or the conductor process dying
> mid-roll should not strand the fleet half-updated with no record of where it
> was. Persistence is the difference between "resume the roll" and "figure out
> by hand which 6 nodes already rebooted."

### 5.3 Why targeted RPC, not broadcast, for orchestration steps

Broadcast (GossipSub) is fire-and-forget fan-out with best-effort collection —
perfect for `mesh exec --all`, wrong for gated waves where the conductor must
know *exactly* which nodes did what before proceeding. Orchestration dispatches
each wave via **targeted RPC** (`Dispatch`) to the specific PeerIDs in that wave,
giving clean per-node request/reply. Broadcast is still used once up front to
gather facts for target resolution.

This also means orchestration largely **reuses existing transport** — the new
work is the conductor loop, the health/probe RPC, fact targeting, and the spec,
not a new network layer.

### 5.4 Component map (new vs. changed)

| Area | File(s) | New/Changed |
|------|---------|-------------|
| Orchestration spec types + parser | `pkg/orchestrate/spec.go` | new |
| Conductor engine (waves, gating, policy, persistence) | `pkg/orchestrate/engine.go`, `state.go` | new |
| Health probe execution (node side) | `pkg/mesh` new command type `health_check` | new |
| Fact-based target matching | `pkg/mesh/types.go` `Target` + `matchesTarget` | changed |
| Control socket endpoints (`/orchestrate/*`) | `pkg/mesh/http.go` + client | changed |
| CLI `govern orchestrate …` | `cmd/orchestrate-*.go` | new |
| Apply-all-laws support | `pkg/mesh` `apply_laws` payload (`all: true` / dir) | changed |
| Docs | `ORCHESTRATION.md`, ADR 0002 | new |

The engine lives in a **new `pkg/orchestrate`** package (not `pkg/mesh`) so the
mesh stays a transport/primitive layer and orchestration is a consumer of it —
mirroring how `laws` and `facts` are consumed, not entangled.

## 6. Detailed design

### 6.1 Targeting (new: facts)

Extend `Target` (`types.go`) with a fact selector, still evaluated **locally** by
each node against its own `facts.Facts` (no central inventory — preserves the
masterless property):

```yaml
target:
  all: false
  hostnames: [web1, web2]      # existing
  peer_ids: [12D3Koo...]       # existing
  facts:                       # NEW — all must match (AND)
    - path: Distro.Family      # dotted path into facts.Facts
      op: eq                   # eq | ne | in | matches (regex) | exists
      value: debian
    - path: Services.Names
      op: in
      value: docker
```

- Matching is implemented by reflecting over `facts.Facts` by dotted path. A
  small, well-tested resolver; unknown paths fail closed (no match) with a
  logged warning.
- Hostname remains a fact (`Facts.Hostname`); `hostnames:` is kept as ergonomic
  sugar (and matches today's behavior) rather than forcing `facts:` for the
  common case.
- The conductor resolves the concrete PeerID set by broadcasting a `facts` query
  and evaluating selectors **conductor-side** too, so it knows the wave
  membership up front. (Receivers still re-check on receipt as defense in depth.)

### 6.2 Orchestration spec (YAML)

Lives alongside laws (e.g. `orchestrations/*.yaml`). Example — the motivating
rolling kernel update + reboot:

```yaml
---
orchestration:
  name: rolling-kernel-update
  # default failure policy for all steps unless overridden
  on_failure: halt            # halt | continue | { max_failures: N } | { max_unavailable: "20%" }
  target:                     # default target for steps that don't override
    facts:
      - { path: Distro.Family, op: eq, value: debian }

  steps:
    - name: update-packages
      action: apply_laws       # apply_laws | apply_all_laws | exec
      laws: [laws/packages.yaml]
      rollout: { mode: batch, size: 3 }   # one_at_a_time | { batch, size|percent } | all_at_once
      health:
        builtin: true          # step applied without error + node reachable
        probe:                 # optional user-defined readiness probe
          command: /usr/local/bin/healthcheck.sh
          timeout: 60s
          retries: 5
          interval: 10s

    - name: reboot-if-needed       # POST-v1 rejoin handling (see §7); v1 can exec it
      action: exec
      exec: { command: /sbin/needs-reboot-and-do-it.sh, idempotent: true }
      rollout: { mode: one_at_a_time }
      on_failure: halt
      health:
        # v1: best-effort — node reachable again within timeout.
        # v2: wait_for_rejoin: true  (PeerID leaves then reappears) + probe
        probe: { command: /usr/local/bin/healthcheck.sh, timeout: 300s, retries: 30, interval: 10s }
```

Spec notes:
- `action: apply_all_laws` applies the node's full laws directory (requires the
  node-side `apply_laws` to accept "all" — §6.5).
- `rollout` is per-step (a step can be all-at-once while another is
  one-at-a-time). `percent` rounds up, min 1.
- `health.builtin` defaults true; `health.probe` is optional.
- `on_failure` cascades: step overrides orchestration default.
- Reuses the existing template/sprig + facts rendering pipeline so probes/exec
  bodies can reference facts, consistent with laws and `scripts.yaml`.

### 6.3 Health gating

After a wave's step is dispatched and results collected, the conductor evaluates
health **per node** before counting the wave done:

1. **Built-in** (if `builtin: true`): the dispatched `CommandResult.Success` is
   true, AND the node is currently reachable in the mesh (peerstore /
   connectedness check, or a cheap ping RPC).
2. **Probe** (if set): conductor sends a new `health_check` command (new
   `CommandType`, §6.5) over RPC to the node; the node runs the probe
   command/script and returns exit status + output. Conductor retries up to
   `retries` every `interval` until success or `timeout`.

A node is **healthy for the wave** only if all configured checks pass. The wave
completes when all its nodes are healthy (or the failure policy fires).

This is the k8s readiness-probe analog the user asked for, scoped to "is this
node OK enough that I'll move to the next one."

### 6.4 Failure policy

Per §2 decision — configurable, default `halt`:

- `halt` (default): on the first node that fails its step or health gate, stop
  dispatching new waves; mark run `failed`; leave already-done waves done; record
  exactly where it stopped (resumable after a fix).
- `continue`: record the failure, keep going. Report all failures at the end.
- `{ max_failures: N }` / `{ max_unavailable: "20%" }`: canary/threshold — keep
  going until cumulative failures exceed the bound, then halt. Mirrors a k8s
  rolling update's `maxUnavailable`. Percent is of the resolved target set.

Failures are always recorded in run state and surfaced in `orchestrate status`.

### 6.5 Node-side command additions (`pkg/mesh`)

- **New `CommandType "health_check"`** with `HealthCheckPayload{Command, Args,
  Shell, Timeout}` → runs the probe locally, returns exit code + stdout/stderr
  (reuses the exec machinery). Re-checked against `Target` like any command.
- **`apply_laws` extended**: `ApplyLawsPayload` gains `All bool` and/or
  `Directory string` so "apply all laws" doesn't require enumerating files. When
  `All`, the node applies its configured laws directory (a node-local config
  setting — default path, overridable in `mesh start`).
- These remain ordinary mesh commands; orchestration is the only thing that
  *sequences* them. A node with no orchestration concept at all still answers
  them — keeping node-side logic thin.

### 6.6 Control socket & CLI

New control-socket endpoints (localhost, `http.go`):

- `POST /orchestrate/run` — body: resolved spec + options; starts a run, returns
  `RunID`. Conductor runs the engine in a goroutine; the call can return
  immediately (async) with `RunID`, and the CLI polls — important because runs
  outlive a 30s timeout.
- `GET  /orchestrate/runs` — list runs (from persisted state).
- `GET  /orchestrate/runs/{id}` — full run state / progress.
- `POST /orchestrate/runs/{id}/abort` — request abort (finishes in-flight wave,
  then stops).
- `POST /orchestrate/runs/{id}/resume` — resume a paused/interrupted run.

CLI (`cmd/orchestrate-*.go`, new `govern orchestrate` parent):

```
govern orchestrate run   --file orchestrations/rolling-kernel-update.yaml [--dry-run]
govern orchestrate run   --name rolling-kernel-update          # from a known dir
govern orchestrate list
govern orchestrate status <RunID>            # progress, per-wave, per-node
govern orchestrate watch  <RunID>            # stream/poll until terminal
govern orchestrate abort  <RunID>
govern orchestrate resume <RunID>
```

`--dry-run` propagates to `apply_laws` (laws already support dry-run / `pretend`)
and short-circuits exec/reboot steps to "would run," so an operator can preview a
roll. Consistent with `mesh apply --dry-run`.

## 7. The reboot caveat (explicit)

The user's **immediate goal** is rolling reboots, but reboot-and-rejoin handling
is **out of v1 scope** by decision. These are in tension. The resolution:

- v1 **can** sequence reboots: model the reboot as an `exec` step with
  `one_at_a_time` rollout and a `probe` that only succeeds once the node is back
  and ready. Best-effort: the conductor's RPC to the rebooting node will fail
  during downtime; the probe's retry/interval loop naturally waits for it to
  answer again. This *works* but can't cleanly distinguish "still rebooting"
  from "failed to come back" except by timeout.
- v2 adds **first-class rejoin detection**: `wait_for_rejoin: true` watches the
  node's PeerID leave the mesh and reappear (liveness) before running the
  readiness probe. This requires `govern mesh start` to run as a persistent
  service (systemd) on each node so the PeerID returns automatically.

**Design implication for v1:** build the health gate's retry/timeout loop and the
`health_check` RPC now (they're needed anyway), and keep the probe interface
stable so `wait_for_rejoin` is an additive flag — no engine rework. The PRD
deliberately avoids any v1 choice that would make rejoin detection a rewrite.

## 8. Masterless integrity check

| Masterless property | How orchestration preserves it |
|---------------------|-------------------------------|
| No leader / no election | Conductor = whoever you launched the run on; not elected, not privileged outside its run. |
| No shared cluster state | Run state is private to the conductor's disk, not replicated or authoritative for the mesh. |
| Selectors evaluated locally | Fact targeting re-checked on each receiver; conductor-side resolution is just an optimization. |
| Any node can do it | Any node can conduct any run; nodes only need the laws/probes present locally. |
| Degrades gracefully | Unreachable target nodes are failures under the policy, not quorum blockers. |

ADR 0002 will record this so the orchestration/​masterless reconciliation is
documented like the libp2p decision was.

## 9. Phasing / milestones

**Phase 0 — Foundations (small, unblock everything):**
- Fact-based `Target` selectors + resolver + tests (§6.1).
- `health_check` command type; `apply_laws` "all/directory" (§6.5).
- Async control-socket endpoints scaffold + `RunID`.

**Phase 1 — Core engine (the heart):**
- `pkg/orchestrate` spec parser + `RunState` + atomic persistence.
- Conductor loop: steps → waves (all three rollout modes) → dispatch via RPC →
  collect.
- Failure policy (`halt`/`continue`/threshold).
- `govern orchestrate run/list/status` CLI; `--dry-run`.

**Phase 2 — Health gating:**
- Built-in reachability + result gate.
- User-defined probes with timeout/retries/interval.
- `watch` UX.

**Phase 3 — Resilience:**
- Resume-after-conductor-restart; `abort`; resume idempotency edges documented.
- ADR 0002.

**Phase 4 — Scheduling (future, seam reserved):**
- One-offs already exist (`run`). Add external-trigger ergonomics (systemd
  timer/cron invoking `orchestrate run`) and *then*, if wanted, an in-mesh
  scheduler. No distributed scheduler is committed here.

**Phase 5 — Event triggers (future):**
- e.g. "kernel package updated → roll reboots." The orchestration object is the
  unit a trigger fires; the trigger source (fact-change watch, package hook) is
  designed later against the stable `orchestrate run` entry point.

**Phase 6 — Authorization (cross-cutting, see §10):**
- Should land no later than when orchestration is used outside a fully trusted
  LAN; tracked with the existing ADR open item.

## 10. Security

Orchestration **amplifies** the existing unauthenticated-command risk (ADR open
item, `MESH.md` §Security): a single dispatched step can now apply laws or run
commands across the fleet in sequence. Mitigations:

- v1 inherits the current posture: **only run a mesh among trusted hosts; keep
  the control socket on localhost.** Documented prominently.
- Orchestration makes the **trusted-initiator allowlist / signed commands** work
  (already the planned next mesh step) more urgent. Recommend prioritizing it
  alongside Phase 1–2, and at the latest before any multi-site/untrusted use.
- Health probes and exec steps run arbitrary commands as the govern process
  user — same trust model as `mesh exec` today; no new privilege, but now
  conductor-driven. Note in docs.

## 11. Open questions

1. **Concurrent runs / conflicting conductors.** Two operators rolling the same
   nodes simultaneously. v1 guard: a node refuses a second orchestration-step
   command type while one is in-flight for it? Or purely operator discipline +
   `orchestrate list` visibility? (Leaning: soft per-node "busy" advisory, not a
   hard lock, to stay masterless.)
2. **Where do orchestration specs live / how discovered by `--name`?** A
   convention dir (`orchestrations/` next to laws) vs. an explicit config path.
3. **Fact path stability.** Targeting on dotted `facts.Facts` paths couples specs
   to the facts struct shape. Acceptable? Or introduce named/tagged "grains"
   (Salt-style) as a stable alias layer later?
4. **`max_unavailable` percent semantics** across multi-step runs — per-step or
   whole-run budget? (Leaning per-step, like k8s per-rollout.)
5. **Exec idempotency on resume** — is `idempotent: true` opt-in enough, or do we
   need per-node "already ran this step" receipts in run state to truly skip on
   resume? (Leaning: receipts in `WaveState` make resume exact; worth the cost.)

## 12. Acceptance / definition of done (v1 = Phases 0–3)

- An operator can write `rolling-kernel-update.yaml`, run
  `govern orchestrate run --file …`, and watch laws apply to debian-family nodes
  3 at a time, gated by a readiness probe, halting if >N fail.
- Killing the conductor mid-run and restarting it resumes the roll from the last
  completed wave.
- `--dry-run` previews the whole roll without changing anything.
- Targeting by facts, hostname, peer, and all is covered by tests.
- `go build ./...` + `go vet ./...` clean; engine logic unit-tested; a 2–3 node
  live smoke test documented like ADR 0001's.
```
