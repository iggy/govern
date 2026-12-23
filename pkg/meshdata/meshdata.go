// Package meshdata is the read-only view of mesh membership that law templates
// see as .mesh. It has no libp2p dependency so pkg/laws can import it; pkg/mesh
// builds views from its membership table (or from a node's data dir).
//
// Everything except roles comes from each member's own signed record, so a
// compromised member can lie about its hostname, facts or version (never its
// roles, which operators sign). Because templates are rendered before YAML is
// parsed, and often into scripts or config files, New only lets through values
// made of a small set of safe characters: a hostile hostname can't inject
// YAML, shell or template syntax into another node's laws.
package meshdata

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

// ErrUnavailable is what every .mesh accessor returns when this node has no
// mesh data, so an unguarded template fails instead of rendering an empty
// member list. Templates that should also work without a mesh test
// `{{ if .mesh }}` first.
var ErrUnavailable = errors.New("no mesh data: this node isn't a mesh member, or its mesh data couldn't be read " +
	"(see --mesh-data-dir/--mesh-control); guard optional mesh sections with `if .mesh`")

// FactSummary is the small, non-sensitive subset of facts every member
// publishes about itself in its signed member record. Full facts are fetched
// on demand with a facts command.
type FactSummary struct {
	OS            string `json:"os"`
	Arch          string `json:"arch"`
	Distro        string `json:"distro,omitempty"`
	DistroVersion string `json:"distro_version,omitempty"`
	// Kernel is the kernel release (uname -r).
	Kernel string `json:"kernel,omitempty"`
	// FQDN is the fully qualified hostname, if it resolves.
	FQDN string `json:"fqdn,omitempty"`
	// CPUs is the number of logical CPUs.
	CPUs int `json:"cpus,omitempty"`
	// MemoryTotal is total RAM in bytes.
	MemoryTotal uint64 `json:"memory_total,omitempty"`
	// IPs are the global unicast addresses (private ranges included) on the
	// member's up, non-loopback interfaces, IPv4 first, sorted.
	IPs []string `json:"ips,omitempty"`
	// PrimaryIP is the source address the member uses for its default route
	// (IPv4 if it has one, else IPv6): the address it reaches the world from.
	PrimaryIP string `json:"primary_ip,omitempty"`
}

// Member is one mesh member as templates see it.
type Member struct {
	PeerID   string
	Hostname string
	// Roles are assigned by operators in the member's admission record.
	Roles   []string
	Facts   FactSummary
	Version string // govern version the member runs
	// Self is true for this node's own entry.
	Self bool
	// LastSeen is when this node last heard from the member. Offline members
	// stay in the view: membership is not liveness.
	LastSeen time.Time
}

// HasRole reports whether the member was admitted with role.
func (m Member) HasRole(role string) bool { return slices.Contains(m.Roles, role) }

// IPsIn returns the member's IPs inside cidr (e.g. "10.0.0.0/24").
func (m Member) IPsIn(cidr string) ([]string, error) {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return nil, fmt.Errorf("invalid CIDR %q: %w", cidr, err)
	}
	var out []string
	for _, s := range m.Facts.IPs {
		if ip, err := netip.ParseAddr(s); err == nil && prefix.Contains(ip) {
			out = append(out, s)
		}
	}
	return out, nil
}

// IPIn returns the member's first IP inside cidr, and an error if it has none,
// so a template never silently renders an empty address.
func (m Member) IPIn(cidr string) (string, error) {
	ips, err := m.IPsIn(cidr)
	if err != nil {
		return "", err
	}
	if len(ips) == 0 {
		return "", fmt.Errorf("member %s has no IP in %s (it has %v)", m.Hostname, cidr, m.Facts.IPs)
	}
	return ips[0], nil
}

// PrimaryIP returns the member's primary IP (see FactSummary.PrimaryIP), and an
// error if it has none (e.g. no default route), so a template never silently
// renders an empty address.
func (m Member) PrimaryIP() (string, error) {
	if m.Facts.PrimaryIP == "" {
		return "", fmt.Errorf("member %s has no primary IP (no default route?); its IPs are %v", m.Hostname, m.Facts.IPs)
	}
	return m.Facts.PrimaryIP, nil
}

// Mesh is the membership view templates see as .mesh. A nil *Mesh means no
// mesh data: it is false in `{{ if .mesh }}`, and every method returns
// ErrUnavailable.
type Mesh struct {
	cluster string
	members []Member
}

// New builds a view of cluster from members, dropping members and values that
// fail validation (see the package doc) and sorting members by hostname, then
// PeerID, so rendered output doesn't change from run to run.
func New(cluster string, members []Member) *Mesh {
	m := &Mesh{cluster: cluster}
	for _, in := range members {
		if mem, ok := sanitize(in); ok {
			m.members = append(m.members, mem)
		}
	}
	sort.Slice(m.members, func(i, j int) bool {
		a, b := m.members[i], m.members[j]
		if a.Hostname != b.Hostname {
			return a.Hostname < b.Hostname
		}
		return a.PeerID < b.PeerID
	})
	return m
}

// Cluster returns the mesh's cluster name.
func (m *Mesh) Cluster() (string, error) {
	if m == nil {
		return "", ErrUnavailable
	}
	return m.cluster, nil
}

// Members returns every member, this node included, online or not.
func (m *Mesh) Members() ([]Member, error) {
	if m == nil {
		return nil, ErrUnavailable
	}
	return cloneMembers(m.members), nil
}

// Self returns this node's own entry.
func (m *Mesh) Self() (Member, error) {
	if m == nil {
		return Member{}, ErrUnavailable
	}
	for _, mem := range m.members {
		if mem.Self {
			return cloneMember(mem), nil
		}
	}
	return Member{}, errors.New("this node's own entry is missing from the mesh data")
}

