# Mesh Functionality

The mesh lets multiple `govern` nodes work together so you can **apply configs**,
**run one-off commands**, and **query facts** across some or all of them at once —
inspired by SaltStack, but **masterless**: no master, no leader, no quorum.

It is built on [go-libp2p](https://github.com/libp2p/go-libp2p) and designed for a small,
closed fleet (fewer than ~25 nodes): a homelab LAN behind NAT plus a few public VPSes.
Everything runs inside the single `govern` binary — no broker, no VPN.

> **Design:** `docs/adr/0002-closed-mesh-membership-and-operator-auth.md`. Phases 1–4
> (membership table, connection maintenance, single dispatch path, admission control,
> operator-signed commands, async jobs, mesh data in law templates) are implemented.
> History: `docs/adr/0001-masterless-mesh-with-libp2p.md` (Raft → libp2p).

## Mental model

- A node is identified by a stable **PeerID** derived from an Ed25519 key in its data dir.
- Every node keeps a full copy of the **membership table**: one record per member
  (PeerID, hostname, addresses, version, a small fact summary), each **signed by that
  member's own key**, so any node can pass records on but nobody can forge them.
  Law templates can read it as `.mesh` (see below).
- Tables are exchanged whenever two nodes connect, and each node gossips a heartbeat of
  its own record every 30s. The table is persisted to `<data-dir>/members.json`, so after
  the first start **every known member is a seed** and start order doesn't matter.
- Every node stays connected to **every** member, retrying unreachable ones forever (with
  backoff). Offline members stay in the table (connection `none`, with `last_seen`).
- The mesh is **closed**. A node is a member only if a trusted **operator** signed an
  **admission record** for its PeerID; nodes refuse connections from anyone else.
  Admissions (with **roles**, e.g. `ceph-mon`) and revocations travel with the table.
- **Operators** are people, not nodes: each operator machine has an Ed25519 **operator
  key** (`~/.govern/operator.key`). Every command is **signed by the CLI** with it, and
  every node checks the signature itself, so a node can forward a command but can't
  forge or alter one, and a compromised node can't command the others.
- Nodes only accept members of their own `--cluster`.
- Commands go from the node you talk to **directly to each target** over an encrypted
  stream. Each target runs the command as a **job**: detached from that stream, with its
  output and result kept on disk, so you can stop waiting and come back later. A wait
  finishes as soon as every target has answered, and reports members that didn't.

## Quick start

### Operator key (once per operator machine)

```bash
govern mesh operator init        # creates ~/.govern/operator.key, prints govop:…
```

### First node

On a machine that is both the first node and an operator machine:

```bash
govern mesh init                             # prints this node's PeerID
govern mesh admit 12D3Koo... --roles=ceph-mon --cluster=home   # prints a join token
govern mesh join govern-join-v1:…
govern mesh start --listen=/ip4/0.0.0.0/tcp/63501 --listen=/ip4/0.0.0.0/udp/63501/quic-v1
```

With no node running yet, `admit` warns that the admission is only in the token; that's
expected for the first node. `mesh start` runs in the foreground until SIGINT/SIGTERM. The
**control socket** (`--control`, `127.0.0.1:8008` by default) is how the `govern` CLI talks
to *this* node; it is not the node-to-node transport and should stay on loopback.

### More nodes

```bash
# on the new node
govern mesh init                             # prints its PeerID
# on an operator machine with a running node
govern mesh admit 12D3Koo... --roles=ceph-osd   # publishes the admission, prints a token
# on the new node
govern mesh join govern-join-v1:…
govern mesh start
```

`admit` hands the admission to the local node, which gossips it so every member accepts
the new node before it connects. The token carries the cluster, the operator IDs to trust,
the new node's admission, and the local node's addresses as seeds, so `mesh start` needs
no `--seed`/`--cluster`. After the first start every known member is a seed. On a LAN,
mDNS finds members of the same cluster without a seed (admission is still required).

Running `admit` again for a member replaces its roles; the change spreads on its own.

Add `--private` on nodes you know are behind NAT so they reserve relay slots on public
members up front.

## Using the mesh

All command subcommands talk to the **local** node via `--control`. The local node resolves
the targeting flags against its membership table:

| Flag | Selects |
|------|---------|
| *(none)* | The **local node only** |
| `--all` | Every member |
| `--target=host1,host2` | Members with these hostnames |
| `--peer=12D3Koo...,12D3Koo...` | Members with these PeerIDs |
| `--role=ceph-mon` | Members admitted with any of these roles |
| `--operator-key=PATH` | Key to sign with (default `~/.govern/operator.key`) |
| `--timeout=N` | Seconds to wait for results (default 30); the job keeps running after that |
| `--async` | Start the job, print its ID, don't wait |
| `--watch` | Print output live (prefixed with each member's hostname) while waiting |
| `--max-runtime=1h` | Members stop the job after this long (signed into the command) |

Selectors combine as a union. A selector that matches no member is reported in
`unmatched`, so typos aren't silent. The CLI exits non-zero if any target failed, didn't
answer, is still running when `--timeout` runs out, or a selector matched nothing.

```bash
govern mesh status                         # this node + every member
govern mesh nodes                          # members, connection (direct/relayed/none), last_seen
govern mesh exec --all --command=uname --args=-a
govern mesh exec --peer=12D3Koo... --command=hostname
govern mesh facts --all
govern mesh apply --target=web1,web2 --files=laws/packages.yaml --dry-run
govern mesh exec --role=ceph-mon --command=systemctl --args=restart,ceph-mon.target
govern mesh auth                           # trusted operators, admissions, revocations
govern mesh exec --all --watch --command=apt-get --args=-y,upgrade --max-runtime=2h --timeout=7200
```

### Jobs

Every command runs as a job, named by the command's ID. Targets run it detached and keep
its output and result on disk (30 days by default), so a long job doesn't need a terminal
waiting on it:

```bash
govern mesh apply --role=web --files=laws/site.yaml --async   # prints the job id
govern mesh job list                       # jobs dispatched from this node, newest first
govern mesh job show <id>                  # current state on each member
govern mesh job wait <id> [--timeout=N]    # until every member has finished
govern mesh job watch <id>                 # output from the beginning, live, then results
govern mesh job cancel <id>                # stop it on members still running it
```

Job commands must go to the node that **dispatched** the job (it holds the record of who
was targeted), and need your operator key: output can be sensitive, so reading it is
signed like running a command. `cancel` kills an exec's whole process group; an apply only
stops between law files, and facts can't be interrupted. A job still running when its
node stops shows as `interrupted`.

### Mesh data in law templates

Laws templates see the membership table as `.mesh` — Salt's mine, without a master:

```yaml
files:
  templates:
    - name: /etc/ceph/ceph.conf
      text: |
        [global]
        mon_host = {{ range $i, $m := .mesh.WithRole "ceph-mon" }}{{ if $i }},{{ end }}{{ $m.IPIn "10.0.0.0/24" }}{{ end }}
```

`.mesh.Members`, `.mesh.WithRole "r"`, `.mesh.Self`, `.mesh.Member "host"`; each member
has its hostname, PeerID, roles, govern version and fact summary (`.Facts`: os, arch,
distro, kernel, FQDN, CPUs, memory, IPs, primary IP). The full reference is in
`examples/README.md`.

- Offline members are included (membership is not liveness), so a reboot doesn't change
  rendered config. A member appears once its record has reached this node.
- On a node that isn't a member, `.mesh` is empty and any unguarded use fails the
  render; guard optional parts with `{{ if .mesh }}`.
- `mesh apply` uses the node's live table. `govern local apply/pretend/render/lint` read
  the data dir (`--mesh-data-dir`), so they work with the node stopped;
  `--mesh-control=host:port` asks a running node instead (trusting whatever answers on
  that port), and `--no-mesh` renders without it.
- Roles are operator-signed; the rest is each member's own claim (see Security).

### Membership and operators

```bash
govern mesh revoke 12D3Koo...              # permanently remove a node
govern mesh operator add govop:…           # trust another operator mesh-wide
govern mesh operator revoke govop:…        # permanently distrust one
govern mesh operator id                    # this machine's operator ID
```

These sign an auth record with your operator key and publish it through the local node.
Revocations are **permanent**: a revoked node must get a new identity (delete
`identity.key`, `auth.json`, `members.json` and `join.json` from its data dir, then
init/admit/join again). Revoking an operator also drops the operators it added and the
nodes it admitted, unless another trusted operator vouches for them.

A job's status (what exec/facts/apply and `job show`/`job wait` print):

```json
{
  "id": "…", "type": "exec", "operator": "govop:…", "target": {"all": true}, "created": "…",
  "results":     [ { "peer_id": "…", "hostname": "web1", "state": "succeeded", "success": true, "output": {…} } ],
  "pending":     [ { "peer_id": "…", "hostname": "web2", "state": "running" } ],
  "no_response": [ { "peer_id": "…", "hostname": "web3", "error": "timed out waiting for a response" } ],
  "unmatched":   [ "wbe4" ]
}
```

`state` is one of `running`, `succeeded`, `failed`, `cancelled`, `interrupted` or `refused`.
An exec that exits non-zero is still `succeeded` (its `exit_code` is in the output); only
failing to run it at all is `failed`.

## Configuration

### `mesh start`

| Flag | Default | Description |
|------|---------|-------------|
| `--listen` | TCP+QUIC, all interfaces, random port | libp2p listen multiaddr(s); repeatable |
| `--seed` | from the join token | Multiaddr of an existing member (must include `/p2p/<peerid>`); repeatable |
| `--cluster` | from the join token, else `govern` | Cluster name; must match the join token (also scopes the mDNS tag) |
| `--control` | `127.0.0.1:8008` | Local control socket for the CLI |
| `--data-dir` | `~/.govern/mesh-data` | `identity.key`, `auth.json`, `join.json`, `members.json`, `jobs/` |
| `--private` | `false` | Hint that this node is behind NAT (reserve relay slots) |
| `--no-mdns` | `false` | Disable mDNS discovery on the LAN |
| `--job-retention` | `720h` (30 days) | How long finished jobs (output and results) are kept |

Use a fixed `--listen` port on nodes others should be able to reach (VPSes, or anything
you port-forward); a random port changes on every restart.

## Architecture

```
┌─ govern node (single binary) ───────────────────────────────────────────┐
│  libp2p host   TLS 1.3 / Noise, stable Ed25519 PeerID                    │
│   ├─ Connection gater: only admitted members (and configured seeds)     │
│   ├─ Auth store: operator-signed admissions/revocations, auth.json      │
│   ├─ Membership: table of signed member records, persisted members.json  │
│   │    ├─ /govern/members/2.0.0   auth + table exchange on every connect │
│   │    ├─ GossipSub govern/<cluster>/members/v1   heartbeats             │
│   │    └─ GossipSub govern/<cluster>/auth/v1      new auth records       │
│   ├─ Connection maintenance: full mesh, retry forever with backoff      │
│   ├─ NAT: port mapping, hole punching, AutoRelay via public members     │
│   ├─ Discovery: seeds + members.json; mDNS on the LAN (optional)        │
│   ├─ /govern/job/1.0.0   start or query a job, then a stream of events │
│   └─ Jobs: run detached, persisted in jobs/run/ and jobs/dispatched/    │
│                                                                          │
│  HTTP control socket (localhost)  ← govern CLI talks here                │
└──────────────────────────────────────────────────────────────────────────┘
```

Key source files (`pkg/mesh/`):

- `record.go` — `MemberRecord`, signing and verification, the local fact summary.
- `view.go` — the template view of the table (`MeshView`, `LoadView` from a data dir,
  `ViewFromStatus`). The view type itself is `pkg/meshdata`.
- `operator.go` — operator keys and IDs (`govop:…`).
- `auth.go` — `AuthRecord` and the `AuthStore` (who is trusted, who is admitted, roles).
- `command.go` — `SignedCommand`, the verifier (trust, clock window, replay cache).
- `query.go` — `SignedJobQuery`: operator-signed requests to read jobs.
- `jobs.go` — the job runner on each member: detached execution, output capture,
  persistence, cancel, retention.
- `dispatch.go` — the job protocol, and the dispatching node's job records
  (`StartJob`, `QueryJob`, `ListJobs`).
- `gater.go` — the connection gater.
- `token.go` — join tokens and `Join`.
- `members.go` — the membership `Table` (merge, persistence, target resolution).
- `membership.go` — sync protocol, gossip, heartbeats, saving the table.
- `host.go` — identity, libp2p host, connection maintenance, mDNS.
- `service.go` — service wiring; `startLocal` (the one gate for running a command) and
  the exec/facts/apply/cancel implementations.
- `types.go` — wire types (`Command`, `Target`, `CommandResult`, `DispatchResponse`, …).
- `http.go` — localhost control socket + the CLI-side `Client`.

CLI: `cmd/mesh-start.go` (the daemon), `cmd/mesh-commands.go` (exec/facts/apply/status),
`cmd/mesh-jobs.go` (job list/show/wait/watch/cancel), `cmd/mesh-auth.go`
(init/join/admit/revoke/operator/auth).

### How a command flows

1. The CLI signs the command with the operator key and POSTs it to the local node's
   `/jobs/start` (with no targeting flags, the target is the local node's PeerID).
2. The node verifies it, resolves the target against its membership table, and records
   the job in `jobs/dispatched/`.
3. It opens a `/govern/job/1.0.0` stream to each target (up to 16 at once, itself
   in-process) and forwards the signed command unchanged. Each target verifies the
   signature, operator trust, timestamp, replay (memory and `jobs/run/`), and that it is
   addressed to them, then starts the job, answers `running`, and — if the caller is
   waiting — streams output and the final result.
4. The node returns once every target has confirmed (`--async`) or finished, or the
   timeout expires, listing members that are still `pending` or never answered. The jobs
   keep running either way.
5. Later queries (`/jobs/query`, signed by an operator) go to the same node, which asks
   the targets that haven't reported a result yet and updates its record.

## Security

- **Encryption** is mandatory (TLS 1.3 preferred, Noise fallback).
- **Member records are signed** by each member's own key; forged or other-cluster records
  are rejected and not forwarded.
- **Admission:** a connection gater refuses any peer without a valid admission record
  (configured seeds are let through so a brand-new node can sync; that grants them
  nothing). Revoked members are disconnected and dropped from the table.
- **Commands** must be signed by a trusted operator — over the mesh *and* on the local
  control socket — within ±10 minutes of the receiver's clock (keep clocks roughly in
  sync), and each command ID runs at most once per node: the replay cache is in memory,
  and the job record on disk covers restarts.
- **Reading jobs** (`job show/wait/watch/list`) needs an operator-signed query too, at the
  dispatching node and at every member, since output can hold secrets. Queries aren't
  replay-protected (they only read); a captured query re-reads the same job for 10 minutes.
- Job output and results are stored unencrypted in `<data-dir>/jobs/` (0600) until
  retention expires.
- **Trust roots** come from the join token, which is not itself signed: hand tokens over a
  channel you trust. Operators added later are signed into the mesh by existing ones.
- **Revocation is fail-safe:** a revocation issued by any operator that was ever trusted
  stands, even if that operator is revoked later. A stolen operator key can therefore lock
  people out, but once revoked it can't vouch for anything. Recovering from a lock-out
  means editing `auth.json` on each node.
- **Relays** run with unlimited per-connection limits (otherwise libp2p's 2 min / 128 KiB
  default truncates output); safe because only members can connect.
- `status`, `nodes` and `auth` on the control socket are unauthenticated and read-only;
  everything under `/jobs/` needs a signature.
- **Mesh data in templates:** a member's hostname, facts and version are its own claims,
  so a compromised member can lie about them (not about its roles, which operators
  sign) — e.g. claim another IP. Since templates are rendered before YAML is parsed and
  often into scripts, those values are limited to safe characters (letters, digits,
  `.`, `_`, `-`, `+`, `~`; IPs re-parsed) before any template sees them; a member with
  an unsafe hostname is left out. Role names are checked the same way at `mesh admit`.

## NAT and relays

NAT'd nodes dial out to public members and keep those connections open, so commands reach
them without inbound ports. Public members also act as relays (AutoRelay) for NAT'd nodes
that can't be reached directly; hole punching is tried but never relied on. Relays hold no
authority — they forward bytes.

## Troubleshooting

- **`mesh start` says the node is not an admitted member:** run `mesh join <token>` first,
  with a token made for *this* node's PeerID (`mesh init` prints it).
- **A new node finds nobody:** check the admission reached the seed (`govern mesh auth` on
  the seed lists it — if `admit` ran with no local node, it didn't), that the seed address
  includes `/p2p/<peerid>` and is reachable, and that both nodes use the same cluster.
- **A command is "refused":** the error says why — untrusted operator (check `mesh auth`),
  timestamp outside the window (check clocks), replay, or not addressed to that node.
- **`job show` says unknown job:** ask the node that dispatched it (`--control`).
- **A member stays `pending` with an error:** it accepted the job but can't be reached now;
  its result is kept on that member, and `job wait` collects it once it's back.
- **A member shows `connection: none`:** it is down or unreachable; the node keeps retrying
  (backoff up to 1 min). If it was decommissioned, `govern mesh revoke` it.
- **A NAT'd node is unreachable from some members:** start it with `--private`, and make sure
  at least one public member has a reachable fixed `--listen` port.

## Future work

- More in the fact summary as the need shows up: health-check status, hardware (GPU/PCI),
  whatever rolling upgrades need (`docs/orchestration-prd.md`).
- Fact selectors for targeting (`--target` by distro, version, …).
