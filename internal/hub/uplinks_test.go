package hub

import (
	"context"
	"maps"
	"net/netip"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/hub/netcfg"
	"github.com/zyndata/cross-stream/internal/hub/uplink"
)

func TestUplinkManager(t *testing.T) {
	present := []uplink.Iface{
		{Name: "usb0", MAC: "02:00:00:00:00:01", Kind: uplink.KindUSB, Addr: netip.MustParsePrefix("192.168.42.7/24")},
		{Name: "wwan0", Kind: uplink.KindModem, Addr: netip.MustParsePrefix("10.64.0.2/30")},
	}
	mm := 0
	d := newTestDaemon(t, shortTemp(t), DaemonConfig{
		ScanUplinks: func() ([]uplink.Iface, error) { return present, nil },
		UplinkControl: func(string) func(string, string, syscall.RawConn) error {
			return func(string, string, syscall.RawConn) error { return nil }
		},
		ModemInfo: func(context.Context) map[string]uplink.Modem {
			mm++
			return map[string]uplink.Modem{"wwan0": {Tech: "lte", RSRP: -98}}
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.ctx = ctx
	d.uplinkScan(ctx)
	l := d.UplinksList()
	if len(l) != 2 || l[0].State != UplinkOff || l[1].State != UplinkOff || l[1].Modem == nil || l[1].Modem.RSRP != -98 ||
		l[1].Key != "if:wwan0" || mm != 1 {
		t.Fatalf("found %+v (modem queries %d)", l, mm)
	}
	on := true
	if _, err := d.UplinksUpdate(uplink.Params{Uplink: "u1", Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	running := d.locals["u1"] != nil && d.locals["u2"] == nil
	d.mu.Unlock()
	if !running || len(d.up.ttl) != 1 || d.up.ttl[0] != "usb0" {
		t.Fatalf("enabled usb0: running %v ttl %v", running, d.up.ttl)
	}
	if st := d.UplinksList()[0].State; st != UplinkConnecting { // not enrolled: no endpoint yet
		t.Fatalf("state %s", st)
	}
	// Unplugged: stopped, absent.
	present = present[1:]
	d.uplinkScan(ctx)
	d.mu.Lock()
	n := len(d.locals)
	d.mu.Unlock()
	if l := d.UplinksList(); n != 0 || l[0].State != UplinkAbsent || len(d.up.ttl) != 0 {
		t.Fatalf("after unplug: %d running, %+v", n, l[0])
	}
	if err := d.UplinksForget("u1"); err != nil || len(d.UplinksList()) != 1 {
		t.Fatalf("forget: %v", err)
	}
	if _, err := d.handleRPC(ctx, MethodUplinksUpdate, []byte(`{"uplink":"nope"}`)); err == nil {
		t.Fatal("unknown link accepted")
	}
}

// TestUplinkTTLBeforeStart: the TTL 65 rule covers a tether's interface
// before its path (and captive probe) can send. Before the fix nft ran after
// the path had started, so its first packets left with TTL 64 (63 at the
// carrier: the tethering signature the rule hides).
func TestUplinkTTLBeforeStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the TTL rule is nft (Linux)")
	}
	usb := func(name string) []uplink.Iface {
		return []uplink.Iface{{Name: name, MAC: "02:00:00:00:00:01", Kind: uplink.KindUSB, Addr: netip.MustParsePrefix("192.168.42.7/24")}}
	}
	tests := []struct {
		name  string
		scans [][]uplink.Iface // u1 is enabled after the first
		final []string         // TTL interfaces at the end
	}{
		{"plugged in", [][]uplink.Iface{usb("enxt0")}, []string{"enxt0"}},
		{"plugged in again under a new name", [][]uplink.Iface{usb("enxt0"), usb("enxt1")}, []string{"enxt1"}},
		{"unplugged and back", [][]uplink.Iface{usb("enxt0"), nil, usb("enxt0")}, []string{"enxt0"}},
		{"unplugged", [][]uplink.Iface{usb("enxt0"), nil}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			present := tc.scans[0]
			var (
				d    *Daemon
				mu   sync.Mutex
				rule []string // TTL interfaces of the rules in force
				bad  []string // paths that ran on an interface the rule did not cover yet
			)
			run := func(context.Context, string, string, ...string) (string, error) {
				mu.Lock()
				defer mu.Unlock()
				d.mu.Lock()
				for _, lp := range d.locals {
					if !slices.Contains(rule, lp.iface) {
						bad = append(bad, lp.iface)
					}
				}
				rule = slices.Clone(d.netLAN.TTL)
				d.mu.Unlock()
				return "", nil
			}
			d = newTestDaemon(t, shortTemp(t), DaemonConfig{
				ScanUplinks: func() ([]uplink.Iface, error) { return present, nil },
				UplinkControl: func(string) func(string, string, syscall.RawConn) error {
					return func(string, string, syscall.RawConn) error { return nil }
				},
			})
			d.cfg.NetSetup = true
			d.netLAN = netcfg.LAN{TunName: "xs0", MTU: 1400, Run: run,
				Ports: []netcfg.Port{{Iface: "lan0", Addr: netip.MustParsePrefix("10.42.0.1/24")}}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			d.ctx = ctx
			d.uplinkScan(ctx)
			on := true
			if _, err := d.UplinksUpdate(uplink.Params{Uplink: "u1", Enabled: &on}); err != nil {
				t.Fatal(err)
			}
			for _, s := range tc.scans[1:] {
				present = s
				d.uplinkScan(ctx)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(bad) > 0 || !slices.Equal(rule, tc.final) || !slices.Equal(d.up.ttl, tc.final) {
				t.Fatalf("paths started before their TTL rule: %v; rule %v, ttl %v, want %v", bad, rule, d.up.ttl, tc.final)
			}
		})
	}
}

// TestUplinkAddressChange: a link that keeps its name but gets a new address
// redials its path (a connected UDP socket keeps the old source address and
// never fails on its own). Before the fix only a name change restarted the
// path, so it stayed dead until the endpoint fallback moved it to TCP.
func TestUplinkAddressChange(t *testing.T) {
	modem := func(name, addr string) []uplink.Iface {
		return []uplink.Iface{{Name: name, Kind: uplink.KindModem, Addr: netip.MustParsePrefix(addr)}}
	}
	tests := []struct {
		name  string
		next  []uplink.Iface
		dials map[string]int // dials per interface after the rescan
	}{
		{"same address", modem("wwan0", "10.219.92.11/30"), map[string]int{"wwan0": 1}},
		{"new address", modem("wwan0", "10.221.5.225/30"), map[string]int{"wwan0": 2}},
		{"new prefix length only", modem("wwan0", "10.219.92.11/24"), map[string]int{"wwan0": 1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			present := modem("wwan0", "10.219.92.11/30")
			var mu sync.Mutex
			dials := map[string]int{}
			d := newTestDaemon(t, shortTemp(t), DaemonConfig{
				ScanUplinks: func() ([]uplink.Iface, error) { return present, nil },
				UplinkControl: func(iface string) func(string, string, syscall.RawConn) error {
					return func(string, string, syscall.RawConn) error {
						mu.Lock()
						dials[iface]++
						mu.Unlock()
						return nil
					}
				},
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			d.ctx = ctx
			d.mu.Lock()
			d.serverEP = "udp://127.0.0.1:9" // a connected UDP socket; nothing is sent without a session
			d.mu.Unlock()
			d.uplinkScan(ctx)
			on := true
			if _, err := d.UplinksUpdate(uplink.Params{Uplink: "u1", Enabled: &on}); err != nil {
				t.Fatal(err)
			}
			defer func() {
				d.upMu.Lock()
				defer d.upMu.Unlock()
				d.mu.Lock()
				lps := d.localPaths()
				d.mu.Unlock()
				for _, lp := range lps {
					d.stopLocalLocked(lp)
				}
			}()
			got := func() map[string]int {
				mu.Lock()
				defer mu.Unlock()
				return maps.Clone(dials)
			}
			until := func(ok func() bool) {
				for end := time.Now().Add(2 * time.Second); !ok() && time.Now().Before(end); {
					time.Sleep(10 * time.Millisecond)
				}
			}
			until(func() bool {
				d.mu.Lock()
				defer d.mu.Unlock()
				lp := d.locals["u1"]
				return lp != nil && lp.up.Load()
			})
			if g := got(); g["wwan0"] != 1 {
				t.Fatalf("first dial: %v", g)
			}
			present = tc.next
			d.uplinkScan(ctx)
			until(func() bool { return maps.Equal(got(), tc.dials) })
			time.Sleep(200 * time.Millisecond) // no further dial
			if g := got(); !maps.Equal(g, tc.dials) {
				t.Fatalf("dials %v, want %v", g, tc.dials)
			}
		})
	}
}
