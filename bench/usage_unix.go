//go:build unix && !darwin

package main

// ru_maxrss is in kilobytes on Linux and the BSDs.
const maxRSSUnit = 1024
