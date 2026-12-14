package qemu

import (
	"qemu-manager/internal/config"
	"qemu-manager/internal/store"
	"qemu-manager/internal/utm"
)

// EnsureVars prepares the UEFI vars pflash before launch. Imported bundles keep
// their own qcow2/raw vars; fresh VMs get a copy of the raw Homebrew template.
func EnsureVars(cfg config.Config, vm *store.VM) error {
	return utm.EnsureVars(cfg.FirmwareVars, vm)
}
