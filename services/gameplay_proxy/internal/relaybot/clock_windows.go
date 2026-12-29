//go:build windows

package relaybot

import (
	"syscall"
	"unsafe"
)

// Go's monotonic clock on Windows advances in 1 ms steps, too coarse for a relay that adds
// microseconds; the performance counter is sub-microsecond.
var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	qpc      = kernel32.NewProc("QueryPerformanceCounter")
	qpf      = kernel32.NewProc("QueryPerformanceFrequency")
	qpcFreq  = func() int64 {
		var f int64
		_, _, _ = qpf.Call(uintptr(unsafe.Pointer(&f)))
		return f
	}()
)

// clockNanos is a monotonic nanosecond reading.
func clockNanos() int64 {
	var c int64
	_, _, _ = qpc.Call(uintptr(unsafe.Pointer(&c)))
	return c/qpcFreq*1e9 + c%qpcFreq*1e9/qpcFreq
}
