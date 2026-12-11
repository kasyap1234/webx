// Package testconf is the test-side companion of the libraries' Configure
// functions: it installs settings for one test and restores the previous
// ones afterwards. Only _test.go files import it.
package testconf

import "testing"

// Set installs s through configure (a library's Configure, which returns the
// previous settings) and restores the previous settings when t finishes.
func Set[S any](t testing.TB, configure func(S) S, s S) {
	t.Helper()
	prev := configure(s)
	t.Cleanup(func() { configure(prev) })
}

// Update is Set for a partial change: mutate receives a copy of the settings
// in force and the result is installed until t finishes.
func Update[S any](t testing.TB, configure func(S) S, mutate func(*S)) {
	t.Helper()
	var zero S
	prev := configure(zero) // Configure returns what was in force
	next := prev
	mutate(&next)
	configure(next)
	t.Cleanup(func() { configure(prev) })
}
