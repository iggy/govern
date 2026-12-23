# ADR 0002: Closed-mesh membership and operator-signed commands

- **Status:** Proposed
- **Date:** 2026-11-21
- **Supersedes (in part):** ADR 0001 — the discovery (Kademlia DHT + rendezvous) and
  dispatch (results over GossipSub) decisions, and its "authorization later" stance.
  ADR 0001's transport choice (go-libp2p) **stands**.

## Context

The libp2p mesh from ADR 0001 "sort of works" but is painful to start: nodes must come up
in the right order, and a restarted seed can partition the mesh. A review on 2026-11-21
reproduced this with a 4-node localhost run, with mDNS patched out to mimic nodes on
separate subnets:

| Observation | Cause |
|-------------|-------|
| Seed node listed **0 peers**; joiners knew only the seed | `dht.ModeAuto` starts every node as a DHT *client* and only switches to server when AutoNAT reports public reachability. On private addresses nobody serves the DHT, so rendezvous advertise/find returns nothing. The DHT also speaks the public IPFS `/ipfs/kad` protocol. |
| Targeted RPC between two joiners: `no addresses` | Addresses are only resolvable via that same (empty) DHT. |
| Broadcast still worked | Only because the seed relayed GossipSub messages. |
| Seed restarted → alone forever; node started while seed was down → alone forever | Bootstrap is dialed once at startup; no retry, no persisted peers. |
| Every broadcast took the full timeout | No notion of who *should* answer, so collection can't finish early. |

The earlier 2-node smoke test passed because mDNS found the peers on one host.

Other problems found:

- Results return over GossipSub to **every** node (O(N²)); outputs over the 1 MiB GossipSub
  limit are silently dropped.
- `facts` includes the daemon's full environment (`os.Environ()`), sent to whoever asks —
  and on broadcast, to every node.
- No admission or authorization: with mDNS auto-join, any `govern mesh start` on the LAN
  (or anything reaching a public listen port) can run commands as root on every node.
- `--rendezvous` does not isolate meshes; the mDNS tag is hardcoded.

### Updated constraints (supersede ADR 0001's)

- **Fleet:** a homelab LAN behind one home NAT plus a couple of public VPSes —
  **fewer than 25 nodes**. Hundreds–thousands is not a target.
- **No VPN/overlay** (WireGuard, Tailscale, Nebula) is run today, and requiring one is
  undesirable. NAT handling must stay inside govern.
- **Commands come from the owner**, from a *subset* of machines — not one machine and not
  every node.
- **Node-to-node shared state** (e.g. templating `ceph.conf` from which nodes are mons) is
  wanted eventually; a static list is acceptable meanwhile.
- Unchanged: single pure-Go binary, no broker, masterless, mandatory encryption.

## Decision

### Keep go-libp2p as the transport

Without an overlay, VPSes cannot reach homelab nodes behind the home NAT. memberlist/SWIM
requires every member to probe every other directly, so it fails in this topology.
libp2p remains the only pure-Go option that relays without a control plane. ADR 0001 chose
the right library; it configured it for the public IPFS network instead of a small closed
fleet.

The topology is the easy NAT case: homelab nodes can always dial out to VPSes, LAN nodes
reach each other directly, and VPSes relay for everything else (e.g. an operator laptop
off-site). Hole punching (DCUtR) stays enabled as an optimisation, never a dependency.

### 1. Membership table (replaces DHT + rendezvous)

- Each node publishes a **member record**, signed with its own libp2p identity key:
  PeerID, hostname, listen/relay addresses, roles, a small fact summary, govern version,
  sequence number, timestamp.
- Nodes exchange **full tables on connect** (anti-entropy; trivially small at < 25 nodes)
  and push updates over a GossipSub topic, with a periodic heartbeat.
- The table is **persisted** to `<data-dir>/members.json`. On restart every known member is
  a seed; configured seeds are only needed by a brand-new node.
- **Full-mesh connection maintenance:** every node tries to stay connected to every member,
  retrying with backoff forever; member connections are protected in the connection manager.
- Membership ≠ liveness: offline members stay in the table (marked unreachable with
  last-seen), so derived data such as "the ceph mons" doesn't flap during a reboot.
- Kademlia DHT, rendezvous advertisement and AutoNAT-driven DHT mode are **removed**.
  mDNS stays as an optional LAN accelerator using a cluster-specific tag.

### 2. VPSes as relays, with raised limits

