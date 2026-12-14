package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"qemu-manager/internal/qmerr"
)

func storeTestVM(id, name string) *VM {
	return &VM{
		ID:         id,
		Name:       name,
		Source:     SourceNew,
		MemoryMB:   2048,
		CPUs:       2,
		CPUModel:   "host",
		Accel:      "hvf",
		Firmware:   FirmwareUEFI,
		Disks:      []Disk{},
		Display:    Display{XRes: 1280, YRes: 800},
		Input:      InputVirtIO,
		VarsFormat: "raw",
		VarsSource: "fresh",
		CreatedAt:  time.Now(),
		UpdatedAt:  time.Now(),
	}
}

const (
	idA = "AAAAAAAA-1111-2222-3333-444444444444"
	idB = "BBBBBBBB-1111-2222-3333-444444444444"
)

func TestStoreAtomicSave(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := st.Create(storeTestVM(idA, "vm-a")); err != nil {
		t.Fatalf("create: %v", err)
	}
	path := filepath.Join(dir, "vms.json")
	stInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if stInfo.Mode().Perm() != 0o600 {
		t.Fatalf("vms.json mode = %o", stInfo.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(dir, "vms.json.tmp")); !os.IsNotExist(err) {
		t.Fatalf("tmp file should be renamed away")
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got, ok := reopened.Get(idA)
	if !ok || got.Name != "vm-a" {
		t.Fatalf("reopened get = %+v/%v", got, ok)
	}
}

func TestStoreBackupRecovery(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := st.Create(storeTestVM(idA, "vm-a")); err != nil {
		t.Fatalf("create a: %v", err)
	}
	if err := st.Create(storeTestVM(idB, "vm-b")); err != nil {
		t.Fatalf("create b: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "vms.json.bak")); err != nil {
		t.Fatalf("backup missing: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "vms.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	recovered, err := Open(dir)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	list := recovered.List()
	if len(list) != 1 || list[0].ID != idA {
		t.Fatalf("recovered = %+v, want only vm-a", list)
	}

	// No readable copy at all must refuse to start and must not clobber files.
	dir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir2, "vms.json"), []byte("garbage"), 0o600); err != nil {
		t.Fatalf("write garbage: %v", err)
	}
	if _, err := Open(dir2); !qmerr.IsCode(err, "store_corrupt") {
		t.Fatalf("open corrupt err = %v", err)
	}
}

func TestStoreUsedPorts(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	vm := storeTestVM(idA, "ports")
	vm.Display.VNCPort = 5910
	vm.Network = &Network{
		Mode:    "user",
		MAC:     "52:54:00:AA:BB:CC",
		HostFwd: []HostFwd{{Protocol: "tcp", HostAddress: "127.0.0.1", HostPort: 2200, GuestPort: 22}},
	}
	vm.Serial = []Serial{{Hardware: "pci-serial", Port: 4400}}
	if err := st.Create(vm); err != nil {
		t.Fatalf("create: %v", err)
	}
	used := st.UsedPorts()
	for _, port := range []int{5910, 2200, 4400} {
		if used[port] != idA {
			t.Fatalf("port %d owner = %q", port, used[port])
		}
	}
}

func TestStoreDeepCopy(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := st.Create(storeTestVM(idA, "vm-a")); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, _ := st.Get(idA)
	got.Name = "mutated"
	got.Disks = append(got.Disks, Disk{Path: "/tmp/x", Interface: "virtio", Media: "disk", Format: "qcow2"})
	got.Network = &Network{Mode: "user", MAC: "52:54:00:AA:BB:CC"}

	again, _ := st.Get(idA)
	if again.Name != "vm-a" {
		t.Fatalf("store mutated: %q", again.Name)
	}
	if len(again.Disks) != 0 || again.Network != nil {
		t.Fatalf("store slices/pointers mutated: %+v", again)
	}
	list := st.List()
	list[0].Name = "also-mutated"
	third, _ := st.Get(idA)
	if third.Name != "vm-a" {
		t.Fatalf("List returned shared memory")
	}
}

func TestGenerateUUID(t *testing.T) {
	seen := make(map[string]struct{})
	for i := 0; i < 100; i++ {
		id, err := GenerateUUID()
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		if !idPattern.MatchString(id) {
			t.Fatalf("uuid %q is not uppercase v4 format", id)
		}
		if id[14] != '4' {
			t.Fatalf("uuid %q is not version 4", id)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate uuid %q", id)
		}
		seen[id] = struct{}{}
	}

	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	id, err := st.GenerateUUID()
	if err != nil || !idPattern.MatchString(id) {
		t.Fatalf("store GenerateUUID = %q/%v", id, err)
	}
}

func TestStoreUpdateAndErrors(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := st.Create(storeTestVM(idA, "vm-a")); err != nil {
		t.Fatalf("create: %v", err)
	}

	updated, err := st.Update(idA, func(vm *VM) error {
		vm.MemoryMB = 1536
		return nil
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.MemoryMB != 1536 {
		t.Fatalf("memory = %d", updated.MemoryMB)
	}

	boom := qmerr.New("invalid_argument", 400, "boom")
	if _, err := st.Update(idA, func(vm *VM) error { return boom }); err == nil {
		t.Fatalf("expected update error")
	}
	got, _ := st.Get(idA)
	if got.MemoryMB != 1536 {
		t.Fatalf("failed update changed store: %+v", got)
	}

	if err := st.Create(storeTestVM(idA, "other-name")); !qmerr.IsCode(err, "duplicate_uuid") {
		t.Fatalf("duplicate id err = %v", err)
	}
	if err := st.Create(storeTestVM(idB, "vm-a")); !qmerr.IsCode(err, "name_conflict") {
		t.Fatalf("name conflict err = %v", err)
	}
}

func TestNetworkLANAccessEnabled(t *testing.T) {
	on := true
	off := false
	cases := []struct {
		name    string
		network *Network
		want    bool
	}{
		{"nil_network", nil, false},
		{"legacy_nil_flag", &Network{}, true},
		{"explicit_true", &Network{LANAccess: &on}, true},
		{"explicit_false", &Network{LANAccess: &off}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.network.LANAccessEnabled(); got != tc.want {
				t.Fatalf("LANAccessEnabled = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCloneVMDeepCopiesLANAccess(t *testing.T) {
	off := false
	vm := storeTestVM(idA, "vm-a")
	vm.Network = &Network{LANAccess: &off}
	copied := cloneVM(vm)
	*copied.Network.LANAccess = true
	if off {
		t.Fatal("clone shared the LANAccess pointer")
	}
}
