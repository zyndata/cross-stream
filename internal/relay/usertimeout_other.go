//go:build !linux

package relay

import "time"

// userTimeout is a no-op where TCP_USER_TIMEOUT does not exist (the relay
// runs on Android; other builds keep the TCP keepalive alone).
func userTimeout(uintptr, time.Duration) {}