- Public nodes run the circuit-relay v2 service; NAT'd nodes use AutoRelay with the known
  public members as static relays.
- libp2p's default relay limits (verified in v0.48: **2 minutes / 128 KiB per relayed
  connection**) would truncate facts and command output. Relays use raised limits
  (`relay.WithLimit` / `relay.WithInfiniteLimits()`) — safe only because of admission (§3).
- Govern protocols opt into limited (relayed) connections with
  `network.WithAllowLimitedConn`.

### 3. Admission: connection gater + operator-signed admission records

- A `libp2p.ConnectionGater` accepts only PeerIDs with a valid **admission record** — a
  statement "PeerID X is a member, with roles R", signed by a trusted operator key.
  Strangers cannot connect at all, which also stops public relays being open relays.
- Admission records travel in the membership table; anyone can relay them, nobody can
  forge them. Revocation is a signed revocation record handled the same way.
- **Not** libp2p's PSK private-network mode (`pnet`): it is incompatible with QUIC and
  WebTransport (verified in v0.48 — the transports refuse to start with a PSK).

### 4. Operator keys and signed commands

- Each operator machine has its own Ed25519 **operator key**, separate from its node identity.
  Nodes trust a configured list of operator public keys.
- Every command is signed by an operator key over (ID, timestamp, target, type, payload).
  Receivers verify the signature, reject timestamps outside a window, and keep a replay
  cache of command IDs.
- Because commands are self-authenticating, **any node may forward** one without being
  trusted: an off-site laptop can hand a command to a VPS that fans it out, and the VPS
  cannot alter it.
- Ordinary nodes hold no operator key, so a compromised node cannot command the others —
  a stronger property than a Salt master, whose compromise is total.
- This resolves ADR 0001's open item and the PRD's Phase 6, and moves auth into the
  foundation instead of the end.

### 5. Join flow

```text
govern mesh init                              # new node: create identity, print PeerID
govern mesh admit <peerid> --roles=ceph-mon   # operator machine: sign admission, print join token
govern mesh join <token>                      # new node: token = seed addrs + operator pubkeys + admission
```

Admission is gossiped to current members before the new node dials in, so the gater
already recognises it.

### 6. One dispatch path

- The initiator resolves targets **from the membership table** (hostnames, PeerIDs, roles,
  later fact selectors) and fans out over direct streams (`/govern/rpc/…`) with bounded
  concurrency. Results come straight back over the same streams.
- A dispatch completes when every resolved target has answered or timed out, and reports
  non-responders explicitly. No more waiting out the full timeout.
- GossipSub carries **only** membership traffic. The commands/results topics go away.
- Receivers still re-check the target as defence in depth.
- Long-running work gets a **job ID**; the CLI can return immediately and fetch or stream
  results later (needed by the orchestration PRD).

### 7. Shared state (later)

Every node holds every member's signed record, so law templates can read it, e.g.
`{{ range mesh.withRole "ceph-mon" }}…{{ end }}` — Salt's mine without a master. Roles come
from admission records (operator-assigned) and/or the node's own record (self-declared);
which one wins is settled when this is built.

## Consequences

**Positive**

- Start order stops mattering; seed restarts no longer partition the mesh.
- `mesh nodes` becomes accurate, and targeted RPC works between any two members.
- Broadcasts finish as soon as targets reply, with explicit non-responders.
- Closed membership plus signed commands: safe to run on public VPSes.
- Role targeting and (later) templating come almost free from the table.
- Less libp2p surface: no DHT, no rendezvous, no reliance on AutoNAT.

**Negative / open**

- Full-mesh connections and full-table sync are deliberately O(N²). Fine below ~100 nodes;
  revisit if the fleet ever grows that far.
- Operator key management is new: generation, storage, distribution of public keys, and
  revocation.
- Clock skew affects the replay window; it must be generous and documented.
- The libp2p dependency weight remains (about half of the ~150 linked modules; 50 MB binary).
- Exec over a relay depends on VPS bandwidth; acceptable at this scale.
- Laws are still assumed present on each node's disk (unchanged from the PRD's v1).

## Phasing

0. **Transport-independent fixes + tests:** remove `log.Fatal` from law code so a failed
   apply can't kill the daemon; stop shipping `Environ` in facts; have `Ensure` report what
   changed; fix parser crashes (`after:` entries without two `::`, missing deps, ignored
   `before:`, dependents of failed laws still running); make facts gatherable on demand
   instead of once in `init()`.
