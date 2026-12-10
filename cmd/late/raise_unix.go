//go:build !windows

package main

import (
	"os"
	"syscall"
)

// terminationSignals are the signals a run should record before dying. A
// windowed console close has no POSIX equivalent, so os.Interrupt is all
// Windows gets (see raise_other.go).
var terminationSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}

// raiseSignal re-raises sig with its default disposition, after the crash
// journal has recorded it, so the process still dies exactly the way the
// signal kills it — same status, same terminal outcome — rather than with a
// synthesised exit code.
func raiseSignal(sig os.Signal) bool {
	s, ok := sig.(syscall.Signal)
	if !ok {
		return false
	}
	return syscall.Kill(os.Getpid(), s) == nil
}
