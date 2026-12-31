package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"qemu-manager/internal/qmerr"
	"qemu-manager/internal/store"
	"qemu-manager/internal/utm"
)

// Scan walks a directory and returns one table row per UTM bundle or portable
// vm.json directory. Parsing and duplicate marking never modify the sources.
func (s *Service) Scan(ctx context.Context, root string) (ScanResult, error) {
	start := s.now()
	scanRoot, usedDefault, err := s.resolveScanRoot(root)
	if err != nil {
		return ScanResult{}, err
	}
	if usedDefault {
		// A fresh machine may not have the default UTM directory. Return an
		// empty result with a readable warning instead of a 400 so the import
		// dialog still opens with a hint about what to fill in.
		if st, err := os.Stat(scanRoot); err != nil || !st.IsDir() {
			return ScanResult{
				Root:       scanRoot,
				Candidates: []ScanCandidate{},
				Warnings:   []string{fmt.Sprintf("默认 UTM 目录不存在：%s，请填写实际目录", scanRoot)},
				DurationMS: s.now().Sub(start).Milliseconds(),
			}, nil
		}
		if dir, err := os.Open(scanRoot); err != nil {
			return ScanResult{
				Root:       scanRoot,
				Candidates: []ScanCandidate{},
				Warnings:   []string{fmt.Sprintf("默认 UTM 目录不可读：%s（%v），请检查权限或填写实际目录", scanRoot, err)},
				DurationMS: s.now().Sub(start).Milliseconds(),
			}, nil
		} else {
			_ = dir.Close()
		}
	}
	bundles, err := utm.ScanBundles(ctx, scanRoot, 6)
	if err != nil {
		if os.IsNotExist(err) {
			return ScanResult{}, qmerr.Wrap("invalid_argument", 400, "扫描目录不存在", err).
				WithDetail("root", scanRoot)
		}
		return ScanResult{}, qmerr.Wrap("internal", 500, "扫描目录失败", err).
			WithDetail("root", scanRoot)
	}
	portable, err := scanPortable(ctx, scanRoot, 6)
	if err != nil {
		return ScanResult{}, qmerr.Wrap("internal", 500, "扫描便携 VM 目录失败", err).
			WithDetail("root", scanRoot)
	}

	raw := make([]*utm.Candidate, 0, len(bundles))
	errs := make([]ScanCandidate, 0)
	for _, bundle := range bundles {
		parsed, err := s.parseBundle(ctx, bundle.Path)
		if err != nil {
			errs = append(errs, ScanCandidate{
				Kind:     "utm",
				Path:     bundle.Path,
				Name:     strings.TrimSuffix(filepath.Base(bundle.Path), ".utm"),
				Error:    errorMessage(err),
				Warnings: []string{},
			})
			continue
		}
		cand := parsed.Candidate()
		raw = append(raw, &cand)
	}
	utm.MarkDuplicates(raw)

	cands := make([]ScanCandidate, 0, len(raw)+len(portable)+len(errs))
	seen := make(map[string]struct{}, len(raw)+len(portable))
	unique := 0
	byUUID := make(map[string]string, len(raw)+len(portable))
	for _, cand := range raw {
		view := scanCandidate(*cand)
		if vm, ok := s.store.Get(view.UUID); ok {
			view.AlreadyImported = true
			_ = vm
		}
		if !view.AlreadyImported {
			if _, ok := s.store.FindByUTMPath(view.Path); ok {
				view.AlreadyImported = true
			}
		}
		if view.UUID != "" {
			byUUID[strings.ToUpper(view.UUID)] = view.Path
		}
		key := strings.ToUpper(view.UUID)
		if key == "" {
			key = filepath.Clean(view.Path)
		}
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			unique++
		}
		cands = append(cands, view)
	}
	for _, pc := range portable {
		view := portableCandidateView(pc)
		if view.UUID != "" {
			if first, ok := byUUID[strings.ToUpper(view.UUID)]; ok && first != view.Path {
				view.DuplicateOf = first
				view.Warnings = append(view.Warnings, "与 "+first+" 的 UUID 相同")
			} else if !ok {
				byUUID[strings.ToUpper(view.UUID)] = view.Path
			}
			if _, ok := s.store.Get(view.UUID); ok {
				view.AlreadyImported = true
			}
		}
		if !view.AlreadyImported && view.Path != "" {
			for _, existing := range s.store.List() {
				if existing.PortablePath == view.Path {
					view.AlreadyImported = true
					break
				}
			}
		}
		key := strings.ToUpper(view.UUID)
		if key == "" {
			key = filepath.Clean(view.Path)
		}
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			unique++
		}
		cands = append(cands, view)
	}
	for _, bad := range errs {
		key := filepath.Clean(bad.Path)
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			unique++
		}
		cands = append(cands, bad)
	}

	return ScanResult{
		Root:       scanRoot,
		Scanned:    len(bundles) + len(portable),
		Unique:     unique,
		Candidates: cands,
		Warnings:   []string{},
		DurationMS: s.now().Sub(start).Milliseconds(),
	}, nil
}