1. **Membership + connection maintenance + DHT removal + single dispatch path.**
2. **Operator keys, admission gater, join tokens.** Phases 1 and 2 ship together before any
   node listens on a public IP.
3. **Async jobs** — unblocks the orchestration PRD. *(done, see below)*
4. **Mesh data in law templates** (roles first, then fact summaries). *(done, see below)*

Phases 0–2 are implemented (2026-11-21), phase 4 on 2026-11-30. Phase 2 decisions made while building it:

- The **CLI** signs commands with the operator key; the daemon never holds it. Local
  execution through the control socket also requires a signature.
- Operator keys are stored as a plain 0600 file (`~/.govern/operator.key`).
- Trust roots come from the join token; further operators are added/revoked mesh-wide by
  operator-signed records. Revocations (of nodes or operators) are permanent and count even
  if their issuer is revoked later (fail-safe); revoking an operator drops what it vouched for.
- Roles come only from admission records (no self-declared roles), and targets can select
  by role (`--role`).
- The replay cache is in memory; the clock window is ±10 minutes.

Phase 3 is implemented (2026-11-21). Decisions made while building it:

- **Targets run jobs detached.** Every accepted command runs as a job named by the command
  ID, independent of the stream that delivered it, so a dropped stream or a restarted
  dispatcher doesn't lose it. The dispatching node keeps its own record of which members
  were targeted and what each last reported. There is one protocol, `/govern/job/1.0.0`
  (start or query, then a stream of events), replacing `/govern/rpc/2.0.0`.
- **Persisted on disk** on both sides (`<data-dir>/jobs/run/` with an output log,
  `<data-dir>/jobs/dispatched/`), kept for 30 days by default (`--job-retention`). Jobs
  running when a node stops are marked `interrupted`. A job record also refuses a replay of
  its command ID after a restart, which closes the gap left by the in-memory replay cache.
- **Reading a job needs an operator signature** (a `JobQuery`, its own signing domain), at
  the dispatching node and at every member, since output can be sensitive. Queries aren't
  replay-protected: they only read.
- **Runtime cap is signed per command** (`max_runtime_seconds`, default 1h) instead of the
  old fixed 5 minutes, so a forwarding node can't change it.
- **CLI:** exec/facts/apply still wait (up to `--timeout`, after which members show as
  `pending`), plus `--async` and `--watch`; `mesh job list|show|wait|watch|cancel`. Output
  streams live, prefixed by hostname. Cancel is an ordinary signed command (`cancel`) sent
  to the members still running the job; it kills an exec's process group, but an apply only
  stops between law files.

Phase 4 is implemented (2026-11-30). Decisions made while building it:

- **Syntax:** templates get `.mesh` next to `.facts` and `.vars`: `.mesh.Members`,
  `.mesh.WithRole "ceph-mon"`, `.mesh.Self`, `.mesh.Member "host"`, `.mesh.Cluster`; each
  member has `.HasRole`, `.IPsIn "<cidr>"` and `.IPIn "<cidr>"` (errors if none). The view
  type lives in `pkg/meshdata` so `pkg/laws` doesn't depend on libp2p.
- **No mesh data → `.mesh` is nil**, false in `{{ if .mesh }}`; any unguarded use is a
  render error (never an empty member list that writes a broken config).
- **Source:** `mesh apply` uses the live table. Local commands read the data dir
  (`members.json` + `auth.json`, signatures re-checked, nothing written) so they work
  with the node stopped; `--mesh-control` queries a running node instead. The node's own
  entry is described afresh from the local machine.
- **Offline members are included**, sorted by hostname, so output is stable across
  reboots and runs.
- **Fact summary** gained kernel, FQDN (looked up once at start, in the background),
  CPU count, total memory, global-unicast IPs, and a primary IP: the source address the
  kernel picks for the default route (a connected UDP socket; nothing is sent), so
  simple templates needn't filter out bridges like docker0. Health status and hardware details
  (GPU/PCI) were wanted too but deferred until it's clearer what rolling upgrades need.
- **Self-declared values are sanitized** (`meshdata.New`): templates are rendered before
  YAML parsing and often into scripts, so a compromised member's hostname or facts could
  otherwise inject laws into other nodes and break "a compromised node cannot command
  the others". Unsafe values are dropped; a member with an unsafe hostname is left out.
  Roles are validated at `mesh admit`.
