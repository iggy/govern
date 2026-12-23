package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"golang.org/x/sys/unix"

	"github.com/iggy/govern/pkg/meshdata"
)

// memberRecordDomain is prepended to the payload before signing so a member
// record signature can never be replayed as a signature over some other govern
// message (e.g. a command), even though both are signed with Ed25519 keys.
const memberRecordDomain = "govern/member-record/v1\x00"

// Version is the govern version advertised in member records. It can be set at
// build time with -ldflags "-X github.com/iggy/govern/pkg/mesh.Version=...";
// otherwise the module version from the build info is used.
var Version = buildVersion()

func buildVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		// "(devel)" -> "devel": templates only see versions made of safe
		// characters (see meshdata)
		return strings.Trim(bi.Main.Version, "()")
	}
	return "unknown"
}

// Sentinel errors returned when a member record is rejected.
var (
	ErrBadSignature   = errors.New("member record signature is invalid")
	ErrPeerIDMismatch = errors.New("member record peer id does not match signing key")
	ErrWrongCluster   = errors.New("member record belongs to a different cluster")
)

// FactSummary is the small, non-sensitive subset of facts every member
// publishes about itself. Full facts are fetched on demand with a facts command.
type FactSummary = meshdata.FactSummary

// localFactSummary describes this machine without running the (slow) full fact
// gatherers. It is rebuilt for every heartbeat, so it must stay cheap: FQDN
// needs DNS and is looked up separately (lookupFQDN).
func localFactSummary(fqdn string) FactSummary {
	fs := FactSummary{
		OS: runtime.GOOS, Arch: runtime.GOARCH, FQDN: fqdn, CPUs: runtime.NumCPU(),
		IPs: localIPs(), PrimaryIP: primaryIP(),
	}
	if data, err := os.ReadFile("/etc/os-release"); err == nil {
		kv := parseOSRelease(string(data))
		fs.Distro = kv["ID"]
		fs.DistroVersion = kv["VERSION_ID"]
	}
	var uts unix.Utsname
	if err := unix.Uname(&uts); err == nil {
		fs.Kernel = unix.ByteSliceToString(uts.Release[:])
	}
	var si unix.Sysinfo_t
	if err := unix.Sysinfo(&si); err == nil {
		fs.MemoryTotal = uint64(si.Totalram) * uint64(si.Unit)
	}
	return fs
}

// localIPs returns the global unicast addresses (private ranges included) of
// every up, non-loopback interface.
func localIPs() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var ips []netip.Addr
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(ipn.IP)
			if ok && ip.Unmap().IsGlobalUnicast() {
				ips = append(ips, ip.Unmap())
			}
		}
	}
	return meshdata.SortIPs(ips)
}

// primaryIP returns the source address the kernel picks for the default route,
// IPv4 first, or "" if there is none. Connecting a UDP socket only consults
// the routing table; no packet is sent. The destinations are documentation
// addresses, which no host routes specially, so they follow the default route.
func primaryIP() string {
	for _, dst := range []string{"192.0.2.1:9", "[2001:db8::1]:9"} {
		conn, err := net.Dial("udp", dst)
		if err != nil {
			continue
		}
		addr, ok := conn.LocalAddr().(*net.UDPAddr)
		_ = conn.Close()
		if !ok {
			continue
		}
		if ip, ok := netip.AddrFromSlice(addr.IP); ok && ip.Unmap().IsGlobalUnicast() {
			return ip.Unmap().String()
		}
	}
	return ""
}

// fqdnTimeout bounds the DNS lookups behind lookupFQDN.
const fqdnTimeout = 3 * time.Second

