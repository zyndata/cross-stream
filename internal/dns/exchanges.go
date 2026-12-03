package dns

import (
	"encoding/binary"
	"slices"
)

// Port is the DNS server port: UDP flows to it may end once answered.
const Port = 53

// maxPending bounds the queries an Exchanges follows; more in flight and
// the flow is treated like any other UDP flow.
const maxPending = 16

// Exchanges follows the DNS queries and answers of one proxied UDP flow,
// so the proxy can end the flow once every query has its answer instead of
// keeping it for the idle timeout: resolvers (the hub forwarder included)
// use a new source port, so a new flow, for every query. A datagram that
// is not a DNS query (or answer) marks the flow as something else on port
// 53 (a VPN, say), which then never ends early. Not safe for concurrent
// use.
type Exchanges struct {
	pending []uint16 // ids of queries without an answer
	other   bool
}

// Query records a datagram sent to the server.
func (x *Exchanges) Query(b []byte) {
	if x.other {
		return
	}
	if len(b) < headerLen || binary.BigEndian.Uint16(b[2:])&flagQR != 0 || len(x.pending) >= maxPending {
		x.other, x.pending = true, nil
		return
	}
	if id := binary.BigEndian.Uint16(b); !slices.Contains(x.pending, id) { // a retry keeps its id
		x.pending = append(x.pending, id)
	}
}

// Answer records a datagram from the server and reports whether it
// answered the last open query: the flow may end now.
func (x *Exchanges) Answer(b []byte) bool {
	if x.other {
		return false
	}
	if len(b) < headerLen || binary.BigEndian.Uint16(b[2:])&flagQR == 0 {
		x.other, x.pending = true, nil
		return false
	}
	i := slices.Index(x.pending, binary.BigEndian.Uint16(b))
	if i < 0 {
		return false // a repeated answer or one for another query
	}
	x.pending = slices.Delete(x.pending, i, i+1)
	return len(x.pending) == 0
}
