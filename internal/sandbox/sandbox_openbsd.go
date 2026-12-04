//go:build openbsd

// Package sandbox restricts the process with pledge(2) and unveil(2) once
// start-up (reading the config, token and CA) is done.
package sandbox

import (
	"errors"
	"fmt"
	"io/fs"

	"golang.org/x/sys/unix"
)

// Supported reports whether Restrict does anything on this platform.
const Supported = true

// Promises left after start-up: network I/O only. "dns" is needed only when
// -host or -vm-url is a host name instead of an IP address.
const Promises = "stdio inet dns"

// readOnly are the only files visible after start-up, for the DNS resolver.
var readOnly = []string{"/etc/resolv.conf", "/etc/hosts"}

// Restrict hides the filesystem (except the resolver files) and pledges the
// process. A violation kills the process with SIGABRT and is logged by the
// kernel in /var/log/messages.
func Restrict() error {
	for _, p := range readOnly {
		if err := unix.Unveil(p, "r"); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("unveil %s: %w", p, err)
		}
	}
	if err := unix.UnveilBlock(); err != nil {
		return fmt.Errorf("unveil: %w", err)
	}
	if err := unix.PledgePromises(Promises); err != nil {
		return fmt.Errorf("pledge: %w", err)
	}
	return nil
}
