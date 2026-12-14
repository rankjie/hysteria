//go:build !unix

package cmd

import "os"

func tlsReloadSignals() []os.Signal {
	return nil
}

func isTLSReloadSignal(sig os.Signal) bool {
	return false
}
