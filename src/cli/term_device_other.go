//go:build !linux && !darwin

package cli

import "os"

func reopenTerminal(*os.File) *os.File { return nil }
