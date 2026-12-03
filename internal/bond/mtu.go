package bond

import (
	"time"

	"github.com/zyndata/cross-stream/internal/wire"
)

// Path MTU probing (outer datagram sizes, largest first). A round sends the
// sizes above the path's MTU; while none of them has got through a PONG
// timeout later, one MinPathMTU probe follows (464XLAT paths pass only that:
// they learn their MTU in a fraction of a second, not after every round).
var probeSizes = []int{1452, 1400, 1340, 1280}

// Path MTU bounds. A path where no probe got through gets MinPathMTU: the
// UDP payload of an IPv4 datagram through Android's 464XLAT (clatd), whose
// IPv4 MTU is the 1280-byte IPv6 minimum less 28 (IPv6 header growth and a
// fragment header): 1252 - 20 - 8.
const (
	MinPathMTU   = 1224
	MinTunnelMTU = MinPathMTU - IPOverhead
	probeRetries = 2
	probeWait    = 3 * time.Second
)

// probeTSBit marks MTU probe timestamps.
const probeTSBit = 1 << 63

// maxDatagram is the largest outer datagram p may carry: its probed MTU, or
// MinPathMTU while no probe has answered (a 464XLAT path drops anything
// bigger, so an unprobed path gets nothing it might not carry).
func (p *path) maxDatagram() int {
	if p.mtu == 0 {
		return MinPathMTU
	}
	return p.mtu
}

// fitsNoPath reports whether no live path that may carry data can ever take
// a datagram of size outer bytes. It is false while such a path is not
// probed yet (its MTU may turn out big enough) and when there is none.
func (e *Engine) fitsNoPath(size int) bool {
	largest := 0
	for _, p := range e.order {
		if _, ok := p.dataClass(); !ok || p.state == Dead {
			continue
		}
		if p.mtu == 0 {
			return false
		}
		largest = max(largest, p.mtu)
	}
	return largest > 0 && size > largest
}

// TunnelMTU is the largest IP packet that fits every live path (an
// unprobed one counts as MinPathMTU).
func (e *Engine) TunnelMTU() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.tunnelMTU()
}

// CachedIPLimit is the largest IP packet some live data path can carry, as
// of the last Tick (a running session ticks at least every
// tickGranularity), read without the engine lock: a check on every packet
// costs one atomic load. Unlike TunnelMTU (the smallest path, for xs0) it
// is the largest path, and the cap MaxTunnelMTU while a live data path is
// not probed yet or none is live: a packet above it is one the engine
// would drop (fitsNoPath), never one it only has to hold or send on a
// bigger path.
func (e *Engine) CachedIPLimit() int { return int(e.ipLimit.Load()) }

func (e *Engine) ipLimitLocked() int {
	largest := 0
	for _, p := range e.order {
		if _, ok := p.dataClass(); !ok || p.state == Dead {
			continue
		}
		if p.mtu == 0 {
			return e.cfg.MaxTunnelMTU
		}
		largest = max(largest, p.mtu)
	}
	if largest == 0 {
		return e.cfg.MaxTunnelMTU
	}
	return max(min(e.cfg.MaxTunnelMTU, largest-IPOverhead), MinTunnelMTU)
}

func (e *Engine) tunnelMTU() int {
	m := e.cfg.MaxTunnelMTU
	for _, p := range e.order {
		if p.state != Dead {
			m = min(m, p.maxDatagram()-IPOverhead)
		}
	}
	return max(m, MinTunnelMTU)
}

// ReprobeMTU forgets a path's MTU and learns it again: its transport or
// network changed (probes over TCP/WSS always pass; another route may carry
// less). Until a probe answers, the path counts as MinPathMTU. The rounds
// start after the given delay (a relay first has to switch its server
// connection), or when the path comes back if it is DEAD.
func (e *Engine) ReprobeMTU(id uint8, after time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.paths[id]
	if p == nil {
		return
	}
	clear(p.probes) // answers to earlier probes say nothing about the new route
	p.mtu, p.floorAt, p.probesLeft = 0, time.Time{}, 0
	if p.state != Dead { // a DEAD path starts the rounds in becomeAlive
		p.probesLeft, p.nextProbe = 1+probeRetries, e.cfg.Now().Add(after)
	}
	e.kick()
}

// probeMTU sends the padded MTU probes of an alive path.
func (e *Engine) probeMTU(now time.Time, p *path) {
	if p.state == Dead {
		return
	}
	if !p.floorAt.IsZero() && !now.Before(p.floorAt) {
		p.floorAt = time.Time{}
		if p.mtu == 0 { // nothing bigger got through: does the floor?
			e.sendProbe(now, p, len(probeSizes), MinPathMTU)
		}
	}
	if now.Before(p.nextProbe) {
		return
	}
	if p.probesLeft == 0 {
		if p.mtu == 0 && !p.nextProbe.IsZero() {
			p.mtu = MinPathMTU
		}
		return
	}
	if p.mtu >= probeSizes[0] {
		p.probesLeft = 0
		return
	}
	p.probesLeft--
	p.nextProbe = now.Add(probeWait)
	if p.mtu == 0 {
		p.floorAt = now.Add(p.pongTimeout())
	}
	for i, size := range probeSizes {
		if size <= p.mtu {
			break // a later round only looks for more
		}
		e.sendProbe(now, p, i, size)
	}
}

// sendProbe sends probe i of a round: a PING padded to size outer bytes.
func (e *Engine) sendProbe(now time.Time, p *path, i, size int) {
	ts := probeTSBit | e.ts(now)<<3 | uint64(i) // never equal to a plain ping's ts
	p.probes[ts] = size
	pad := size - DatagramOverhead - wire.FrameHeaderLen - 8
	e.transmit(now, p, &wire.Ping{TS: ts, Padding: pad})
}
