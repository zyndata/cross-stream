package hub

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/crypto"
	"github.com/zyndata/cross-stream/internal/session"
	"github.com/zyndata/cross-stream/internal/wire"
)

// initRecorder is an uplink sender that records when INITs went out.
type initRecorder struct {
	start time.Time
	mu    sync.Mutex
	at    []time.Duration
}

func (r *initRecorder) WriteToUDPAddrPort(b []byte, _ netip.AddrPort) (int, error) {
	r.mu.Lock()
	r.at = append(r.at, time.Since(r.start))
	r.mu.Unlock()
	return len(b), nil
}

func (r *initRecorder) times() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Duration(nil), r.at...)
}

// TestHandshakeTiming: a pass without an uplink is not an attempt (the
// backoff does not grow while nothing can be sent), a new path wakes the
// handshake at once, and a lower probe interval re-arms a pending wait.
// Before the fix the first INIT after a path appeared waited out the grown
// backoff (up to 8 s; Dell log 2026-12-02: 6.5 s) and leaving DIRECT kept a
// 30-s probe wait running.
func TestHandshakeTiming(t *testing.T) {
	const ms = time.Millisecond
	type probeAt struct{ at, every time.Duration }
	type linkAt struct {
		at time.Duration
		up bool // the uplink appears (and the daemon calls AddPath when addPath) or goes
	}
	type window struct{ lo, hi time.Duration }
	upNow := []linkAt{{0, true}}
	tests := []struct {
		name     string
		attempts int
		links    []linkAt // the uplink is down until the first change
		addPath  bool
		probes   []probeAt
		run      time.Duration
		want     []window // when each INIT goes out
		wantErr  error
	}{
		{name: "path after none, woken by AddPath", links: []linkAt{{1500 * ms, true}}, addPath: true, run: 3100 * ms,
			want: []window{{1500 * ms, 1900 * ms}, {2500 * ms, 2950 * ms}}},
		{name: "path after none, found by the poll", links: []linkAt{{1500 * ms, true}}, run: 3200 * ms,
			want: []window{{1500 * ms, 2100 * ms}, {2500 * ms, 3150 * ms}}},
		{name: "path back after a gap: the backoff starts over", links: []linkAt{{0, true}, {200 * ms, false}, {1500 * ms, true}},
			addPath: true, run: 3100 * ms,
			want: []window{{0, 300 * ms}, {1500 * ms, 1900 * ms}, {2500 * ms, 2950 * ms}}},
		{name: "leaving DIRECT retries at once", links: upNow, probes: []probeAt{{0, ProbeEvery}, {300 * ms, 0}},
			run: 1500 * ms, want: []window{{0, 300 * ms}, {900 * ms, 1400 * ms}}},
		{name: "entering DIRECT does not stretch a running wait", links: upNow, probes: []probeAt{{300 * ms, ProbeEvery}},
			run: 1600 * ms, want: []window{{0, 300 * ms}, {900 * ms, 1450 * ms}}},
		{name: "enroll stays bounded without an uplink", attempts: 1, run: 3 * time.Second, wantErr: ErrNoResponse},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			local, err := crypto.GenerateKeypair()
			if err != nil {
				t.Fatal(err)
			}
			server, err := crypto.GenerateKeypair()
			if err != nil {
				t.Fatal(err)
			}
			rec := &initRecorder{}
			var up atomic.Bool
			c := &Client{Key: local, ServerKey: server.Public, Log: slog.New(slog.DiscardHandler)}
			c.Uplink = func() (uint8, session.Sender, bool) {
				if up.Load() {
					return 7, rec, true
				}
				return 0, nil, false
			}
			c.init()
			for _, p := range tc.probes {
				if p.at == 0 {
					c.SetProbeEvery(p.every)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), tc.run)
			defer cancel()
			rec.start = time.Now()
			var wg sync.WaitGroup
			defer wg.Wait()
			if len(tc.links) > 0 && tc.links[0].at == 0 {
				up.Store(tc.links[0].up)
			}
			wg.Go(func() {
				for _, l := range tc.links {
					if l.at == 0 {
						continue
					}
					time.Sleep(time.Until(rec.start.Add(l.at)))
					up.Store(l.up)
					if l.up && tc.addPath {
						c.AddPath(7, netip.MustParseAddrPort("192.0.2.1:5000"), rec, wire.PathConfig{})
					}
				}
			})
			for _, p := range tc.probes {
				if p.at > 0 {
					wg.Go(func() {
						time.Sleep(p.at)
						c.SetProbeEvery(p.every)
					})
				}
			}
			began := time.Now()
			_, _, _, err = c.handshake(ctx, tc.attempts)
			took := time.Since(began)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || took >= 2*time.Second {
					t.Fatalf("err %v after %v, want %v within 2 s", err, took, tc.wantErr)
				}
			} else if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err %v, want the context deadline", err)
			}
			got := rec.times()
			if len(got) != len(tc.want) {
				t.Fatalf("INITs at %v, want %d in %v", got, len(tc.want), tc.want)
			}
			for i, w := range tc.want {
				if got[i] < w.lo || got[i] > w.hi {
					t.Fatalf("INIT %d at %v, want %v..%v (all: %v)", i, got[i], w.lo, w.hi, got)
				}
			}
		})
	}
}