// lookupFQDN returns host's fully qualified name ("" if it doesn't resolve to
// one), roughly what `hostname -f` prints: host itself if it has a dot, else
// the canonical name, else a reverse lookup of its addresses, whichever is
// host plus a domain.
func lookupFQDN(ctx context.Context, host string) string {
	if host == "" || strings.Contains(host, ".") {
		return host
	}
	ctx, cancel := context.WithTimeout(ctx, fqdnTimeout)
	defer cancel()
	prefix := strings.ToLower(host) + "."
	qualified := func(name string) string {
		name = strings.TrimSuffix(name, ".")
		if strings.HasPrefix(strings.ToLower(name), prefix) && meshdata.ValidHostname(name) {
			return name
		}
		return ""
	}
	r := net.DefaultResolver
	if cname, err := r.LookupCNAME(ctx, host); err == nil {
		if f := qualified(cname); f != "" {
			return f
		}
	}
	addrs, _ := r.LookupHost(ctx, host)
	for _, a := range addrs {
		names, _ := r.LookupAddr(ctx, a)
		for _, n := range names {
			if f := qualified(n); f != "" {
				return f
			}
		}
	}
	return ""
}

// MemberRecord is what a node says about itself. It is signed with the node's
// own libp2p identity key, so anyone may relay it but nobody can forge it.
type MemberRecord struct {
	PeerID    string      `json:"peer_id"`
	Cluster   string      `json:"cluster"`
	Hostname  string      `json:"hostname"`
	Addrs     []string    `json:"addrs,omitempty"`
	Roles     []string    `json:"roles,omitempty"` // unused: roles come only from admission records
	Facts     FactSummary `json:"facts"`
	Version   string      `json:"version"`
	Seq       uint64      `json:"seq"` // strictly increasing per node; newer wins
	Timestamp time.Time   `json:"timestamp"`
}

// SignedMemberRecord is the wire and on-disk form of a MemberRecord. Record
// holds the exact JSON bytes that were signed. It is deliberately []byte
// (base64 in JSON) rather than json.RawMessage: encoders such as MarshalIndent
// reformat raw messages, which would break the signature.
type SignedMemberRecord struct {
	Record    []byte `json:"record"`
	Signature []byte `json:"signature"`
}

// SignMemberRecord serializes and signs rec with key. rec.PeerID must be the
// PeerID derived from key.
func SignMemberRecord(rec MemberRecord, key crypto.PrivKey) (*SignedMemberRecord, error) {
	pid, err := peer.IDFromPrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("derive peer id: %w", err)
	}
	if rec.PeerID != pid.String() {
		return nil, ErrPeerIDMismatch
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return nil, fmt.Errorf("marshal member record: %w", err)
	}
	sig, err := key.Sign(append([]byte(memberRecordDomain), data...))
	if err != nil {
		return nil, fmt.Errorf("sign member record: %w", err)
	}
	return &SignedMemberRecord{Record: data, Signature: sig}, nil
}

// Open verifies the signature and returns the decoded record. The signing key
// is the one embedded in the record's own PeerID (Ed25519 PeerIDs inline their
// public key), so a valid record can only have been produced by that node.
// If cluster is non-empty the record must belong to it.
func (s *SignedMemberRecord) Open(cluster string) (MemberRecord, error) {
	var rec MemberRecord
	if err := json.Unmarshal(s.Record, &rec); err != nil {
		return rec, fmt.Errorf("decode member record: %w", err)
	}
	pid, err := peer.Decode(rec.PeerID)
	if err != nil {
		return rec, fmt.Errorf("member record peer id: %w", err)
	}
	pub, err := pid.ExtractPublicKey()
	if err != nil {
		return rec, fmt.Errorf("member record public key: %w", err)
	}
	ok, err := pub.Verify(append([]byte(memberRecordDomain), s.Record...), s.Signature)
	if err != nil || !ok {
		return rec, ErrBadSignature
	}
	if cluster != "" && rec.Cluster != cluster {
		return rec, fmt.Errorf("%w: %q", ErrWrongCluster, rec.Cluster)
	}
	return rec, nil
}

// parseOSRelease parses the KEY=value lines of /etc/os-release.
func parseOSRelease(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || k == "" || strings.HasPrefix(k, "#") {
			continue
		}
		out[k] = strings.Trim(v, `"'`)
	}
	return out
}
