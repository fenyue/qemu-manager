package qemu

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCheckDisksRealLsof(t *testing.T) {
	if _, err := os.Stat("/usr/sbin/lsof"); err != nil {
		t.Skip("lsof not available")
	}
	dir := t.TempDir()
	f, err := os.CreateTemp(dir, "held-*.qcow2")
	if err != nil {
		t.Fatalf("create temp: %v", err)
	}
	defer f.Close() // keep the descriptor open for lsof

	res, err := CheckDisks(context.Background(), "/usr/sbin/lsof", "/bin/ps", []string{f.Name()})
	if err != nil {
		t.Fatalf("check disks: %v", err)
	}
	holders := res[f.Name()]
	found := false
	for _, h := range holders {
		if h.PID == os.Getpid() {
			found = true
		}
	}
	if !found {
		t.Fatalf("current process not reported as holder: %+v", res)
	}

	closed := filepath.Join(dir, "closed.qcow2")
	if err := os.WriteFile(closed, []byte("x"), 0o600); err != nil {
		t.Fatalf("write closed: %v", err)
	}
	res, err = CheckDisks(context.Background(), "/usr/sbin/lsof", "/bin/ps", []string{closed})
	if err != nil {
		t.Fatalf("check closed: %v", err)
	}
	if len(res) != 0 {
		t.Fatalf("unexpected holders for closed file: %+v", res)
	}

	// One held and one unheld path in a single call: lsof exits 1 on macOS
	// because of the unheld path, but still prints the held one. Treating exit
	// 1 as "no matches" used to wipe the whole result.
	res, err = CheckDisks(context.Background(), "/usr/sbin/lsof", "/bin/ps", []string{f.Name(), closed})
	if err != nil {
		t.Fatalf("check held+closed: %v", err)
	}
	found = false
	for _, h := range res[f.Name()] {
		if h.PID == os.Getpid() {
			found = true
		}
	}
	if !found {
		t.Fatalf("held file lost when another path was unheld: %+v", res)
	}
	if len(res[closed]) != 0 {
		t.Fatalf("unexpected holders for the unheld file: %+v", res[closed])
	}
}

// writeFakeLsof creates a POSIX shell script standing in for lsof. The script
// body must print an lsof -Fpcfn style record (or nothing) and exit as written.
func writeFakeLsof(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake lsof is a POSIX shell script")
	}
	path := filepath.Join(t.TempDir(), "fake-lsof")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write fake lsof: %v", err)
	}
	return path
}

func TestCheckDisksLsofExitOneKeepsHolders(t *testing.T) {
	dir := t.TempDir()
	held := filepath.Join(dir, "held.qcow2")
	if err := os.WriteFile(held, []byte("x"), 0o600); err != nil {
		t.Fatalf("write held: %v", err)
	}
	// lsof exits 1 when any requested path is not open, even though it printed
	// the holder of this one.
	fake := writeFakeLsof(t, fmt.Sprintf("cat <<'EOF'\np424242\ncFakeHolder\nf3\nn%s\nEOF\nexit 1\n", held))

	res, err := CheckDisks(context.Background(), fake, "", []string{held})
	if err != nil {
		t.Fatalf("check disks: %v", err)
	}
	holders := res[held]
	if len(holders) != 1 || holders[0].PID != 424242 || holders[0].Command != "FakeHolder" {
		t.Fatalf("holders = %+v, want the printed holder despite exit 1", holders)
	}
}

func TestCheckDisksLsofExitOneWithoutOutput(t *testing.T) {
	fake := writeFakeLsof(t, "exit 1\n")
	res, err := CheckDisks(context.Background(), fake, "", []string{"/tmp/never-opened.qcow2"})
	if err != nil {
		t.Fatalf("exit 1 with no output must not be an error: %v", err)
	}
	if len(res) != 0 {
		t.Fatalf("holders = %+v, want empty", res)
	}
}

func TestCheckDisksLsofOtherExitCodeIsError(t *testing.T) {
	fake := writeFakeLsof(t, "echo 'lsof: boom' >&2\nexit 2\n")
	_, err := CheckDisks(context.Background(), fake, "", []string{"/tmp/never-opened.qcow2"})
	if err == nil {
		t.Fatal("exit 2 must be an error")
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error = %q, want lsof stderr included", err)
	}
}

