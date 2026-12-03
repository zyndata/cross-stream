package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/server/admin"
)

func TestWatchSessions(t *testing.T) {
	calls := 0
	fetch := func(context.Context) ([]admin.Session, error) {
		calls++
		if calls == 2 {
			return nil, errors.New("server restarting")
		}
		return []admin.Session{{Hub: "hub1", TunnelIP: "100.64.0.2", RxBytes: uint64(calls)}}, nil
	}
	var out strings.Builder
	if err := watchSessions(context.Background(), fetch, &out, 10*time.Millisecond, true, 3); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if calls != 3 || len(lines) != 3 {
		t.Fatalf("calls %d, lines %q", calls, lines)
	}
	var ss []admin.Session
	if err := json.Unmarshal([]byte(lines[2]), &ss); err != nil || ss[0].RxBytes != 3 {
		t.Fatalf("third line %q: %v", lines[2], err)
	}
	if !strings.Contains(lines[1], "server restarting") {
		t.Fatalf("error not shown: %q", lines[1])
	}

	out = strings.Builder{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := watchSessions(ctx, fetch, &out, time.Hour, false, 0); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "\033[2J") || !strings.Contains(out.String(), "hub1") {
		t.Fatalf("table refresh %q", out.String())
	}
}

func TestSessionsUsage(t *testing.T) {
	var out strings.Builder
	for _, args := range [][]string{{"extra"}, {"-watch", "-interval", "1ms"}} {
		if err := sessionsCmd(admin.Client{Socket: "/nonexistent"}, &out, &out, args); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}

// TestPrintSessionsRefused: the table shows the packets from the hub the
// session refused (below the replay window / failed authentication), not
// only the JSON and /metrics, so window drops behind a stream path's stall
// are not read as carrier loss.
func TestPrintSessionsRefused(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		s    admin.Session
		want string // the hub's row under TOO OLD/REJECTED
	}{
		{"none refused", admin.Session{Hub: "hub1"}, "0/0"},
		{"too old and rejected", admin.Session{Hub: "hub1", RxTooOld: 1234, RxRejected: 7,
			Bond: admin.BondCounters{Queue: 1, Dropped: 2, Skipped: 3, Late: 4}}, "1234/7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			printSessions(&out, []admin.Session{tt.s}, now)
			lines := strings.Split(out.String(), "\n")
			col := strings.Index(lines[0], "TOO OLD/REJECTED")
			if col < 0 || !strings.HasPrefix(lines[1], "hub1 ") || len(lines[1]) <= col {
				t.Fatalf("no TOO OLD/REJECTED column:\n%s", out.String())
			}
			if got := strings.Fields(lines[1][col:])[0]; got != tt.want {
				t.Fatalf("TOO OLD/REJECTED %q, want %q:\n%s", got, tt.want, out.String())
			}
		})
	}
}
