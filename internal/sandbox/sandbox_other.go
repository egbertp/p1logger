//go:build !openbsd

// Package sandbox restricts the process with pledge(2) and unveil(2) once
// start-up is done. Outside OpenBSD it does nothing.
package sandbox

// Supported reports whether Restrict does anything on this platform.
const Supported = false

// Promises is only meaningful on OpenBSD.
const Promises = ""

// Restrict is a no-op outside OpenBSD.
func Restrict() error { return nil }
