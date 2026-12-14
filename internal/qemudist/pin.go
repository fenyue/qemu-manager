// Package qemudist pins the QEMU build the manager keeps in <exe>/qemu. The
// version is deliberately fixed instead of tracking Homebrew's latest: QEMU
// 11.x calls hv_vm_unmap unconditionally in its HVF backend, and on macOS
// hosts with relaxed SIP/AMFI that unmapped range trips the kernel's
// TASK_EXC_GUARD_VM_FATAL guard, so every guest dies with SIGKILL right after
// the first pflash write. 10.2.x still unmaps only registered slots and runs
// normally.
package qemudist

import "fmt"

// Version is the pinned QEMU release. Every bottle in the table below is this
// version; BottleName embeds it.
const Version = "10.2.2"

// Pin identifies one immutable Homebrew bottle. Tag is the bottle tag
// ("arm64_tahoe", "sonoma", ...), not a Go platform pair.
type Pin struct {
	Version string
	Tag     string
	SHA256  string
	// Size is the blob size in bytes, used to reject truncated downloads
	// before extraction. Zero means the size is unknown and only SHA256 is
	// checked.
	Size int64
}

// bottleDigestPrefix is the ghcr.io blob endpoint. The digest is the manifest
// layer digest (sha256:<hex>), so the URL doubles as the content address the
// SHA256 check verifies.
const bottleDigestPrefix = "https://ghcr.io/v2/homebrew/core/qemu/blobs/sha256:"

// macOSPins is keyed by Homebrew bottle tag. Bottle tags encode both the CPU
// and the minimum macOS release, and Homebrew publishes one per supported OS.
var macOSPins = map[string]Pin{
	"arm64_tahoe": {
		Version: Version,
		Tag:     "arm64_tahoe",
		SHA256:  "f2d32908f6edfa5537ce15e123d4093b71066694a1ce75a5a52435879844f440",
		Size:    108693969,
	},
	"arm64_sequoia": {
		Version: Version,
		Tag:     "arm64_sequoia",
		SHA256:  "fea6573542eafdf966ec8c73251ba53dda05d9a5f2bc4abddea74483ee451273",
	},
	"arm64_sonoma": {
		Version: Version,
		Tag:     "arm64_sonoma",
		SHA256:  "2836694e064b7cc91791fda8d308e0c3ddf4b4b9f3f203ae6c09244e42785dce",
	},
	"sonoma": {
		Version: Version,
		Tag:     "sonoma",
		SHA256:  "af1bfa5c635c5b301abc5e20052e011cd6cb5cc314316be825c4332e273d9cd3",
	},
}

// PinFor maps a Go platform plus the Darwin kernel major to the bottle the
// manager may install. darwinMajor comes from kern.osrelease (25 = macOS 26
// Tahoe, 24 = macOS 15 Sequoia, 23 = macOS 14 Sonoma). Anything else returns
// ok=false: the caller must fall back to the system QEMU rather than guess a
// bottle the host cannot run.
func PinFor(goos, goarch string, darwinMajor int) (Pin, bool) {
	if goos != "darwin" {
		return Pin{}, false
	}
	tag := ""
	switch goarch {
	case "arm64":
		switch darwinMajor {
		case 25:
			tag = "arm64_tahoe"
		case 24:
			tag = "arm64_sequoia"
		case 23:
			tag = "arm64_sonoma"
		default:
			return Pin{}, false
		}
	case "amd64":
		// Intel builds have no Tahoe bottle; Sonoma is the newest tag that
		// still runs on every newer Intel macOS.
		if darwinMajor < 23 {
			return Pin{}, false
		}
		tag = "sonoma"
	default:
		return Pin{}, false
	}
	pin, ok := macOSPins[tag]
	return pin, ok
}

// BottleURL is the anonymous ghcr.io blob URL for one digest.
func BottleURL(digest string) string {
	return bottleDigestPrefix + digest
}

// BottleName is the archive file name inside a bottle, e.g.
// "qemu-10.2.2.arm64_tahoe.bottle.tar.gz".
func BottleName(version, tag string) string {
	return fmt.Sprintf("qemu-%s.%s.bottle.tar.gz", version, tag)
}
