package hub

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/bond"
	"github.com/zyndata/cross-stream/internal/control"
)

// TestEpResolver: while no path works the names are looked up after 30 s,
// then at a doubling gap; a redial is asked for only when the answer
// differs from the addresses of the last time a path worked, and the relays
// redial when the hub cannot look the names up (no DNS of its own).
func TestEpResolver(t *testing.T) {
	const a, b = "192.0.2.1", "198.51.100.7"
	type ev struct {
		at      int // second
		working bool
		want    lookupKind
		addrs   string // the lookup's answer ("" = it failed)
		act     rrAction
	}
	none := func(at int, working bool) ev { return ev{at: at, working: working} }
	tests := []struct {
		name string
		evs  []ev
	}{
		{"same address: no redial, gap doubles", []ev{
			{0, true, lookupKnown, a, rrNone},
			none(1, false), none(30, false),
			{31, false, lookupCheck, a, rrNone},
			none(60, false),
			{61, false, lookupCheck, a, rrNone},
			none(120, false),
			{121, false, lookupCheck, a, rrNone},
			{241, false, lookupCheck, a, rrNone},
			{481, false, lookupCheck, a, rrNone},
			none(780, false),
			{781, false, lookupCheck, a, rrNone}, // at most reresolveMax apart
		}},
		{"new address: redial until a path works", []ev{
			{0, true, lookupKnown, a, rrNone},
			none(1, false),
			{31, false, lookupCheck, b, rrRedial},
			{61, false, lookupCheck, b, rrRedial},
			{62, true, lookupKnown, b, rrNone},
			none(63, true),
			none(64, false),
			{94, false, lookupCheck, b, rrNone},
		}},
		// A hub with no link of its own has no DNS while no path works:
		// before, nothing redialled and it stayed off the server.
		{"failed lookups: the relays redial", []ev{
			{0, true, lookupKnown, "", rrNone},
			none(1, false),
			{31, false, lookupCheck, "", rrRelays},
			{61, false, lookupCheck, "", rrRelays},
			{121, false, lookupCheck, a, rrNone}, // nothing known: taken as known
			{241, false, lookupCheck, b, rrRedial},
			{481, false, lookupCheck, "", rrRelays},
		}},
		{"short outage: no lookup", []ev{
			{0, true, lookupKnown, a, rrNone},
			none(1, false), none(29, false),
			{30, true, lookupKnown, a, rrNone},
		}},
	}
	t0 := time.Unix(1_700_000_000, 0)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var r epResolver
			for i, e := range tc.evs {
				kind := r.tick(t0.Add(time.Duration(e.at)*time.Second), e.working)
				if kind != e.want {
					t.Fatalf("event %d (+%d s): lookup %d, want %d", i, e.at, kind, e.want)
				}
				if kind == lookupNone {
					continue
				}
				var addrs []netip.Addr
				if e.addrs != "" {
					addrs = []netip.Addr{netip.MustParseAddr(e.addrs)}
				}
				if got := r.result(kind, addrs); got != e.act {
					t.Fatalf("event %d (+%d s): action %d, want %d", i, e.at, got, e.act)
				}
			}
		})
	}
	t.Run("a path came back during a failed check: nothing", func(t *testing.T) {
		var r epResolver
		r.tick(t0, false)
		kind := r.tick(t0.Add(reresolveAfter), false)
		r.tick(t0.Add(reresolveAfter+time.Second), true)
		if kind != lookupCheck {
			t.Fatalf("lookup %d, want a check", kind)
		}
		if got := r.result(kind, nil); got != rrNone {
			t.Fatalf("action %d, want none", got)
		}
	})
}

// fakeDNS answers every name with one address, or fails (fail: the hub has
// no DNS).
type fakeDNS struct {
	mu    sync.Mutex
	addr  netip.Addr
	fail  bool
	calls int
}

func (f *fakeDNS) lookup(_ context.Context, network, _ string) ([]netip.Addr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if network != "ip4" {
		return nil, errors.New("not ip4")
	}
	if f.fail {
		return nil, errors.New("no DNS server reachable")
	}
	return []netip.Addr{f.addr}, nil
}

func (f *fakeDNS) set(a string) {
	f.mu.Lock()
	f.addr = netip.MustParseAddr(a)
	f.mu.Unlock()
}

func (f *fakeDNS) setFail(fail bool) {
	f.mu.Lock()
	f.fail = fail
	f.mu.Unlock()
}

// rrHub is a hub with two local paths (ids 1, 2) and relay r1 (id 3) on a
// DNS-name endpoint, for reresolve tests.
type rrHub struct {
	d   *Daemon
	lps []*localPath
	dns *fakeDNS
	got chan control.Message // what the relay received
	t0  time.Time
}

