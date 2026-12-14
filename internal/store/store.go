package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"qemu-manager/internal/qmerr"
)

const (
	fileName = "vms.json"
	bakName  = "vms.json.bak"
	tmpName  = "vms.json.tmp"
)

// Store is a concurrency-safe, atomically persisted VM catalogue.
type Store struct {
	dir  string
	path string
	mu   sync.RWMutex
	db   *DB
}

// Open loads stateDir/vms.json. A corrupt primary falls back to .bak, then
// .tmp; when no readable copy exists it returns store_corrupt and leaves the
// files untouched so they can be inspected.
func Open(stateDir string) (*Store, error) {
	if stateDir == "" {
		return nil, qmerr.New("internal", 500, "状态目录为空")
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	s := &Store{dir: stateDir, path: filepath.Join(stateDir, fileName)}

	var firstErr error
	for _, candidate := range []string{s.path, filepath.Join(stateDir, bakName), filepath.Join(stateDir, tmpName)} {
		data, err := os.ReadFile(candidate)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) && firstErr == nil {
				firstErr = err
			}
			continue
		}
		db, err := decodeDB(data)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", candidate, err)
			}
			continue
		}
		s.db = db
		return s, nil
	}
	if firstErr == nil {
		// Fresh installation: no file at all.
		s.db = &DB{Version: DBVersion, VMs: []*VM{}}
		return s, nil
	}
	return nil, qmerr.Wrap("store_corrupt", 500, "vms.json 无法解析且没有可用备份", firstErr).
		WithDetail("path", s.path)
}

func decodeDB(data []byte) (*DB, error) {
	var db DB
	if err := json.Unmarshal(data, &db); err != nil {
		return nil, err
	}
	if db.Version == 0 && len(db.VMs) == 0 {
		db.Version = DBVersion
	}
	if db.Version != DBVersion {
		return nil, fmt.Errorf("unsupported store version %d (want %d)", db.Version, DBVersion)
	}
	if db.VMs == nil {
		db.VMs = []*VM{}
	}
	for i, vm := range db.VMs {
		if vm == nil {
			return nil, fmt.Errorf("vms[%d] is null", i)
		}
	}
	return &db, nil
}

// Dir returns the state directory holding vms.json.
func (s *Store) Dir() string { return s.dir }

// Path returns the absolute path of vms.json.
func (s *Store) Path() string { return s.path }

// List returns deep copies so callers can read without holding the lock.
func (s *Store) List() []*VM {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*VM, 0, len(s.db.VMs))
	for _, vm := range s.db.VMs {
		out = append(out, cloneVM(vm))
	}
	return out
}

// Get returns a deep copy of one VM.
func (s *Store) Get(id string) (*VM, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, vm := range s.db.VMs {
		if vm.ID == id {
			return cloneVM(vm), true
		}
	}
	return nil, false
}