func TestCheckDisksLsofMissing(t *testing.T) {
	_, err := CheckDisks(context.Background(), filepath.Join(t.TempDir(), "no-such-lsof"), "",
		[]string{"/tmp/never-opened.qcow2"})
	if err == nil {
		t.Fatal("a missing lsof binary must be an error")
	}
}

func TestParseLsofOutput(t *testing.T) {
	out := "p123\ncQEMULauncher\nf3\nn/Volumes/data/utm/a.utm/Data/disk.qcow2\n" +
		"f4\nn/Volumes/data/utm/a.utm/Data/efi_vars.fd\n" +
		"p456\ncqemu-system-aarch64\nf5\nn/Volumes/data/utm/a.utm/Data/disk.qcow2\n"
	got := parseLsofOutput(out)
	h1 := got[pathKey("/Volumes/data/utm/a.utm/Data/disk.qcow2")]
	if len(h1) != 2 {
		t.Fatalf("disk holders = %+v, want 2", h1)
	}
	if h1[0].PID != 123 || h1[0].Command != "QEMULauncher" {
		t.Fatalf("holder[0] = %+v", h1[0])
	}
	h2 := got[pathKey("/Volumes/data/utm/a.utm/Data/efi_vars.fd")]
	if len(h2) != 1 || h2[0].PID != 123 {
		t.Fatalf("vars holders = %+v", h2)
	}
}

func TestCleanPaths(t *testing.T) {
	got := cleanPaths([]string{" /tmp/a ", "/tmp/a", "", "/tmp/b"})
	want := []string{"/tmp/a", "/tmp/b"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cleanPaths = %v, want %v", got, want)
	}
}

func TestFilterOwnHolders(t *testing.T) {
	in := map[string][]Holder{
		"/a": {{PID: 10, Command: "self"}, {PID: 20, Command: "other"}},
		"/b": {{PID: 10, Command: "self"}},
	}
	got := filterOwnHolders(in, 10)
	if len(got) != 1 || len(got["/a"]) != 1 || got["/a"][0].PID != 20 {
		t.Fatalf("filtered = %+v", got)
	}
}

func TestOccupancyCachedIsCaseInsensitive(t *testing.T) {
	o := NewOccupancy("", "")
	o.cached = map[string][]Holder{
		"/Volumes/DiskData/VM/disk.qcow2": {{PID: 42, Command: "QEMULauncher"}},
	}
	o.at = time.Now()
	got := o.Cached([]string{"/volumes/diskdata/vm/DISK.qcow2"})
	if len(got) != 1 {
		t.Fatalf("cached = %+v", got)
	}
	for _, holders := range got {
		if len(holders) != 1 || holders[0].PID != 42 {
			t.Fatalf("holders = %+v", holders)
		}
	}
	o.at = time.Now().Add(-time.Minute)
	if got := o.Cached([]string{"/volumes/diskdata/vm/disk.qcow2"}); got != nil {
		t.Fatalf("stale cache returned %+v", got)
	}
}

func TestHolderLabel(t *testing.T) {
	cases := []struct {
		command string
		want    string
	}{
		{"/Applications/UTM.app/Contents/XPCServices/QEMUHelper.xpc/Contents/MacOS/QEMULauncher.app/Contents/MacOS/QEMULauncher /Applications/UTM.app/x -S", "QEMULauncher"},
		{"/opt/homebrew/bin/qemu-system-aarch64 -machine virt", "qemu-system-aarch64"},
		{"", "未知进程"},
		{"   ", "未知进程"},
	}
	for _, c := range cases {
		if got := HolderLabel(c.command); got != c.want {
			t.Fatalf("HolderLabel(%q) = %q, want %q", c.command, got, c.want)
		}
	}
	if got := HolderLabel(strings.Repeat("x", 80)); len([]rune(got)) != 49 || !strings.HasSuffix(got, "…") {
		t.Fatalf("long label = %q", got)
	}
}

func TestIsUTMHolder(t *testing.T) {
	if !IsUTMHolder("/Applications/UTM.app/Contents/MacOS/UTM") {
		t.Fatal("UTM.app path must be recognised")
	}
	if IsUTMHolder("/opt/homebrew/bin/qemu-system-aarch64 -machine virt") {
		t.Fatal("homebrew qemu must not be treated as UTM")
	}
}