// Import imports each bundle independently. Duplicate UUIDs and shared disks are
// skipped with stable codes; partial failure still yields a result.
func (s *Service) Import(ctx context.Context, paths []string) (ImportResult, error) {
	s.importMu.Lock()
	defer s.importMu.Unlock()

	result := ImportResult{Imported: []VMView{}, Skipped: []ImportSkip{}, Failed: []ImportFailure{}}
	clean := make([]string, 0, len(paths))
	for _, rawPath := range dedupeStrings(paths) {
		path := expandUserPath(strings.TrimSpace(rawPath))
		if path == "" {
			result.Failed = append(result.Failed, ImportFailure{Code: "invalid_argument", Reason: "导入路径为空"})
			continue
		}
		abs, err := filepath.Abs(path)
		if err != nil || !filepath.IsAbs(path) {
			result.Failed = append(result.Failed, ImportFailure{Path: path, Code: "invalid_argument", Reason: "导入路径必须是绝对路径"})
			continue
		}
		clean = append(clean, abs)
	}
	part := s.importLocked(ctx, clean)
	result.Imported = append(result.Imported, part.Imported...)
	result.Skipped = append(result.Skipped, part.Skipped...)
	result.Failed = append(result.Failed, part.Failed...)
	return result, nil
}

// ImportUUIDs resolves UUIDs against the configured UTM root and then imports
// the matching bundles. Missing UUIDs are reported as failures.
func (s *Service) ImportUUIDs(ctx context.Context, uuids []string) ImportResult {
	result := ImportResult{Imported: []VMView{}, Skipped: []ImportSkip{}, Failed: []ImportFailure{}}
	wanted := make(map[string]struct{}, len(uuids))
	for _, u := range uuids {
		u = strings.ToUpper(strings.TrimSpace(u))
		if u != "" {
			wanted[u] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		result.Failed = append(result.Failed, ImportFailure{Code: "invalid_argument", Reason: "uuid 列表为空"})
		return result
	}
	s.importMu.Lock()
	defer s.importMu.Unlock()
	utmRoot := expandUserPath(strings.TrimSpace(s.cfg.UTMRoot))
	bundles, err := utm.ScanBundles(ctx, utmRoot, 6)
	if err != nil {
		result.Failed = append(result.Failed, ImportFailure{
			Path: utmRoot, Code: codeOf(err), Reason: errorMessage(err),
		})
		return result
	}
	found := make(map[string]string)
	for _, bundle := range bundles {
		parsed, err := s.parseBundle(ctx, bundle.Path)
		if err != nil {
			continue
		}
		uuid := strings.ToUpper(strings.TrimSpace(parsed.Config.Information.UUID))
		if _, ok := wanted[uuid]; ok {
			found[uuid] = bundle.Path
		}
	}
	paths := make([]string, 0, len(found))
	for u := range wanted {
		path, ok := found[u]
		if !ok {
			result.Failed = append(result.Failed, ImportFailure{
				Code: "not_found", Reason: fmt.Sprintf("在 %s 中未找到 UUID %s", utmRoot, u),
			})
			continue
		}
		paths = append(paths, path)
	}
	sub := s.importLocked(ctx, paths)
	result.Imported = sub.Imported
	result.Skipped = append(result.Skipped, sub.Skipped...)
	result.Failed = append(result.Failed, sub.Failed...)
	return result
}

func (s *Service) importLocked(ctx context.Context, paths []string) ImportResult {
	// Import already takes importMu; sharing the body keeps UUID resolution and
	// path imports on the same serialized path.
	result := ImportResult{Imported: []VMView{}, Skipped: []ImportSkip{}, Failed: []ImportFailure{}}
	normalizer := s.newNormalizer()
	for _, path := range dedupeStrings(paths) {
		vm, code, reason := s.importOne(ctx, normalizer, path)
		if code == "" && vm != nil {
			result.Imported = append(result.Imported, s.view(vm, s.mgr.Runtime(vm.ID)))
		} else if code == "duplicate_uuid" || code == "duplicate_disk" {
			result.Skipped = append(result.Skipped, ImportSkip{Path: path, UUID: vmID(vm), Code: code, Reason: reason})
		} else {
			result.Failed = append(result.Failed, ImportFailure{Path: path, Code: code, Reason: reason})
		}
	}
	return result
}

// importOne parses, normalizes, allocates ports and persists one bundle. The
// returned VM is nil when the import was skipped or failed.
func (s *Service) importOne(ctx context.Context, normalizer *utm.Normalizer, path string) (*store.VM, string, string) {
	if st, err := os.Stat(filepath.Join(path, portableFileName)); err == nil && st.Mode().IsRegular() {
		return s.importPortableOne(path)
	}
	bundle, err := s.parseBundle(ctx, path)
	if err != nil {
		return nil, codeOf(err), errorMessage(err)
	}
	vm, err := normalizer.Normalize(ctx, bundle)
	if err != nil {
		return nil, codeOf(err), errorMessage(err)
	}

	if _, ok := s.store.Get(vm.ID); ok {
		return vm, "duplicate_uuid", fmt.Sprintf("UUID %s 已导入", vm.ID)
	}
	if existing, ok := s.store.FindByUTMPath(path); ok {
		return vm, "duplicate_uuid", fmt.Sprintf("该 UTM bundle 已由 VM %s 导入", existing.Name)
	}
	for _, disk := range vm.Disks {
		if disk.Path == "" {
			continue
		}
		if other, usedPath, ok := s.store.FindByDiskPath(disk.Path); ok {
			return vm, "duplicate_disk", fmt.Sprintf("磁盘 %s 已被 VM %s 使用", usedPath, other.Name)
		}
	}

	vm.Name = s.uniqueName(vm.Name)
	if vm.Network != nil && vm.Network.MAC != "" {
		for _, other := range s.store.List() {
			if other.Network != nil && other.Network.MAC != "" &&
				strings.EqualFold(other.Network.MAC, vm.Network.MAC) {
				addNote(&vm.Notes, fmt.Sprintf("MAC 与 VM %s 相同，可能发生网络冲突", other.Name))
				break
			}
		}
	}

	if err := s.alloc.Assign(vm, s.store.UsedPorts()); err != nil {
		return nil, codeOf(err), errorMessage(err)
	}
	if err := s.ensureVars(vm); err != nil {
		return nil, codeOf(err), errorMessage(err)
	}
	s.assignMu.Lock()
	err = s.alloc.Assign(vm, s.store.UsedPorts())
	if err == nil {
		err = s.store.Create(vm)
	}
	s.assignMu.Unlock()
	if err != nil {
		return nil, codeOf(err), errorMessage(err)
	}
	s.log.Info("vm imported", "vm", vm.ID, "name", vm.Name, "utm_path", path)
	return vm, "", ""
}

// expandUserPath expands a leading "~", "~/" (and "~\" on Windows) to the
// current user's home directory. "~user" forms are left untouched; callers
// still require the result to be absolute.
func expandUserPath(path string) string {
	var rest string
	switch {
	case path == "~":
		rest = ""
	case strings.HasPrefix(path, "~/"):
		rest = path[2:]
	case runtime.GOOS == "windows" && strings.HasPrefix(path, `~\`):
		rest = path[2:]
	default:
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if rest == "" {
		return home
	}
	return filepath.Join(home, rest)
}

// resolveScanRoot expands ~, falls back to the configured UTM root when the
// caller left root empty, and reports whether that default was used. Explicit
// roots stay strict (missing or unreadable is a 400); a missing default root is
// handled by Scan as an empty result with a warning.
func (s *Service) resolveScanRoot(root string) (string, bool, error) {
	root = expandUserPath(strings.TrimSpace(root))
	usedDefault := root == ""
	if usedDefault {
		root = expandUserPath(strings.TrimSpace(s.cfg.UTMRoot))
	}
	if root == "" {
		return "", usedDefault, qmerr.New("invalid_argument", 400, "未指定扫描目录").
			WithDetail("field", "root")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", usedDefault, qmerr.Wrap("invalid_argument", 400, "扫描目录非法", err).
			WithDetail("root", root)
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		if usedDefault {
			return abs, true, nil
		}
		return "", false, qmerr.New("invalid_argument", 400, "扫描目录不存在或不是目录").
			WithDetail("root", abs)
	}
	if !usedDefault {
		// WalkDir silently yields zero bundles for an unreadable root; an
		// explicit root the user cannot read is a bad path, not an empty scan.
		dir, err := os.Open(abs)
		if err != nil {
			return "", false, qmerr.New("invalid_argument", 400, "扫描目录不可读").
				WithDetail("root", abs)
		}
		_ = dir.Close()
	}
	return abs, usedDefault, nil
}

func (s *Service) uniqueName(base string) string {
	return s.uniqueNameExcept(base, "")
}

// uniqueNameExcept is uniqueName but ignores the name given in except when
// collecting taken names — the caller may be replacing a record's own current
// name, which must not force the result onto the next suffix.
func (s *Service) uniqueNameExcept(base, except string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		base = "imported"
	}
	taken := make(map[string]struct{})
	for _, vm := range s.store.List() {
		if vm.Name != except {
			taken[vm.Name] = struct{}{}
		}
	}
	if _, exists := taken[base]; !exists {
		return truncateName(base)
	}
	for i := 2; i < 1000; i++ {
		suffix := fmt.Sprintf(" (%d)", i)
		candidate := truncateNameTo(base, 64-len(suffix)) + suffix
		if _, exists := taken[candidate]; !exists {
			return candidate
		}
	}
	return truncateName(base)
}

func truncateName(name string) string { return truncateNameTo(name, 64) }

func truncateNameTo(name string, limit int) string {
	if limit < 1 {
		limit = 1
	}
	if len(name) <= limit {
		return name
	}
	b := []byte(name)[:limit]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}

func addNote(notes *[]string, note string) {
	if note == "" {
		return
	}
	for _, existing := range *notes {
		if existing == note {
			return
		}
	}
	*notes = append(*notes, note)
}

func scanCandidate(c utm.Candidate) ScanCandidate {
	warnings := append([]string(nil), c.Warnings...)
	if warnings == nil {
		warnings = []string{}
	}
	return ScanCandidate{
		Kind:            "utm",
		Path:            c.Path,
		Name:            c.Name,
		UUID:            c.UUID,
		Backend:         c.Backend,
		Architecture:    c.Architecture,
		MemoryMB:        c.MemoryMB,
		CPUs:            c.CPUs,
		DirectKernel:    c.DirectKernel,
		HasTPM:          c.HasTPM,
		NetworkMode:     c.NetworkMode,
		DiskCount:       c.DiskCount,
		DiskBytes:       c.DiskBytes,
		AlreadyImported: c.AlreadyImported,
		DuplicateOf:     c.DuplicateOf,
		Warnings:        warnings,
		Error:           c.Error,
	}
}

func vmID(vm *store.VM) string {
	if vm == nil {
		return ""
	}
	return vm.ID
}

func dedupeStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, v := range in {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}