func newRRHub(t *testing.T, ep string) *rrHub {
	t.Helper()
	d, lps := fallbackDaemon([]string{ep}, 2)
	h := &rrHub{d: d, lps: lps, dns: &fakeDNS{}, got: make(chan control.Message, 16), t0: time.Unix(1_700_000_000, 0)}
	h.dns.set("192.0.2.1")
	d.cfg.LookupIP = h.dns.lookup
	rc := &relayPath{d: d}
	rc.rec.ID, rc.rec.PathID = "r1", 3
	var relayEnd *control.Conn
	rc.ctl, relayEnd = ctlPair(t)
	rc.setEP(ep)
	d.relays["r1"] = rc
	go func() {
		for {
			m, err := relayEnd.Recv()
			if err != nil {
				return
			}
			h.got <- m
		}
	}()
	return h
}

// tick runs reresolve at second s with every path in state and waits for
// its lookup.
func (h *rrHub) tick(s int, state bond.State) {
	st := bond.Stats{}
	for id := uint8(1); id <= 3; id++ {
		st.Paths = append(st.Paths, bond.PathStats{ID: id, State: state.String()})
	}
	h.d.reresolve(context.Background(), h.t0.Add(time.Duration(s)*time.Second), st)
	h.d.rr.wg.Wait()
}

// kicked counts the local paths redialled since the last call.
func (h *rrHub) kicked() int {
	n := 0
	for _, lp := range h.lps {
		select {
		case <-lp.kick:
			n++
		default:
		}
	}
	return n
}

// relayEndpoints counts the endpoint messages the relay got (each one
// redials it) within wait, which must be ep.
func (h *rrHub) relayEndpoints(t *testing.T, ep string, wait time.Duration) int {
	t.Helper()
	n := 0
	deadline := time.After(wait)
	for {
		select {
		case m := <-h.got:
			if e, ok := m.(*control.Endpoint); !ok || e.ServerEP != ep {
				t.Fatalf("relay got %#v, want its endpoint", m)
			}
			n++
		case <-deadline:
			return n
		}
	}
}

// TestReresolveRedials: after the server's DDNS name moves to a new address
// while no path works, the local paths redial and the relay gets its
// endpoint again (it redials on it). Before, every UDP path kept sending to
// the old address and a hub with two or more paths stayed off the server.
func TestReresolveRedials(t *testing.T) {
	const udp = "udp://server.example.test:51900"
	h := newRRHub(t, udp)
	h.tick(0, bond.Alive)
	for s := 1; s <= 31; s++ {
		h.tick(s, bond.Dead)
	}
	if n, r := h.kicked(), h.relayEndpoints(t, udp, 100*time.Millisecond); n != 0 || r != 0 || h.dns.calls != 2 {
		t.Fatalf("same address: %d local redials, %d relay redials, %d lookups (want 0, 0, 2)", n, r, h.dns.calls)
	}
	h.dns.set("198.51.100.7") // the router got a new address, DDNS followed
	for s := 32; s <= 61; s++ {
		h.tick(s, bond.Dead)
	}
	if n := h.kicked(); n != 2 {
		t.Fatalf("new address: %d local paths redialled, want 2", n)
	}
	if r := h.relayEndpoints(t, udp, time.Second); r != 1 {
		t.Fatalf("new address: relay redialled %d times, want 1", r)
	}

	// A hub with no link of its own resolves through the tunnel: while no
	// path works its lookups fail. Before, nothing redialled and it stayed
	// off the server after a DDNS change; now the relays redial at every
	// check (they look the name up on the phone). Local paths use the hub's
	// resolver: no redial.
	t.Run("no DNS on the hub: the relays redial", func(t *testing.T) {
		h := newRRHub(t, udp)
		h.tick(0, bond.Alive)
		h.dns.setFail(true)
		for s := 1; s <= 121; s++ {
			h.tick(s, bond.Dead)
		}
		n, r := h.kicked(), h.relayEndpoints(t, udp, time.Second)
		if n != 0 || r != 3 { // checks at 31, 61 and 121 s
			t.Fatalf("%d local redials, %d relay redials, want 0 and 3", n, r)
		}
		h.tick(122, bond.Alive)
		for s := 123; s <= 400; s++ {
			h.tick(s, bond.Alive)
		}
		if r := h.relayEndpoints(t, udp, 100*time.Millisecond); r != 0 {
			t.Fatalf("a path works: %d relay redials, want 0", r)
		}
	})

	t.Run("IP endpoints: no lookups", func(t *testing.T) {
		d, _ := fallbackDaemon([]string{"udp://192.0.2.1:51900"}, 1)
		dns := &fakeDNS{}
		d.cfg.LookupIP = dns.lookup
		for s := range 100 {
			d.reresolve(context.Background(), time.Unix(1_700_000_000, 0).Add(time.Duration(s)*time.Second),
				bond.Stats{Paths: []bond.PathStats{{ID: 1, State: bond.Dead.String()}}})
			d.rr.wg.Wait()
		}
		if dns.calls != 0 {
			t.Fatalf("%d lookups of an IP endpoint", dns.calls)
		}
	})
}
