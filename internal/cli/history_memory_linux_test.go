package cli_test

import "golang.org/x/sys/unix"

// lookInside lets the tests read this process's memory, where the system asks
// for that.
func lookInside() { unix.Prctl(unix.PR_SET_PTRACER, unix.PR_SET_PTRACER_ANY, 0, 0, 0) } //nolint:errcheck,gosec // Not every kernel asks.
