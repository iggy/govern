# AGENTS.md

govern: declarative, idempotent config management (laws = desired state, facts = system info) plus a
masterless node-to-node mesh. Single pure-Go binary.

## Verify every change

```sh
go build ./... && go vet ./... && go fmt ./... && go test ./...
go run . --config "" local pretend -d examples   # end-to-end smoke test, changes nothing
```

`pretend` as non-root reports some permission-denied failures (`/etc/shadow`, `/root/...`); those are
expected. Anything else failing is yours. Pass `--config ""` so a missing `/etc/govern.yaml` is ignored.

## Where to read before working on…

- **Mesh / networking** → `docs/adr/0002-closed-mesh-membership-and-operator-auth.md` (current direction
  and phase plan), then `MESH.md` (current code). ADR 0001 is partly superseded.
- **Orchestration** (rolling, health-gated multi-node runs) → `docs/orchestration-prd.md`; its top note
  lists where ADR 0002 overrides it.
- **Laws YAML syntax / templating** → `examples/README.md`.

## Laws (`pkg/laws`)

- Contract: `Ensure(pretend bool) (Result, error)`. Return `changed(...)` / `unchanged(...)`; return an
  error for anything that wasn't achieved. With `pretend`, read state and report — never mutate.
- Unsupported distro or unimplemented branch → return an error. A silent no-op reads as success.
- Drift you detect but can't fix yet → `unchanged("... (not corrected)")` plus a `log.Warn`.
- Library code returns errors; `log.Fatal`/`os.Exit` live only in `cmd/`. The mesh daemon runs laws
  in-process, so one fatal kills a node.
- New law type: add it to the `Laws` struct (`main.go`) **and** to the `var _ Law = ...` assertion
  list there. `ParseFiles` casts at runtime, so the assertion is the only compile-time check.
- Apply through `laws.Apply(sorted, pretend)`: it skips dependents of failures, recovers panics, and
  produces the `Report`. Callers shouldn't loop over `Ensure` themselves.
- Put line/text logic in pure helpers (see `insertLines`, `changeLines` in `file.go`) and unit-test
  those; law tests use `t.TempDir()`.

### Dependency graph gotchas

- Refs are `group::type::name`, lowercased, where group/type are the **Go field names** lowercased —
  not the YAML keys. So it's `packagerepos::present::x` and `ssh::authorizedkeys::x`.
- `gograph`'s `Vertex.Neighbors()` returns **copies**: key maps by the `*LawNode` label, never by vertex
  pointer. Its `TopologySort` iterates a map (random order); use `stableTopoSort` (declaration order).
- Missing dep → warning and ignored (laws are often template-gated per host). Malformed ref or cycle →
  error.

### YAML / templates

- Library is `github.com/goccy/go-yaml`. Inline-embedded structs must have an **exported** type
  (hence `FileCommon`).
- Each laws file is rendered with `text/template` + sprig **before** YAML parsing, so `{{ }}` anywhere
  (comments included) is live.
- Template data is one map built in `MergeLaws` (`.facts`, `.vars`, `.mesh`); `template_path` files
  get the same map. `.mesh` comes from `laws.Options`, so every caller of `ParseFiles`/`MergeLaws`
  passes the mesh view it has.

## Facts (`pkg/facts`)

- `facts.Facts` is a global filled by `facts.Load()` (once) or `facts.Refresh()`; `MergeLaws` calls
  `Load`. Gather functions are explicit, called from `gather()` — keep `init()` out of this package.
- `Environ` is tagged `json:"-" yaml:"-"`: facts travel over the mesh, so the environment (secrets) must
  never serialize. Same rule for any new sensitive fact.
- The mesh daemon refreshes facts under `Service.lawsSem`, which also serializes applies.

## Mesh (`pkg/mesh`)

