//go:build !unix

package main

import (
	"os"
	"time"
)

// childUsage is unavailable off unix; the report shows RSS/CPU as 0.
func childUsage(*os.ProcessState) (int64, time.Duration) { return 0, 0 }