// Create validates and appends a new VM record.
func (s *Store) Create(vm *VM) error {
	if vm == nil {
		return qmerr.New("invalid_argument", 400, "VM 记录为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	c := cloneVM(vm)
	now := time.Now()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = now
	}
	if err := ValidateVM(c); err != nil {
		return err
	}
	for _, existing := range s.db.VMs {
		if existing.ID == c.ID {
			return qmerr.New("duplicate_uuid", 409, fmt.Sprintf("VM ID %s 已存在", c.ID)).
				WithDetail("id", c.ID)
		}
		if existing.Name == c.Name {
			return qmerr.New("name_conflict", 409, fmt.Sprintf("名称 %q 已被占用", c.Name)).
				WithDetail("field", "name")
		}
	}

	next := cloneDB(s.db)
	next.VMs = append(next.VMs, c)
	if err := s.save(next); err != nil {
		return err
	}
	s.db = next
	return nil
}

// Update runs fn on a clone, validates the result and only then replaces the
// stored record. An fn error leaves the old record untouched.
func (s *Store) Update(id string, fn func(*VM) error) (*VM, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := -1
	for i, vm := range s.db.VMs {
		if vm.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, qmerr.New("not_found", 404, fmt.Sprintf("VM %s 不存在", id)).WithDetail("id", id)
	}
	c := cloneVM(s.db.VMs[idx])
	if err := fn(c); err != nil {
		return nil, err
	}
	if c.ID != id {
		return nil, qmerr.New("invalid_argument", 400, "不允许修改 VM ID").WithDetail("field", "id")
	}
	c.UpdatedAt = time.Now()
	if err := ValidateVM(c); err != nil {
		return nil, err
	}
	for _, existing := range s.db.VMs {
		if existing.ID != id && existing.Name == c.Name {
			return nil, qmerr.New("name_conflict", 409, fmt.Sprintf("名称 %q 已被占用", c.Name)).
				WithDetail("field", "name")
		}
	}

	next := cloneDB(s.db)
	next.VMs[idx] = c
	if err := s.save(next); err != nil {
		return nil, err
	}
	s.db = next
	return cloneVM(c), nil
}

// Delete removes a record and returns the removed copy.
func (s *Store) Delete(id string) (*VM, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := -1
	for i, vm := range s.db.VMs {
		if vm.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, qmerr.New("not_found", 404, fmt.Sprintf("VM %s 不存在", id)).WithDetail("id", id)
	}
	removed := cloneVM(s.db.VMs[idx])
	next := cloneDB(s.db)
	next.VMs = append(next.VMs[:idx], next.VMs[idx+1:]...)
	if err := s.save(next); err != nil {
		return nil, err
	}
	s.db = next
	return removed, nil
}

// UsedPorts maps allocated host ports to their VM ID. Unassigned zero ports are
// skipped.
func (s *Store) UsedPorts() map[int]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	used := make(map[int]string)
	for _, vm := range s.db.VMs {
		if p := vm.Display.VNCPort; p > 0 {
			used[p] = vm.ID
		}
		if vm.Network != nil {
			for _, fwd := range vm.Network.HostFwd {
				if fwd.HostPort > 0 {
					used[fwd.HostPort] = vm.ID
				}
			}
		}
		for _, ser := range vm.Serial {
			if ser.Port > 0 {
				used[ser.Port] = vm.ID
			}
		}
	}
	return used
}

// FindByUTMPath returns the VM already imported from bundlePath.
func (s *Store) FindByUTMPath(bundlePath string) (*VM, bool) {
	target := filepath.Clean(bundlePath)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, vm := range s.db.VMs {
		if vm.UTMPath != "" && strings.EqualFold(filepath.Clean(vm.UTMPath), target) {
			return cloneVM(vm), true
		}
	}
	return nil, false
}

// FindByDiskPath returns the VM referencing diskPath, plus the matching path.
func (s *Store) FindByDiskPath(diskPath string) (*VM, string, bool) {
	target := filepath.Clean(diskPath)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, vm := range s.db.VMs {
		for _, d := range vm.Disks {
			if d.Path != "" && strings.EqualFold(filepath.Clean(d.Path), target) {
				return cloneVM(vm), d.Path, true
			}
		}
	}
	return nil, "", false
}

func cloneDB(db *DB) *DB {
	out := &DB{Version: db.Version, VMs: make([]*VM, 0, len(db.VMs))}
	for _, vm := range db.VMs {
		out.VMs = append(out.VMs, cloneVM(vm))
	}
	return out
}

// save writes tmp -> sync -> back up current -> rename -> sync directory.
func (s *Store) save(db *DB) error {
	data, err := json.MarshalIndent(db, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal store: %w", err)
	}
	data = append(data, '\n')

	tmpPath := filepath.Join(s.dir, tmpName)
	if err := writeFileSync(tmpPath, data, 0o600); err != nil {
		return err
	}

	// Back up the last good document before replacing it. The backup is the
	// previous version, which is what recovery needs after a partial write.
	if old, err := os.ReadFile(s.path); err == nil {
		if err := writeFileSync(filepath.Join(s.dir, bakName), old, 0o600); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read current store for backup: %w", err)
	}

	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("replace store: %w", err)
	}
	if dir, err := os.Open(s.dir); err == nil {
		// Best effort: some filesystems reject fsync on directories.
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func writeFileSync(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("sync %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}
	return nil
}
