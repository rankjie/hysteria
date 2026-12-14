//go:build unix

package cmd

import (
	"os"
	"syscall"
)

func tlsReloadSignals() []os.Signal {
	return []os.Signal{syscall.SIGHUP}
}

func isTLSReloadSignal(sig os.Signal) bool {
	return sig == syscall.SIGHUP
}
