//go:build unix

package main

import (
	"os"
	"syscall"
	"time"
)

// childUsage extracts lifetime peak RSS and consumed CPU time from an exited
// child. Both come from wait4's rusage, so they cover the whole process tree
// webx itself spawned only to the extent those children were waited on.
func childUsage(ps *os.ProcessState) (rssBytes int64, cpu time.Duration) {
	ru, ok := ps.SysUsage().(*syscall.Rusage)
	if !ok || ru == nil {
		return 0, 0
	}
	return int64(ru.Maxrss) * maxRSSUnit, ps.UserTime() + ps.SystemTime()
}
