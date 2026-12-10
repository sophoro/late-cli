//go:build windows

package main

import "os"

// terminationSignals on Windows: os.Interrupt is the only one with a
// portable equivalent.
var terminationSignals = []os.Signal{os.Interrupt}

// raiseSignal has no portable way to re-raise a signal, so it reports failure
// and the caller exits explicitly. The journal line is already written by
// then, which is the part recovery depends on.
func raiseSignal(os.Signal) bool { return false }
