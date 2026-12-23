# Example laws

A reference set of laws files covering every law type govern supports. They are
written to render and parse on any host (no real hostnames required), so they
double as a smoke test for the parser and schema:

```sh
# render the merged, post-templating config to stdout
govern local render -d examples

# parse + build the dependency graph (catches schema and dep-ref errors)
govern local lint -d examples

# dry-run: show what an apply would do, without changing anything
govern local pretend -d examples
```

## Layout

- `_variables.yaml` — shared variables, exposed to every file as `.vars.<name>`.
  This file is loaded directly and is never parsed as a laws file.
- `templates/` — external template files referenced via a file template's
  `template_path`.
- one file per law group: `users.yaml`, `packages.yaml`, `package_repos.yaml`,
  `containers.yaml`, `scripts.yaml`, `files.yaml`, `mounts.yaml`,
  `services.yaml`, `ssh.yaml`.

Splitting by group is only a convention — laws are merged across all files, so
you can organize them however you like.

## Things the examples demonstrate

- **State sub-keys.** Every group nests its entries under a state key
  (`users.present`, `packages.installed`, `services.enabled`,
  `containers.running`, `scripts.run`, `files.templates`/`inserts`/`changes`/`links`,
  `mounts.exists`/`absent`, `package_repos.present`/`absent`). Keep the state
  sub-key *outside* any template conditional, or on hosts where the condition is
  false the entries below collapse into a bare sequence and fail to parse.
- **Dependencies.** `after` / `before` use the 3-part form
  `group::type::name`, e.g. `packages::installed::fish`. A reference to a law
  that doesn't exist on the current host produces a non-fatal "vertices are nil"
  warning, so gate the dependency the same way you gate the law it points at.
- **Templating.** Bodies are rendered with `text/template` + the
  [sprig](https://masterminds.github.io/sprig/) function set. `.facts` exposes
  system facts (see `govern local facts`), `.vars` exposes `_variables.yaml`,
  and `.mesh` exposes mesh membership (below).
  Avoid `{{ ... }}` inside YAML comments — the whole file is rendered as a
  template before it is parsed as YAML, so a stray `{{ if }}` in a comment is a
  template error.

## Mesh data (`.mesh`)

On a node that has joined a mesh (see `MESH.md`), templates can read every
member — like Salt's mine, without a master. Members that are offline stay in
the list, so a reboot doesn't change rendered config.

| Expression | Gives |
|------------|-------|
| `.mesh.Members` | every member, this node included, sorted by hostname |
| `.mesh.WithRole "ceph-mon"` | members admitted with that role (maybe none) |
| `.mesh.Self` | this node's own entry |
| `.mesh.Member "web1"` | one member by hostname or PeerID (error if missing) |
| `.mesh.Cluster` | the cluster name |

Each member has `.Hostname`, `.PeerID`, `.Roles`, `.Version` (govern),
`.Self`, `.LastSeen`, and `.Facts`: `.OS`, `.Arch`, `.Distro`,
`.DistroVersion`, `.Kernel`, `.FQDN`, `.CPUs`, `.MemoryTotal` (bytes), `.IPs`,
`.PrimaryIP` (the source address of the default route, IPv4 if there is one).
Helpers: `.HasRole "x"`, `.PrimaryIP` (like `.Facts.PrimaryIP`, but an error
if there is none), `.IPsIn "10.0.0.0/24"`, and `.IPIn "10.0.0.0/24"` (the
first such IP, or an error). Use `.IPIn` when the address must be on a
particular network (e.g. a storage VLAN), `.PrimaryIP` otherwise.

```yaml
files:
  templates:
    - name: /etc/ceph/ceph.conf
      text: |
        [global]
        mon_host = {{ range $i, $m := .mesh.WithRole "ceph-mon" }}{{ if $i }},{{ end }}{{ $m.IPIn "10.0.0.0/24" }}{{ end }}
    - name: /etc/hosts.mesh
      text: |
        {{- range .mesh.Members }}
        {{ .PrimaryIP }} {{ .Hostname }}
        {{- end }}
```

- **No mesh data:** on a node that isn't a mesh member `.mesh` is empty, and
  any use of it fails the render — a `ceph.conf` with no mons never gets
  written. Guard sections that should also work without a mesh with
  `{{ if .mesh }}`. An empty role list is not an error: insist with
  `{{ if not (.mesh.WithRole "ceph-mon") }}{{ fail "no mons" }}{{ end }}`.
- **Where it comes from:** `mesh apply` uses the node's live table.
  `local apply/pretend/render/lint` read the node's data dir
  (`--mesh-data-dir`, default `~/.govern/mesh-data`), so they work with the
  node stopped; `--mesh-control=127.0.0.1:8008` asks the running node instead,
  and `--no-mesh` renders without mesh data.
- **Trust:** roles are signed by operators. Everything else is what each
  member says about itself, so a compromised member can lie about its own
  hostname, IPs or facts. Values are limited to safe characters (no
  whitespace, quotes or YAML/shell/template syntax) before templates see them.
