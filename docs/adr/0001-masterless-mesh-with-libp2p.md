# ADR 0001: Masterless mesh with go-libp2p (replacing Raft/dragonboat)

- **Status:** Accepted; partially superseded by
  [ADR 0002](0002-closed-mesh-membership-and-operator-auth.md) (discovery, dispatch,
  authorization, scale target). The go-libp2p transport choice stands.
- **Date:** 2026-05-28
- **Supersedes:** the dragonboat-based mesh (commit `d32cb05`, "rough draft of
  mesh functionality")

## Context

`govern` needs to connect multiple nodes so an operator can, on demand:

1. apply declarative configs ("laws") to some or all hosts,
2. run one-off ad-hoc commands across hosts and collect results,
3. query hosts for "facts" (system info).

Design goals / constraints (confirmed with the author):

- **Masterless** — no master, like SaltStack's appeal but without the master.
- **Fire-and-forget orchestration** — NO need for strongly-consistent shared
  cluster state. Dispatch, collect whatever replies come back, done.
- **Single self-contained pure-Go binary** — no external broker/daemon/service.
- **Multi-site over untrusted networks** — encryption in transit is required.
- **NAT / dynamic IPs** — some nodes can't be dialed directly; NAT traversal or
  relaying matters.
- **Scale gracefully** — work for a handful of nodes, not fall over at hundreds–
  thousands.

The first implementation used Raft via `github.com/lni/dragonboat`. It was
painful to run (multi-step join dance, brittle membership) and conceptually
mismatched.

## Why Raft was the wrong tool

Raft exists to make N nodes agree on **one** linearizable, totally-ordered
replicated log and stay consistent through minority failure. Orchestration wants
the **inverse**: hit many *independent* nodes, let each act on its own local
state, tolerate some being down, and gather whatever replies arrive. Concretely:

- **No shared state to agree on.** The three capabilities are fire-and-forget.
  There is nothing for consensus to protect, so Raft's entire reason for being is
  absent.
- **The old `BroadcastCommand` didn't actually broadcast.** It `SyncPropose`d the
  command into the Raft log, then ran it *only locally* and returned a single-entry
  map. The log replicated a command *record* to followers, but nothing made
  followers execute it and return output. True fan-out + collection would have
  required a second channel on top — at which point Raft is dead weight.
- **Fighting Raft invariants.** `SnapshotEntries` had to be pinned to `1` to dodge
  a heartbeat/commit panic during node join — deep plumbing for a durable log we
  didn't want.
- **Quorum is a liability here.** Raft blocks without a majority online. For config
  management we *want* to push to the 7-of-10 reachable nodes and report the other
  3 as unreachable.
- **Membership churn is painful in Raft** (the whole two-step join saga) but is the
  *normal case* for an orchestration fleet.

This was validated by a fan-out deep-research pass (24 sources, 25 claims
adversarially 3-vote verified, 0 refuted).

## Decision

Replace dragonboat with **go-libp2p** as the node-to-node layer:

- **Transport / encryption:** libp2p host with Noise + TLS 1.3 (mandatory), over
  QUIC and TCP.
- **Identity / auth basis:** persistent Ed25519 key → stable PeerID.
- **Discovery:** mDNS (LAN) + Kademlia DHT with a rendezvous string (WAN).
- **NAT traversal:** AutoNAT + DCUtR hole punching + AutoRelay + UPnP/NAT-PMP.
- **Broadcast / collect:** GossipSub topics `govern/commands/v1` (fan-out) and
  `govern/results/v1` (returns), collected by command ID until a timeout.
- **Targeted request/reply:** direct streams on `/govern/rpc/1.0.0`.
- **CLI ↔ node:** a thin localhost HTTP control socket; the node fans out.

Selectors (`Target`: all / hostnames / peer IDs) are evaluated **locally** by each
receiving node against its own facts, so no node needs a global inventory.

### Why libp2p over the alternatives

| Option | Verdict |
|--------|---------|
| **go-libp2p** | **Chosen.** Only option satisfying all constraints masterlessly in one pure-Go binary. Relays are non-authoritative. Cost: large dep tree, learning curve. |
| memberlist / serf (SWIM) | Masterless gossip + encryption, but **no NAT traversal** — fatal here on its own. (Was already an indirect dep via dragonboat.) |
| Embedded NATS (Choria's model) | Most mature messaging, but **broker-based = not masterless.** |
| Tailscale `tsnet` | Great NAT+encryption, but needs a **control plane** (`ControlURL`). |
| Nebula | Pure-Go overlay, but needs a **lighthouse** coordinator. |

Prior art: SaltStack uses brokerless pub/sub + a return model (the pattern we
mirror). Choria rides embedded NATS (a broker). `mgmt` uses etcd (consensus —
what we're fleeing).

## The unavoidable caveat

Fully masterless + multi-site NAT + zero infrastructure is **impossible for
anyone** — hole punching needs a reachable peer to broker rendezvous, and
symmetric NAT/CGNAT can force relaying. The reframe: a libp2p **bootstrap/relay
peer is not a master** — no authority, no shared state, no decisions, and any
node can be one. That is the meaningful distinction from Nebula's lighthouse or
Tailscale's control plane, which are privileged.

## Consequences

**Positive:** model fits the problem; joining is one step (`--bootstrap`); no
quorum to block dispatch; encryption + identity built in; degrades gracefully;
old wire types (`Command`/payloads) ported nearly verbatim.

**Negative / open:**

- Large dependency tree; libp2p learning curve (multiaddrs, host/transport config,
  GossipSub tuning).
- **Authorization not yet enforced** — any mesh member can broadcast commands.
  Next step: trusted-initiator PeerID allowlist or signed commands. (Research open
  question #4.)
- GossipSub fan-out + synchronous collect not yet benchmarked at the high end of
  "hundreds–thousands"; targeted streams sidestep this for large fleets.
- Symmetric-NAT/CGNAT pairs may relay rather than punch — provision relay
  bandwidth.

## Verification (2-node QUIC smoke test, 2026-05-28)

`go build ./...` + `go vet ./...` clean; dragonboat removed from `go.mod`. Live:
mutual discovery (only the joiner had the bootstrap addr); `--all` broadcast
collected results from both nodes; `--peer` targeted RPC returned full facts;
local-only exec worked; PeerID persisted across restart.
