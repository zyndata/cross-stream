package pep

import "github.com/zyndata/cross-stream/internal/wire"

// InitWindow is a new stream's receive window. It grows with the bytes the
// reader took (winLocked), so idle streams hold little of the memory cap
// and a bulk stream still reaches Config.Window within a few round trips.
const InitWindow = 256 << 10

// winLocked is st's receive window now: twice the bytes read so far, at
// least InitWindow, at most Config.Window. Credit already granted is never
// taken back (WINDOW only raises), so it only grows.
func (s *Session) winLocked(st *Stream) uint64 {
	w := uint64(s.cfg.Window)
	return min(w, max(min(InitWindow, w), 2*st.readOff))
}

// wantGrantLocked reports whether less than half of st's window is left.
func (s *Session) wantGrantLocked(st *Stream) bool {
	return st.rcvMax-st.readOff < s.winLocked(st)/2
}

// grantLocked extends st's receive window to readOff + winLocked as far as
// the session memory cap allows, and tells the peer when it changed.
func (s *Session) grantLocked(st *Stream) {
	want := st.readOff + s.winLocked(st)
	if st.finished || want <= st.rcvMax {
		return
	}
	// Every stream keeps at least MinWindow of credit, cap or not: idle
	// streams hold their windows, and a new one must still move.
	avail := max(s.cfg.MemCap-s.granted, min(MinWindow, s.cfg.Window/4)-int(st.rcvMax-st.readOff))
	inc := min(int(want-st.rcvMax), avail)
	if inc <= 0 {
		return
	}
	st.rcvMax += uint64(inc)
	s.granted += inc
	if st.announced { // the first window goes out with OPEN / OPEN_RESULT
		_ = s.sendLocked(&wire.StreamWindow{StreamID: st.id, MaxOffset: st.rcvMax})
	}
}
