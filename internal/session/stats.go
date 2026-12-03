package session

import (
	"time"

	"github.com/zyndata/cross-stream/internal/bond"
)

// Stats is a snapshot of session counters.
type Stats struct {
	ID       uint32
	RxBytes  uint64
	TxBytes  uint64
	LastRecv time.Time
	// Packets Open dropped, counted before authentication (like IPsec's
	// replay check): TooOld had a counter below the replay window (it came
	// too late, e.g. behind a TCP/WSS stall, or replays such a packet);
	// Rejected failed authentication, repeated a counter or was too short.
	TooOld   uint64
	Rejected uint64
	Paths    []Path
	Bond     bond.Stats
}

// Stats returns a snapshot of the session counters, paths (sorted by id) and
// bonding engine.
func (s *Session) Stats() Stats {
	s.mu.Lock()
	st := Stats{ID: s.id, RxBytes: s.rxBytes.Load(), TxBytes: s.txBytes.Load(), LastRecv: s.last,
		TooOld: s.tooOld.Load(), Rejected: s.rejected.Load()}
	for id := 0; id < 256; id++ {
		if p, ok := s.paths[uint8(id)]; ok {
			st.Paths = append(st.Paths, *p)
		}
	}
	s.mu.Unlock()
	st.Bond = s.bond.Stats()
	return st
}
