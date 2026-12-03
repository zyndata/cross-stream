package bond

import (
	"testing"
	"time"
)

// TestQueueMaxDelayPaths: the send-queue limit follows the RTT of the paths
// that take queued packets. A 280 ms path that gets no data (guarded, off,
// capped, sleeping, or a backup while a normal path is up) or only the
// overflow while far from the best path (overflow-only) must not raise
// it from 100 ms (1.5 × 40 ms, floor) to 420 ms: in the sim one such idle
// path made the queue stand ~430 ms and the hotspot's TCP srtt 171 → 329 ms.
func TestQueueMaxDelayPaths(t *testing.T) {
	const slow = 420 * time.Millisecond // 1.5 × 280 ms
	tests := []struct {
		name  string
		setup func(e *Engine, p1, p2 *path)
		want  time.Duration
	}{
		{"both alive normal", func(*Engine, *path, *path) {}, slow},
		{"slow path suspect", func(e *Engine, _, p2 *path) { e.setState(p2, Suspect, t0) }, slow},
		{"slow path secondary (overflow)", func(e *Engine, _, _ *path) { e.SetPathConfig(2, PathConfig{Priority: Secondary}) }, slow},
		{"slow path guarded", func(_ *Engine, _, p2 *path) { p2.guarded = true }, QueueMaxDelay},
		{"slow path overflow-only", func(_ *Engine, _, p2 *path) { p2.overflowOnly = true }, QueueMaxDelay},
		{"slow path off", func(e *Engine, _, _ *path) { e.SetPathConfig(2, PathConfig{Dir: DirOff}) }, QueueMaxDelay},
		{"slow path capped", func(e *Engine, _, _ *path) {
			e.SetPathConfig(2, PathConfig{CapBytes: 1000})
			e.SetUsed(2, 1000)
		}, QueueMaxDelay},
		{"slow backup alive while normal up", func(e *Engine, _, _ *path) { e.SetPathConfig(2, PathConfig{Priority: Backup}) }, QueueMaxDelay},
		{"slow backup-only direction", func(e *Engine, _, _ *path) { e.SetPathConfig(2, PathConfig{Dir: DirBackupOnly}) }, QueueMaxDelay},
		{"slow backup sleeping", func(e *Engine, _, p2 *path) {
			e.SetPathConfig(2, PathConfig{Priority: Backup})
			e.setState(p2, Sleeping, t0)
		}, QueueMaxDelay},
		{"slow path dead", func(e *Engine, _, _ *path) { e.MarkDead(2) }, QueueMaxDelay},
		{"slow backup alone carries data", func(e *Engine, _, _ *path) {
			e.SetPathConfig(2, PathConfig{Priority: Backup})
			e.MarkDead(1)
		}, slow},
		{"capped at QueueMaxDelayCap", func(_ *Engine, p1, _ *path) {
			for range 20 {
				p1.rtt.sample(time.Second)
			}
		}, QueueMaxDelayCap},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEngine(t, 40*time.Millisecond, 280*time.Millisecond)
			tt.setup(te.e, te.e.paths[1], te.e.paths[2])
			if got := te.e.queueMaxDelay(); got != tt.want {
				t.Errorf("queueMaxDelay %v, want %v", got, tt.want)
			}
		})
	}
}
