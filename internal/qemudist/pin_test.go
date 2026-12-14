package qemudist

import (
	"regexp"
	"testing"
)

func TestPinForDarwinARM64(t *testing.T) {
	cases := []struct {
		major   int
		wantTag string
		wantOK  bool
	}{
		{25, "arm64_tahoe", true},
		{24, "arm64_sequoia", true},
		{23, "arm64_sonoma", true},
		{22, "", false},
		{26, "", false},
		{0, "", false},
	}
	for _, tc := range cases {
		pin, ok := PinFor("darwin", "arm64", tc.major)
		if ok != tc.wantOK {
			t.Fatalf("PinFor(darwin, arm64, %d) ok = %v, want %v", tc.major, ok, tc.wantOK)
		}
		if !ok {
			continue
		}
		if pin.Tag != tc.wantTag {
			t.Fatalf("PinFor(darwin, arm64, %d) tag = %q, want %q", tc.major, pin.Tag, tc.wantTag)
		}
		if pin.Version != Version {
			t.Fatalf("PinFor(darwin, arm64, %d) version = %q", tc.major, pin.Version)
		}
	}
}

func TestPinForDarwinAMD64(t *testing.T) {
	for _, major := range []int{23, 24, 25} {
		pin, ok := PinFor("darwin", "amd64", major)
		if !ok {
			t.Fatalf("PinFor(darwin, amd64, %d) should match", major)
		}
		if pin.Tag != "sonoma" {
			t.Fatalf("PinFor(darwin, amd64, %d) tag = %q", major, pin.Tag)
		}
	}
	for _, major := range []int{0, 22} {
		if _, ok := PinFor("darwin", "amd64", major); ok {
			t.Fatalf("PinFor(darwin, amd64, %d) should not match", major)
		}
	}
}

func TestPinForOtherPlatforms(t *testing.T) {
	for _, goos := range []string{"linux", "windows", "freebsd"} {
		for _, goarch := range []string{"arm64", "amd64"} {
			if _, ok := PinFor(goos, goarch, 25); ok {
				t.Fatalf("PinFor(%s, %s, 25) should not match", goos, goarch)
			}
		}
	}
	for _, goarch := range []string{"386", "riscv64", ""} {
		if _, ok := PinFor("darwin", goarch, 25); ok {
			t.Fatalf("PinFor(darwin, %s, 25) should not match", goarch)
		}
	}
}

// TestPinsAreWellFormed guards the hand-written digest table: a truncated or
// uppercase digest would only fail at download time, after 100 MB.
func TestPinsAreWellFormed(t *testing.T) {
	hex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for tag, pin := range macOSPins {
		if pin.Tag != tag {
			t.Fatalf("pin %q carries tag %q", tag, pin.Tag)
		}
		if pin.Version != Version {
			t.Fatalf("pin %q version = %q, want %q", tag, pin.Version, Version)
		}
		if !hex64.MatchString(pin.SHA256) {
			t.Fatalf("pin %q digest %q is not 64 lowercase hex chars", tag, pin.SHA256)
		}
		if pin.Size < 0 {
			t.Fatalf("pin %q size = %d", tag, pin.Size)
		}
	}
	if pin := macOSPins["arm64_tahoe"]; pin.Size != 108693969 {
		t.Fatalf("tahoe size = %d, want 108693969", pin.Size)
	}
}

func TestBottleURLAndName(t *testing.T) {
	digest := macOSPins["arm64_tahoe"].SHA256
	wantURL := "https://ghcr.io/v2/homebrew/core/qemu/blobs/sha256:" + digest
	if got := BottleURL(digest); got != wantURL {
		t.Fatalf("BottleURL = %q, want %q", got, wantURL)
	}
	wantName := "qemu-10.2.2.arm64_tahoe.bottle.tar.gz"
	if got := BottleName("10.2.2", "arm64_tahoe"); got != wantName {
		t.Fatalf("BottleName = %q, want %q", got, wantName)
	}
	// The Intel tag has no arch prefix; it must stay a single dotted token.
	if got := BottleName(Version, "sonoma"); got != "qemu-10.2.2.sonoma.bottle.tar.gz" {
		t.Fatalf("BottleName(sonoma) = %q", got)
	}
}