- ADR 0002 phases 0–4 are done (membership table, connection maintenance, single dispatch path,
  admission gater, operator-signed commands, join tokens, async jobs, mesh data in law templates).
  What's next is driven by `docs/orchestration-prd.md` (rolling upgrades/restarts).
- Files: `record.go` (signed member records), `members.go` (`Table`: merge, persistence,
  `resolveTargets`), `membership.go` (sync-on-connect, gossip heartbeat, auth gossip, save loop),
  `host.go` (libp2p host, connection maintenance, mDNS), `service.go` (wiring, `startLocal`,
  exec/facts/apply/cancel), `jobs.go` (job runner on the target), `dispatch.go` (job protocol,
  dispatcher records, `StartJob`/`QueryJob`/`ListJobs`), `query.go` (`SignedJobQuery`),
  `operator.go` (operator keys), `auth.go` (`AuthStore`), `command.go` (`SignedCommand`,
  verifier/replay cache), `gater.go`, `token.go` (join tokens), `view.go` (template view of the
  table). The view type is `pkg/meshdata`, kept free of libp2p so `pkg/laws` can import it.
- `SignedMemberRecord.Record` is `[]byte`, **not** `json.RawMessage`: `MarshalIndent` reformats raw
  messages, which silently breaks the signature (this broke `members.json` once).
- `Table.Merge` never stores a record for our own PeerID; it raises `selfSeqFloor` so the next
  self-record outranks stale copies held by peers. Update self only via `SetSelf`. Seq is wall-clock
  nanoseconds, so it survives restarts without being persisted.
- Records learned during a table sync are re-gossiped. Without that, two nodes joining through the
  same seed at once don't learn of each other until the next 30s heartbeat.
- An empty `Target` selects **nothing** (never "everyone"); `All` still resolves the hostname/PeerID
  selectors so typos show up in `unmatched`. Receivers re-check the target before running anything.
- Streams over relayed connections need `network.WithAllowLimitedConn(ctx, …)`, or `NewStream` refuses
  them. The relay service runs with `WithInfiniteLimits()`; that is only safe because of the gater.
- A killed QUIC peer still looks connected until the QUIC idle timeout, so a dispatch to it reports
  "timed out" rather than a dial error. `EvtPeerConnectednessChanged` doesn't fire when only one of
  several connections to a peer drops.
- Membership is not liveness: offline members stay in the table (`connection: none`) and are retried
  forever. Only a revocation removes one (`Table.Prune` via `AuthStore.OnChange`).

### Mesh auth (ADR 0002 phase 2)

- Three signing domains, never mixed: member records (node libp2p key, `record.go`), auth records
  and commands (operator Ed25519 key, distinct domain prefixes). Operator IDs are `govop:` +
  base64url pubkey so they can't be mistaken for PeerIDs.
- `SignedCommand`/`SignedAuthRecord` hold signed bytes as `[]byte` for the same reason as member
  records. A dispatching node forwards the `SignedCommand` unchanged; there is no `Origin` field.
- **Every** execution path goes through `Service.startLocal` (job stream from a member, or
  dispatch-to-self through the same `serveJob` over an `io.Pipe`): verify + replay (memory and
  `jobs.exists`) + target check. `StartJob` only calls `verify` (no replay entry), so the node can
  still run the command itself.
- `AuthStore` trust rules (see its doc comment): only records from *introduced* operators are stored;
  revocations from any introduced operator stand (fail-safe); peer/operator revocation is
  permanent; latest admit wins for roles. Sync merges auth before member records, and
  `Table.Merge` drops records of unadmitted peers (`ErrNotAdmitted`).
- The gater also lets configured seeds through (the joiner doesn't yet hold the seed's admission).
  The gater only runs at connect time, so `Host.DropUnadmitted` closes connections after a change.
- `NewService` refuses to start unless the node's own PeerID is admitted (`ErrNotJoined`). Tests
  build nodes with `newCluster(t)` / `c.node(seeds...)` / `c.start(dir, …)` in `mesh_test.go`,
  which admits, joins and starts; `c.command(cmd)` signs.
