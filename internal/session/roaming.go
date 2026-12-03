package session

import "net/netip"

// Source-address roaming: a known path follows the source of its newest
// authenticated packet of the current keys. "Newest" is per path: the send
// counter is shared by all paths of a session, so a packet on a slower path
// is nearly always overtaken by later ones on a faster path, and a
// session-wide check kept a slower path on its old address for as long as
// the other paths carried traffic. A delayed packet of the same path still
// never moves it back.

// newerLocked reports whether counter, opened with the keys of generation
// gen, is above every counter received on p with those keys (new keys start
// the count again).
func (p *Path) newerLocked(gen, counter uint64) bool {
	return p.rxGen != gen || counter > p.rxTop
}

// noteCounterLocked records an accepted counter of the current keys.
func (p *Path) noteCounterLocked(gen, counter uint64) {
	if p.rxGen != gen {
		p.rxGen, p.rxTop = gen, counter
		return
	}
	p.rxTop = max(p.rxTop, counter)
}

// setPathLocked records a path; it returns true for a new path or a changed
// address. A stream path spread over several TCP connections (phase 20)
// moves between their source ports all the time: a new port from the same
// IP on a stream path follows the connection but is not a change.
func (s *Session) setPathLocked(id uint8, addr netip.AddrPort, conn Sender) bool {
	now := s.now()
	p, ok := s.paths[id]
	if !ok {
		p = &Path{ID: id, Addr: addr, Conn: conn, LastRecv: now, Stream: isStream(conn)}
		p.seeStreamLocked(conn, addr, now)
		s.paths[id] = p
		return true
	}
	sameStreamIP := p.Stream && isStream(conn) && p.Addr.Addr() == addr.Addr()
	changed := p.Addr != addr && !sameStreamIP
	p.Addr, p.Conn, p.LastRecv = addr, conn, now
	if changed {
		p.Stream = isStream(conn)
		p.streams = nil
	}
	p.seeStreamLocked(conn, addr, now)
	return changed
}
