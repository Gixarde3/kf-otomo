//go:build !windows

package relaybot

import "time"

var clockEpoch = time.Now()

// clockNanos is a monotonic nanosecond reading.
func clockNanos() int64 { return int64(time.Since(clockEpoch)) }