- Roles come only from admission records (user decision: no self-declared roles);
  `MemberRecord.Roles` stays empty.

### Jobs (ADR 0002 phase 3)

- Every command is a job named by the command ID (`validJobID`: it becomes a file name). Targets
  run it detached (`jobRunner`, `<data-dir>/jobs/run/<id>.json` + `.log` of output events); the
  dispatcher keeps `jobRecord`s in `jobs/dispatched/`. Closing a job stream never stops the job.
- Status derives from the record: result → `Results`; accepted, no result → `Pending`; never
  accepted → `NoResponse`. `follow` sends the `state` event **before** waiting, or a dispatcher
  that times out can't tell a running member from a dead one.
- Reading needs a `SignedJobQuery` (domain `govern/job-query/v1`), checked at the dispatcher and
  at each member. No replay cache for queries.
- Exec output goes through `outputWriter` (UTF-8-safe chunks, `maxJobOutput` cap per stream). Exec
  runs in its own process group so cancel/max-runtime kill children too (`exec_unix.go`).
- `lawsSem` (a 1-slot channel, not a mutex) serializes applies/fact refreshes so a queued job
  can be cancelled. `laws.Apply` itself can't be interrupted; cancel takes effect between files.
- Refused commands are **not** persisted: an unverified command could otherwise reserve a job ID.
- On `Stop`, running jobs are cancelled and recorded `interrupted` (5s grace); anything left
  `running` on disk is marked `interrupted` on the next start.

### Mesh data in templates (ADR 0002 phase 4)

- With no mesh data, `.mesh` is a typed-nil `*meshdata.Mesh`: false in `{{ if .mesh }}`, and every
  accessor is a **method** with a nil-receiver check returning `ErrUnavailable`. Keep new accessors
  methods: a field on a nil pointer gives an opaque template error.
- Build every view through `meshdata.New`, the single sanitizer: hostname, facts and version are
  each member's own claim, rendered before YAML parsing and often into scripts, so unsafe values
  there would let a compromised member inject laws into other nodes. Role names are validated at
  `mesh admit` (`meshdata.ValidRole`).
- `LoadView` (local commands) is read-only: `ReadIdentity`, never `LoadOrCreateIdentity`. It
  describes the node's own entry from the local machine, since `Table` never stores our own record.
- `localFactSummary` runs every heartbeat, so it stays cheap; FQDN needs DNS and is looked up once
  in the background at start (`membership.fqdn`), then triggers a republish.

### Testing the mesh

- `pkg/mesh/mesh_test.go` runs real libp2p nodes on loopback with mDNS off (`startNode`,
  `fullMesh`, `eventually`). It covers the ADR failure cases: seed restart, node started before its
  seed, non-responders. `jobs_test.go` covers async/query/cancel/max-runtime/restart. ~25s; run with
  `-race` after touching concurrency. `sendStart(t, from, to, sc)` bypasses target resolution.
- On one host, mDNS hides discovery bugs. For a CLI smoke test: `mesh operator init --operator-key
  <tmp>`; per node `mesh init --data-dir <dir>`, `mesh admit <peerid> --control <first node's port>`,
  `mesh join <token> --data-dir <dir>`, then `mesh start --no-mdns --data-dir <dir> --control <port>`
  (first node with `--listen /ip4/127.0.0.1/...`). The token supplies seeds and cluster. Background
  the `govern` binary itself, not a shell function wrapping it, or `kill $!` misses the daemon.

## Conventions

- Logging: zerolog with structured fields. Tests set `zerolog.SetGlobalLevel(zerolog.Disabled)` in
  `TestMain` (law code logs heavily).
- Commits: imperative, explain why. Branch off `master` before committing.
- `gofmt` isn't on PATH here; use `go fmt ./...`.
