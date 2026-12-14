//go:build darwin

package main

import (
	"fmt"
	"io"

	"qemu-manager/internal/config"
)

// The macOS path uses internal/launchd; these stubs keep the runtime guard in
// service.go compiling on darwin.
func installServiceOther(config.Config, string, bool, io.Writer, io.Writer) int {
	return exitError
}

func uninstallServiceOther(bool, io.Writer, io.Writer) int {
	fmt.Fprintln(io.Discard, "darwin uses launchd")
	return exitError
}
