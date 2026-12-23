package mesh

import (
	"github.com/libp2p/go-libp2p/core/control"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

// admissionGater refuses connections to and from any peer that is not an
// admitted member, so strangers can't talk to a node at all (including using a
// public member as a relay). Configured seeds are also allowed, because a
// brand-new node doesn't yet hold its seed's admission record; it learns it in
// the first table sync. Talking to a seed grants it nothing: its member record
// is ignored and its commands need an operator signature anyway.
type admissionGater struct {
	auth  *AuthStore
	seeds map[peer.ID]bool
}

func newAdmissionGater(auth *AuthStore, seeds []peer.AddrInfo) *admissionGater {
	g := &admissionGater{auth: auth, seeds: map[peer.ID]bool{}}
	for _, s := range seeds {
		g.seeds[s.ID] = true
	}
	return g
}

func (g *admissionGater) allowed(p peer.ID) bool {
	if g.auth.Revoked(p) {
		return false
	}
	return g.auth.Admitted(p) || g.seeds[p]
}

func (g *admissionGater) InterceptPeerDial(p peer.ID) bool { return g.allowed(p) }

func (g *admissionGater) InterceptAddrDial(peer.ID, ma.Multiaddr) bool { return true }

// InterceptAccept runs before the remote peer is known; InterceptSecured
// decides.
func (g *admissionGater) InterceptAccept(network.ConnMultiaddrs) bool { return true }

func (g *admissionGater) InterceptSecured(_ network.Direction, p peer.ID, _ network.ConnMultiaddrs) bool {
	return g.allowed(p)
}

func (g *admissionGater) InterceptUpgraded(network.Conn) (bool, control.DisconnectReason) {
	return true, 0
}
