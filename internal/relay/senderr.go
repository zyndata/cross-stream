package relay

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// sendErrLogEvery is the shortest gap between two log lines about failed
// sends in one direction.
const sendErrLogEvery = 10 * time.Second

// sendErrs counts packets the phone failed to send in one direction (the
// kernel refused them: EMSGSIZE, ENOBUFS, ENETUNREACH...; or a stream
// connection's queue was full) and logs them rate-limited: the first failure
// at once, then at most one line per sendErrLogEvery with the number of
// failures since the previous line. Without it such losses looked like
// carrier loss: no counter grew and the Debug line never reached the log.
type sendErrs struct {
	n atomic.Uint64 // cumulative since the relay started

	mu       sync.Mutex
	last     time.Time // previous log line, zero = none yet
	unlogged uint64    // failures since the previous line
}

// add counts one failed send of msg to ep and logs it if the rate allows.
func (s *sendErrs) add(log *slog.Logger, now time.Time, msg, ep string, err error) {
	s.n.Add(1)
	s.mu.Lock()
	s.unlogged++
	if !s.last.IsZero() && now.Sub(s.last) < sendErrLogEvery {
		s.mu.Unlock()
		return
	}
	n := s.unlogged
	s.last, s.unlogged = now, 0
	s.mu.Unlock()
	log.Warn(msg, "ep", ep, "failures", n, "err", err)
}