// pathInit is one INIT a test path sent: the path id in its header, the
// path whose sender it went through, and when.
type pathInit struct {
	path, via uint8
	at        time.Duration
}

// initLog records the INITs of all test paths.
type initLog struct {
	start time.Time
	mu    sync.Mutex
	inits []pathInit
}

// pathSender is a test path's sender: it records every INIT in log.
type pathSender struct {
	id  uint8
	log *initLog
}

func (s pathSender) WriteToUDPAddrPort(b []byte, _ netip.AddrPort) (int, error) {
	h, _, err := wire.ParseHeader(b)
	if err != nil {
		return 0, err
	}
	s.log.mu.Lock()
	s.log.inits = append(s.log.inits, pathInit{path: h.PathID, via: s.id, at: time.Since(s.log.start)})
	s.log.mu.Unlock()
	return len(b), nil
}

// TestHandshakeAddedPath: the uplink choice keeps returning path 7, which
// never answers (round-robin can land there each time). A path AddPath adds
// meanwhile gets the next INIT, 1 s after the pending one at the latest.
// Before the fix the wake only re-read the backoff: the next INIT waited
// it out (up to 8 s, 30 s while DIRECT probes) and went on path 7 again.
// One such INIT per path in a handshake; Enroll keeps its pace.
func TestHandshakeAddedPath(t *testing.T) {
	const ms = time.Millisecond
	type addAt struct {
		at time.Duration
		id uint8
	}
	type window struct {
		path   uint8
		lo, hi time.Duration
	}
	tests := []struct {
		name     string
		attempts int
		probe    time.Duration
		adds     []addAt
		run      time.Duration
		want     []window // the path and time of each INIT
	}{
		// 9 goes at once (INIT 2 is 1.5 s old), 11 1 s after 9's INIT, not 4 s.
		{name: "two paths added in a long wait", adds: []addAt{{2500 * ms, 9}, {2500 * ms, 11}}, run: 3800 * ms,
			want: []window{{7, 0, 300 * ms}, {7, 900 * ms, 1400 * ms}, {9, 2500 * ms, 2850 * ms},
				{11, 3400 * ms, 3750 * ms}}},
		{name: "added during the first wait: the next INIT", adds: []addAt{{300 * ms, 9}}, run: 1500 * ms,
			want: []window{{7, 0, 300 * ms}, {9, 900 * ms, 1400 * ms}}},
		{name: "DIRECT probing does not hold it 30 s", probe: ProbeEvery, adds: []addAt{{1500 * ms, 9}}, run: 1900 * ms,
			want: []window{{7, 0, 300 * ms}, {9, 1500 * ms, 1850 * ms}}},
		{name: "once per path: a flapping path keeps the backoff", adds: []addAt{{300 * ms, 9}, {1200 * ms, 9}},
			run: 2300 * ms, want: []window{{7, 0, 300 * ms}, {9, 900 * ms, 1400 * ms}}},
		{name: "enroll keeps its pace", attempts: 5, adds: []addAt{{300 * ms, 9}}, run: 1500 * ms,
			want: []window{{7, 0, 300 * ms}, {7, 900 * ms, 1400 * ms}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel() // the cases mostly sleep
			local, err := crypto.GenerateKeypair()
			if err != nil {
				t.Fatal(err)
			}
			server, err := crypto.GenerateKeypair()
			if err != nil {
				t.Fatal(err)
			}
			il := &initLog{start: time.Now()}
			c := &Client{Key: local, ServerKey: server.Public, Log: slog.New(slog.DiscardHandler)}
			c.Uplink = func() (uint8, session.Sender, bool) { return 7, pathSender{7, il}, true }
			c.init()
			c.SetProbeEvery(tc.probe)
			ctx, cancel := context.WithTimeout(context.Background(), tc.run)
			defer cancel()
			var wg sync.WaitGroup
			defer wg.Wait()
			wg.Go(func() {
				for _, a := range tc.adds {
					time.Sleep(time.Until(il.start.Add(a.at)))
					c.AddPath(a.id, netip.MustParseAddrPort("192.0.2.1:5000"), pathSender{a.id, il}, wire.PathConfig{})
				}
			})
			if _, _, _, err := c.handshake(ctx, tc.attempts); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err %v, want the context deadline", err)
			}
			wg.Wait()
			il.mu.Lock()
			got := append([]pathInit(nil), il.inits...)
			il.mu.Unlock()
			if len(got) != len(tc.want) {
				t.Fatalf("INITs %v, want %d: %v", got, len(tc.want), tc.want)
			}
			for i, w := range tc.want {
				if g := got[i]; g.path != w.path || g.via != w.path || g.at < w.lo || g.at > w.hi {
					t.Fatalf("INIT %d %+v, want path %d at %v..%v (all: %v)", i, g, w.path, w.lo, w.hi, got)
				}
			}
		})
	}
}
