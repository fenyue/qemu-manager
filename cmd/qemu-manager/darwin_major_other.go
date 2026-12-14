//go:build !darwin

package main

// darwinMajor has no meaning off macOS. Returning 0 keeps the call sites
// platform-neutral and makes qemudist.PinFor report "no matching bottle", so
// install-qemu --auto fails with a clear message instead of downloading.
func darwinMajor() int { return 0 }
