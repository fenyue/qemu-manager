//go:build !darwin

package main

import (
	"fmt"
	"io"
	"runtime"
)

// setupLocalNetworkPlatform is a no-op outside macOS: Windows and Linux have no
// equivalent per-process local network privacy gate. Keeping the same signature
// lets start.sh/start.cmd/install-service call it unconditionally.
func setupLocalNetworkPlatform(opts setupLocalNetworkOptions, stdout, stderr io.Writer) int {
	if !opts.quiet {
		fmt.Fprintf(stdout, "当前平台 %s 没有 macOS 本地网络隐私限制，无需配置。\n", runtime.GOOS)
	}
	return exitOK
}