// WithRole returns the members admitted with role (possibly none: use sprig's
// `fail` to insist on at least one).
func (m *Mesh) WithRole(role string) ([]Member, error) {
	if m == nil {
		return nil, ErrUnavailable
	}
	var out []Member
	for _, mem := range m.members {
		if mem.HasRole(role) {
			out = append(out, cloneMember(mem))
		}
	}
	return out, nil
}

// Member returns the member with this hostname or PeerID, and an error if
// there is none.
func (m *Mesh) Member(name string) (Member, error) {
	if m == nil {
		return Member{}, ErrUnavailable
	}
	for _, mem := range m.members {
		if mem.Hostname == name || mem.PeerID == name {
			return cloneMember(mem), nil
		}
	}
	return Member{}, fmt.Errorf("no mesh member named %q", name)
}

func cloneMembers(in []Member) []Member {
	out := make([]Member, len(in))
	for i, m := range in {
		out[i] = cloneMember(m)
	}
	return out
}

func cloneMember(m Member) Member {
	m.Roles = slices.Clone(m.Roles)
	m.Facts.IPs = slices.Clone(m.Facts.IPs)
	return m
}

var (
	// Hostnames and roles: letters, digits, '.', '_', '-'; starting with a
	// letter or digit.
	nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	// PeerIDs are base58.
	peerIDRe = regexp.MustCompile(`^[1-9A-HJ-NP-Za-km-z]+$`)
	// Free-form tokens (os, distro, kernel, version): no whitespace, quotes,
	// YAML/shell/template metacharacters.
	tokenRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+~-]*$`)
)

const (
	maxHostnameLen = 253
	maxRoleLen     = 64
	maxTokenLen    = 128
	maxPeerIDLen   = 128
)

// ValidHostname reports whether s is a hostname templates may see.
func ValidHostname(s string) bool { return len(s) <= maxHostnameLen && nameRe.MatchString(s) }

// ValidRole returns an error unless role is a valid role name: letters,
// digits, '.', '_' and '-', starting with a letter or digit, at most 64 bytes.
func ValidRole(role string) error {
	if len(role) > maxRoleLen || !nameRe.MatchString(role) {
		return fmt.Errorf("invalid role %q: use letters, digits, '.', '_' and '-' (starting with a letter or digit), at most %d characters", role, maxRoleLen)
	}
	return nil
}

func validToken(s string) bool { return len(s) <= maxTokenLen && tokenRe.MatchString(s) }

// sanitize returns m with every unsafe value removed, or false if the member
// can't be shown at all (its PeerID or hostname is unusable).
func sanitize(m Member) (Member, bool) {
	logger := log.With().Str("peer", m.PeerID).Logger()
	if len(m.PeerID) > maxPeerIDLen || !peerIDRe.MatchString(m.PeerID) {
		logger.Warn().Msg("mesh member with an invalid peer id left out of template data")
		return Member{}, false
	}
	if !ValidHostname(m.Hostname) {
		logger.Warn().Str("hostname", m.Hostname).Msg("mesh member with an unsafe hostname left out of template data")
		return Member{}, false
	}
	out := Member{PeerID: m.PeerID, Hostname: m.Hostname, Self: m.Self, LastSeen: m.LastSeen}
	for _, r := range m.Roles {
		if ValidRole(r) == nil {
			out.Roles = append(out.Roles, r)
		} else {
			logger.Warn().Str("role", r).Msg("unsafe role left out of template data")
		}
	}
	token := func(field, v string) string {
		if v == "" || validToken(v) {
			return v
		}
		logger.Warn().Str(field, v).Msg("unsafe value left out of template data")
		return ""
	}
	out.Version = token("version", m.Version)
	f := m.Facts
	out.Facts = FactSummary{
		OS:            token("os", f.OS),
		Arch:          token("arch", f.Arch),
		Distro:        token("distro", f.Distro),
		DistroVersion: token("distro_version", f.DistroVersion),
		Kernel:        token("kernel", f.Kernel),
		CPUs:          max(f.CPUs, 0),
		MemoryTotal:   f.MemoryTotal,
		IPs:           sanitizeIPs(f.IPs),
	}
	if ips := sanitizeIPs([]string{f.PrimaryIP}); len(ips) == 1 {
		out.Facts.PrimaryIP = ips[0]
	} else if f.PrimaryIP != "" {
		logger.Warn().Str("primary_ip", f.PrimaryIP).Msg("unsafe primary ip left out of template data")
	}
	if f.FQDN != "" {
		if ValidHostname(f.FQDN) {
			out.Facts.FQDN = f.FQDN
		} else {
			logger.Warn().Str("fqdn", f.FQDN).Msg("unsafe fqdn left out of template data")
		}
	}
	return out, true
}

// sanitizeIPs keeps the addresses that parse (without a zone), in canonical
// form, deduplicated and sorted IPv4 first.
func sanitizeIPs(in []string) []string {
	var ips []netip.Addr
	for _, s := range in {
		ip, err := netip.ParseAddr(strings.TrimSpace(s))
		if err != nil || ip.Zone() != "" {
			continue
		}
		ips = append(ips, ip.Unmap())
	}
	return SortIPs(ips)
}

// SortIPs returns ips as strings, deduplicated and sorted (IPv4 first).
func SortIPs(ips []netip.Addr) []string {
	slices.SortFunc(ips, netip.Addr.Compare)
	ips = slices.Compact(ips)
	if len(ips) == 0 {
		return nil
	}
	out := make([]string, len(ips))
	for i, ip := range ips {
		out[i] = ip.String()
	}
	return out
}
