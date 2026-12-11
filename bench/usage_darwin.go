//go:build darwin

package main

// On darwin ru_maxrss is reported in bytes (the man page says kilobytes, but
// Go's own runtime/pprof treats it as bytes too).
const maxRSSUnit = 1
