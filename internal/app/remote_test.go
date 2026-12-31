package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"qemu-manager/internal/store"
)

// seedRemoteVM writes a vmware-remote record into the store.
func seedRemoteVM(t *testing.T, st *store.Store, id, name string) *store.VM {
	t.Helper()
	vm := &store.VM{
		ID:       id,
		Name:     name,
		Source:   store.SourceVMwareRemote,
		MemoryMB: 2048,
		CPUs:     2,
		Accel:    "whpx", // placeholder label, see remoteVMFromProbe
		Firmware: store.FirmwareUEFI,
		Input:    store.InputNone,
		Remote: &store.RemoteInfo{
			Host:    "127.0.0.1",
			Port:    22,
			User:    "user",
			VMXPath: `F:\vmware\kylin2019\kylin2019.vmx`,
		},
	}
	if err := st.Create(vm); err != nil {
		t.Fatalf("seedRemoteVM: %v", err)
	}
	return vm
}

// TestRemotePrecheck drives the user requirement: when the remote host is
// unreachable, Start must refuse with a Chinese error and must not spawn any
// SSH/scp process. The dialer seam simulates 127.0.0.1 on an unbound port
// (connection refused) so the test is deterministic without a real network.
func TestRemotePrecheck(t *testing.T) {
	svc, _, st, _ := newTestService(t)
	vm := seedRemoteVM(t, st, "RM-111111111111", "kylin2019")

	channelUsed := false
	svc.remote.dialTCP = func(network, addr string, timeout time.Duration) error {
		// 不可达地址：127.0.0.1 随机高位未监听端口 → connection refused。
		return errors.New("dial tcp 127.0.0.1:58123: connect: connection refused")
	}
	svc.remote.runSSH = func(ctx context.Context, cfg RemoteConfig, cmd string, timeout time.Duration) ([]byte, []byte, error) {
		channelUsed = true
		return nil, nil, errors.New("ssh must not run after a failed precheck")
	}
	svc.remote.runSCP = func(ctx context.Context, cfg RemoteConfig, localPath, remotePath string) error {
		channelUsed = true
		return errors.New("scp must not run after a failed precheck")
	}

	_, err := svc.Start(context.Background(), vm.ID)
	if err == nil {
		t.Fatal("预检失败时 Start 应返回错误")
	}
	if msg := errorMessage(err); !strings.Contains(msg, "无法连接") {
		t.Fatalf("错误信息应包含「无法连接」，实际：%s", msg)
	}
	if !qmerrIsRemoteUnreachable(err) {
		t.Fatalf("错误码应为 remote_unreachable，实际：%s", codeOf(err))
	}
	if channelUsed {
		t.Fatal("预检失败后不得发起 SSH/scp")
	}
	if _, ok := st.Get(vm.ID); !ok {
		t.Fatal("预检失败不应影响本地记录")
	}
}

// qmerrIsRemoteUnreachable asserts the error code without importing qmerr's
// name into every assertion (codeOf already lives in this package).
func qmerrIsRemoteUnreachable(err error) bool {
	return codeOf(err) == "remote_unreachable"
}

// TestRemoteErrorHumanize checks each OpenSSH failure signature maps to its
// readable Chinese message.
func TestRemoteErrorHumanize(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want string
	}{
		{"dial refused", "ssh: connect to host 192.168.1.69 port 22: Connection refused", "无法连接"},
		{"permission denied", "user@192.168.1.69: Permission denied (publickey,keyboard-interactive).", "认证"},
		{"host key changed", "@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@\r\nREMOTE HOST IDENTIFICATION HAS CHANGED!", "重新信任"},
		{"timeout", "ssh: connect to host 192.168.1.69 port 22: Operation timed out", "无法连接"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := humanizeSSHError(tc.out, errors.New("exit status 255"))
			if err == nil {
				t.Fatal("应返回错误")
			}
			if msg := errorMessage(err); !strings.Contains(msg, tc.want) {
				t.Fatalf("错误信息应包含 %q，实际：%s", tc.want, msg)
			}
		})
	}
}

// TestRemoteDeleteLocalOnly drives the delete-protection requirement: deleting
// a remote VM only removes the local record. vmware-remote is not a source
// branch inside deleteVMDisks — if the remote short-circuit were missing,
// deleteDisks=true would fall through to the fail-closed default branch and
// return "未知来源，拒绝删除磁盘". A nil error therefore also proves the disk
// cleanup logic was never invoked.
func TestRemoteDeleteLocalOnly(t *testing.T) {
	svc, _, st, _ := newTestService(t)
	vm := seedRemoteVM(t, st, "RM-222222222222", "kylin2019")

	if err := svc.Delete(context.Background(), vm.ID, true); err != nil {
		t.Fatalf("Delete(remote, deleteDisks=true) 只应删除本地记录，返回错误：%v", err)
	}
	if _, ok := st.Get(vm.ID); ok {
		t.Fatal("store 中仍存在该远程 VM 记录")
	}
	// 幂等性：再次删除应报 not_found 而不是继续触碰任何东西。
	if err := svc.Delete(context.Background(), vm.ID, true); err == nil {
		t.Fatal("重复删除应返回 not_found")
	}
}

// stubRemoteChannel 只替身脚本上传，探针输出由 probeJSON 固定返回。
func stubRemoteChannel(svc *Service, probeJSON []byte) {
	svc.remote.runSSH = func(ctx context.Context, cfg RemoteConfig, cmd string, timeout time.Duration) ([]byte, []byte, error) {
		return probeJSON, nil, nil
	}
	svc.remote.runSCP = func(ctx context.Context, cfg RemoteConfig, localPath, remotePath string) error {
		return nil
	}
}

// TestSyncRemoteToleratesBadEntries drives the per-entry容错 contract: a good
// entry imports, an overlong/whitespace displayName is cleaned, entries that
// stay invalid after cleaning are skipped and counted — and none of them
// aborts the batch.
func TestSyncRemoteToleratesBadEntries(t *testing.T) {
	svc, _, st, _ := newTestService(t)
	if _, err := svc.RemoteSetConfig(RemoteConfigRequest{Host: "127.0.0.1", User: "user"}); err != nil {
		t.Fatalf("RemoteSetConfig: %v", err)
	}

	goodVMX := `F:\vmware\good\good.vmx`
	longVMX := `F:\vmware\long\long.vmx`
	cjkVMX := `F:\vmware\cjk\cjk.vmx`
	probe := []remoteProbeVM{
		{DisplayName: "goodvm", VMXPath: goodVMX, MemMB: 2048, CPUs: 2},
		// 80 字节 + 尾随空格：清洗后 80 字节，按 rune 截到 60 字节。
		{DisplayName: "  " + strings.Repeat("ab", 40) + "  ", VMXPath: longVMX, MemMB: 2048, CPUs: 2},
		// 30 个三字节汉字（90 字节）：截到 20 个 rune 恰好 60 字节，不得切出残缺 UTF-8。
		{DisplayName: strings.Repeat("虚", 30), VMXPath: cjkVMX, MemMB: 2048, CPUs: 2},
		// 非法条：displayName 清洗后为空 → 跳过。
		{DisplayName: "   ", VMXPath: `F:\vmware\bad\bad.vmx`, MemMB: 2048, CPUs: 2},
		// 非法条：vmxPath 为空 → 跳过。
		{DisplayName: "novmx", VMXPath: "   "},
	}
	payload, err := json.Marshal(probe)
	if err != nil {
		t.Fatalf("marshal probe: %v", err)
	}
	stubRemoteChannel(svc, payload)

	res, err := svc.SyncRemote(context.Background())
	if err != nil {
		t.Fatalf("SyncRemote 含坏条时不应报错，实际：%v", err)
	}
	if res.Total != 5 || res.Imported != 3 || res.Updated != 0 || res.Skipped != 2 {
		t.Fatalf("计数不符：want total=5 imported=3 updated=0 skipped=2，实际 %+v", res)
	}
	got, ok := st.Get(remoteVMID(goodVMX))
	if !ok || got.Name != "goodvm" {
		t.Fatalf("好条应入库为 goodvm，实际 ok=%v name=%q", ok, got.Name)
	}
	gotLong, ok := st.Get(remoteVMID(longVMX))
	if !ok {
		t.Fatal("超长名条目应清洗后入库")
	}
	if want := strings.Repeat("ab", 30); gotLong.Name != want || len(gotLong.Name) != 60 || !utf8.ValidString(gotLong.Name) {
		t.Fatalf("超长名应截断为 60 字节 ASCII，实际 %q (%d 字节)", gotLong.Name, len(gotLong.Name))
	}
	gotCJK, ok := st.Get(remoteVMID(cjkVMX))
	if !ok {
		t.Fatal("CJK 超长名条目应清洗后入库")
	}
	if want := strings.Repeat("虚", 20); gotCJK.Name != want || len(gotCJK.Name) != 60 || !utf8.ValidString(gotCJK.Name) {
		t.Fatalf("CJK 名应按 rune 截到 60 字节，实际 %q (%d 字节)", gotCJK.Name, len(gotCJK.Name))
	}
}

// TestSyncRemoteRenameStaysUnique drives the update-branch rename contract:
// a remote rename clashing with a local VM gets a unique suffix once, and
// repeated syncs keep that name instead of climbing suffixes.
func TestSyncRemoteRenameStaysUnique(t *testing.T) {
	svc, _, st, _ := newTestService(t)
	if _, err := svc.RemoteSetConfig(RemoteConfigRequest{Host: "127.0.0.1", User: "user"}); err != nil {
		t.Fatalf("RemoteSetConfig: %v", err)
	}

	renameVMX := `F:\vmware\rename\r.vmx`
	seedRemoteVM(t, st, remoteVMID(renameVMX), "oldname")
	// 本机另一台 VM 占住远端想要的新名字。
	local := &store.VM{
		ID:       "A1B2C3D4-E5F6-7890-ABCD-EF1234567890",
		Name:     "clash",
		Source:   store.SourceNew,
		MemoryMB: 2048,
		CPUs:     2,
		Accel:    "hvf",
		Firmware: store.FirmwareUEFI,
		Input:    store.InputNone,
	}
	if err := st.Create(local); err != nil {
		t.Fatalf("seed local clash VM: %v", err)
	}

	probe := []remoteProbeVM{{DisplayName: "clash", VMXPath: renameVMX, MemMB: 2048, CPUs: 2}}
	payload, err := json.Marshal(probe)
	if err != nil {
		t.Fatalf("marshal probe: %v", err)
	}
	stubRemoteChannel(svc, payload)

	res, err := svc.SyncRemote(context.Background())
	if err != nil {
		t.Fatalf("第一次同步不应报错，实际：%v", err)
	}
	if res.Updated != 1 || res.Skipped != 0 {
		t.Fatalf("第一次同步应为 updated=1，实际 %+v", res)
	}
	got, ok := st.Get(remoteVMID(renameVMX))
	if !ok || got.Name != "clash (2)" {
		t.Fatalf("改名后应唯一化为 clash (2)，实际 ok=%v name=%q", ok, got.Name)
	}

	// 第二次同步：远端名字没再变，不得爬升到 (3)。
	res, err = svc.SyncRemote(context.Background())
	if err != nil {
		t.Fatalf("第二次同步不应报错，实际：%v", err)
	}
	if res.Updated != 1 {
		t.Fatalf("第二次同步应为 updated=1，实际 %+v", res)
	}
	if got, _ := st.Get(remoteVMID(renameVMX)); got.Name != "clash (2)" {
		t.Fatalf("重复同步应保持 clash (2)，实际 %q", got.Name)
	}
}

// TestRemoteStateRefresh drives the background refresh contract: a probe
// reporting running=false and fresh disk usage updates the stored record
// (LastRunning=false plus disk fields) without a full manual sync.
func TestRemoteStateRefresh(t *testing.T) {
	svc, _, st, _ := newTestService(t)
	if _, err := svc.RemoteSetConfig(RemoteConfigRequest{Host: "127.0.0.1", User: "user"}); err != nil {
		t.Fatalf("RemoteSetConfig: %v", err)
	}
	vm := seedRemoteVM(t, st, remoteVMID(`F:\vmware\kylin2019\kylin2019.vmx`), "kylin2019")
	if _, err := st.Update(vm.ID, func(u *store.VM) error {
		u.Remote.LastRunning = true
		return nil
	}); err != nil {
		t.Fatalf("seed LastRunning: %v", err)
	}

	probe := []remoteProbeVM{{
		DisplayName:    "kylin2019",
		VMXPath:        vm.Remote.VMXPath,
		MemMB:          2048,
		CPUs:           2,
		Running:        false,
		DiskUsedBytes:  123456,
		DiskTotalBytes: 137438953472,
		DiskCount:      1,
	}}
	payload, err := json.Marshal(probe)
	if err != nil {
		t.Fatalf("marshal probe: %v", err)
	}
	stubRemoteChannel(svc, payload)

	res, err := svc.RefreshRemote(context.Background())
	if err != nil {
		t.Fatalf("RefreshRemote: %v", err)
	}
	if res.Total != 1 || res.Updated != 1 {
		t.Fatalf("计数不符：want total=1 updated=1，实际 %+v", res)
	}
	got, ok := st.Get(vm.ID)
	if !ok {
		t.Fatal("记录应仍存在")
	}
	if got.Remote.LastRunning {
		t.Fatal("探针返回 running=false 后 LastRunning 应更新为 false")
	}
	if got.Remote.DiskUsedBytes != 123456 || got.Remote.DiskTotalBytes != 137438953472 || got.Remote.DiskCount != 1 {
		t.Fatalf("磁盘字段未写入：%+v", got.Remote)
	}
	if got.Remote.LastSyncAt == "" {
		t.Fatal("LastSyncAt 应更新")
	}
}

// TestRemoteProbeFailureKeepsState drives the failure contract: an unreachable
// host returns an error, keeps the last measured state, and surfaces a
// "state may be stale" warning in list/get views.
func TestRemoteProbeFailureKeepsState(t *testing.T) {
	svc, _, st, _ := newTestService(t)
	if _, err := svc.RemoteSetConfig(RemoteConfigRequest{Host: "127.0.0.1", User: "user"}); err != nil {
		t.Fatalf("RemoteSetConfig: %v", err)
	}
	vm := seedRemoteVM(t, st, remoteVMID(`F:\vmware\kylin2019\kylin2019.vmx`), "kylin2019")
	if _, err := st.Update(vm.ID, func(u *store.VM) error {
		u.Remote.LastRunning = true
		return nil
	}); err != nil {
		t.Fatalf("seed LastRunning: %v", err)
	}

	sshErr := humanizeSSHError("ssh: connect to host 127.0.0.1 port 22: Connection refused", errors.New("exit status 255"))
	svc.remote.runSSH = func(ctx context.Context, cfg RemoteConfig, cmd string, timeout time.Duration) ([]byte, []byte, error) {
		return nil, nil, sshErr
	}
	svc.remote.runSCP = func(ctx context.Context, cfg RemoteConfig, localPath, remotePath string) error {
		return sshErr
	}

	if _, err := svc.RefreshRemote(context.Background()); err == nil {
		t.Fatal("SSH 不可达时 RefreshRemote 应返回错误")
	}
	got, ok := st.Get(vm.ID)
	if !ok || !got.Remote.LastRunning {
		t.Fatalf("探测失败不得改动 LastRunning，实际 ok=%v remote=%+v", ok, got.Remote)
	}

	views, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	foundList := false
	for _, v := range views {
		if v.ID != vm.ID {
			continue
		}
		for _, w := range v.Warnings {
			if strings.Contains(w, "状态可能过期") {
				foundList = true
			}
		}
		if v.State != "running" {
			t.Fatalf("探测失败应保留旧状态 running，实际 %q", v.State)
		}
	}
	if !foundList {
		t.Fatalf("List 视图应带「状态可能过期」警告，实际：%+v", views)
	}
	v, err := svc.Get(context.Background(), vm.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	foundGet := false
	for _, w := range v.Warnings {
		if strings.Contains(w, "状态可能过期") {
			foundGet = true
		}
	}
	if !foundGet {
		t.Fatalf("Get 视图应带「状态可能过期」警告，实际：%+v", v.Warnings)
	}
}

// TestBackgroundRefresh drives the background loop contract: it runs at once
// and on the ticker, the 2 s list poll never triggers SSH, local disk sizes
// are refreshed, and cancelling the context stops the goroutine.
func TestBackgroundRefresh(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	if _, err := svc.RemoteSetConfig(RemoteConfigRequest{Host: "127.0.0.1", User: "user"}); err != nil {
		t.Fatalf("RemoteSetConfig: %v", err)
	}
	svc.refreshInterval = 10 * time.Millisecond
	svc.refreshThrottle = 0 // 测试缩短间隔，关闭节流才能观察到多次探针

	probePayload := []byte("[]")
	var probeCalls atomic.Int64
	svc.remote.runSSH = func(ctx context.Context, cfg RemoteConfig, cmd string, timeout time.Duration) ([]byte, []byte, error) {
		if strings.Contains(cmd, "qm_vm_probe.ps1") {
			probeCalls.Add(1)
			return probePayload, nil, nil
		}
		return nil, nil, nil
	}
	svc.remote.runSCP = func(ctx context.Context, cfg RemoteConfig, localPath, remotePath string) error {
		return nil
	}

	// 本地 VM：磁盘文件已有 4096 字节，记录里 ActualSizeBytes=0。
	diskPath := filepath.Join(t.TempDir(), "disk.qcow2")
	if err := os.WriteFile(diskPath, make([]byte, 4096), 0o600); err != nil {
		t.Fatalf("write disk: %v", err)
	}
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Disks = []store.Disk{{
			Path:             diskPath,
			Interface:        "virtio",
			Media:            "disk",
			Format:           "qcow2",
			BootIndex:        0,
			ActualSizeBytes:  0,
			VirtualSizeBytes: 1 << 30,
		}}
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		svc.RunBackgroundRefresh(ctx)
		close(done)
	}()
	defer cancel()

	deadline := time.Now().Add(2 * time.Second)
	for probeCalls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if probeCalls.Load() < 2 {
		t.Fatalf("后台刷新应至少探测 2 次，实际 %d", probeCalls.Load())
	}

	diskDeadline := time.Now().Add(2 * time.Second)
	for {
		got, ok := st.Get(testVMID)
		if ok && len(got.Disks) == 1 && got.Disks[0].ActualSizeBytes == 4096 {
			break
		}
		if time.Now().After(diskDeadline) {
			t.Fatalf("后台刷新应更新本地磁盘 ActualSizeBytes=4096，实际 %+v", got)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 先停掉后台循环再断言 List 不触发 SSH，避免定时 tick 与计数断言竞态。
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ctx 取消后后台刷新循环应退出")
	}
	before := probeCalls.Load()
	for i := 0; i < 5; i++ {
		if _, err := svc.List(context.Background()); err != nil {
			t.Fatalf("List: %v", err)
		}
	}
	if got := probeCalls.Load(); got != before {
		t.Fatalf("列表轮询不得触发 SSH：之前 %d，之后 %d", before, got)
	}
}

// TestRefreshLocalDiskUsage drives the local stat contract: ActualSizeBytes
// follows the file size, an unchanged size causes no store write, and CD-ROM
// entries / VirtualSizeBytes stay untouched.
func TestRefreshLocalDiskUsage(t *testing.T) {
	svc, _, st, cfg := newTestService(t)
	diskPath := filepath.Join(t.TempDir(), "disk.qcow2")
	cdPath := filepath.Join(t.TempDir(), "install.iso")
	if err := os.WriteFile(diskPath, make([]byte, 100), 0o600); err != nil {
		t.Fatalf("write disk: %v", err)
	}
	if err := os.WriteFile(cdPath, make([]byte, 777), 0o600); err != nil {
		t.Fatalf("write cd: %v", err)
	}
	seedVM(t, st, cfg, func(vm *store.VM) {
		vm.Disks = []store.Disk{
			{
				Path:             diskPath,
				Interface:        "virtio",
				Media:            "disk",
				Format:           "qcow2",
				BootIndex:        0,
				ActualSizeBytes:  0,
				VirtualSizeBytes: 1 << 30,
			},
			{
				Path:             cdPath,
				Interface:        "usb",
				Media:            "cdrom",
				Format:           "raw",
				BootIndex:        1,
				ActualSizeBytes:  0,
				VirtualSizeBytes: 0,
			},
		}
	})

	svc.RefreshLocalDiskUsage()
	got, ok := st.Get(testVMID)
	if !ok {
		t.Fatal("VM 记录丢失")
	}
	if got.Disks[0].ActualSizeBytes != 100 {
		t.Fatalf("ActualSizeBytes 应更新为 100，实际 %d", got.Disks[0].ActualSizeBytes)
	}
	if got.Disks[0].VirtualSizeBytes != 1<<30 {
		t.Fatalf("VirtualSizeBytes 不得改动，实际 %d", got.Disks[0].VirtualSizeBytes)
	}
	if got.Disks[1].ActualSizeBytes != 0 {
		t.Fatalf("cdrom 不得被刷新，实际 %d", got.Disks[1].ActualSizeBytes)
	}

	// 值未变：不写 store（UpdatedAt 不变）。
	updatedAt := got.UpdatedAt
	time.Sleep(2 * time.Millisecond)
	svc.RefreshLocalDiskUsage()
	got, _ = st.Get(testVMID)
	if !got.UpdatedAt.Equal(updatedAt) {
		t.Fatalf("磁盘大小未变时不应写 store：UpdatedAt %v -> %v", updatedAt, got.UpdatedAt)
	}

	// 文件变大后再刷新，ActualSizeBytes 跟随。
	if err := os.WriteFile(diskPath, make([]byte, 250), 0o600); err != nil {
		t.Fatalf("rewrite disk: %v", err)
	}
	svc.RefreshLocalDiskUsage()
	got, _ = st.Get(testVMID)
	if got.Disks[0].ActualSizeBytes != 250 {
		t.Fatalf("ActualSizeBytes 应跟随为 250，实际 %d", got.Disks[0].ActualSizeBytes)
	}
}

// TestRemoteRefreshThrottle drives the server-side throttle: two RefreshRemote
// calls within the throttle window issue only one probe SSH.
func TestRemoteRefreshThrottle(t *testing.T) {
	svc, _, _, _ := newTestService(t)
	if _, err := svc.RemoteSetConfig(RemoteConfigRequest{Host: "127.0.0.1", User: "user"}); err != nil {
		t.Fatalf("RemoteSetConfig: %v", err)
	}
	var probeCalls atomic.Int64
	svc.remote.runSSH = func(ctx context.Context, cfg RemoteConfig, cmd string, timeout time.Duration) ([]byte, []byte, error) {
		if strings.Contains(cmd, "qm_vm_probe.ps1") {
			probeCalls.Add(1)
			return []byte("[]"), nil, nil
		}
		return nil, nil, nil
	}
	svc.remote.runSCP = func(ctx context.Context, cfg RemoteConfig, localPath, remotePath string) error {
		return nil
	}

	if _, err := svc.RefreshRemote(context.Background()); err != nil {
		t.Fatalf("第一次 RefreshRemote: %v", err)
	}
	if _, err := svc.RefreshRemote(context.Background()); err != nil {
		t.Fatalf("第二次 RefreshRemote: %v", err)
	}
	if probeCalls.Load() != 1 {
		t.Fatalf("5 秒内连续两次 RefreshRemote 只应探测 1 次，实际 %d", probeCalls.Load())
	}
}

// TestProbeCatalogReuploadsMissingScript drives the missing-script retry
// contract: when the first probe reports the script is missing, the refresh
// re-uploads both scripts once and succeeds on the second probe.
func TestProbeCatalogReuploadsMissingScript(t *testing.T) {
	svc, _, _, _ := newTestService(t)
	if _, err := svc.RemoteSetConfig(RemoteConfigRequest{Host: "127.0.0.1", User: "user"}); err != nil {
		t.Fatalf("RemoteSetConfig: %v", err)
	}
	var probeCalls atomic.Int64
	var scpCalls atomic.Int64
	svc.remote.runSSH = func(ctx context.Context, cfg RemoteConfig, cmd string, timeout time.Duration) ([]byte, []byte, error) {
		if !strings.Contains(cmd, "qm_vm_probe.ps1") || !strings.Contains(cmd, "-File") {
			// mkdir 命令。
			return nil, nil, nil
		}
		n := probeCalls.Add(1)
		if n == 1 {
			return nil, []byte("无法找到脚本文件"), errors.New("The term 'qm_vm_probe.ps1' 无法找到")
		}
		return []byte("[]"), nil, nil
	}
	svc.remote.runSCP = func(ctx context.Context, cfg RemoteConfig, localPath, remotePath string) error {
		scpCalls.Add(1)
		return nil
	}

	res, err := svc.RefreshRemote(context.Background())
	if err != nil {
		t.Fatalf("重传后应成功，实际错误：%v", err)
	}
	if res.Total != 0 {
		t.Fatalf("空清单 Total 应为 0，实际 %+v", res)
	}
	if got := probeCalls.Load(); got != 2 {
		t.Fatalf("应探测 2 次（首次失败 + 重传后重试），实际 %d", got)
	}
	// 初始上传与重传各上传 2 个脚本。
	if got := scpCalls.Load(); got != 4 {
		t.Fatalf("应上传两轮共 4 次（每轮 2 个脚本），实际 %d", got)
	}
}

// TestRemoteSyncPreservesGroup pins the upsert contract: a remote re-sync
// updates probe-owned fields but must never clear the user-assigned group.
func TestRemoteSyncPreservesGroup(t *testing.T) {
	svc, _, st, _ := newTestService(t)
	if _, err := svc.RemoteSetConfig(RemoteConfigRequest{Host: "127.0.0.1", User: "user"}); err != nil {
		t.Fatalf("RemoteSetConfig: %v", err)
	}
	vmx := `F:\vmware\grp\grp.vmx`
	vm := seedRemoteVM(t, st, remoteVMID(vmx), "grpvm")
	if _, err := st.Update(vm.ID, func(u *store.VM) error {
		u.Group = "开发"
		return nil
	}); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	probe := []remoteProbeVM{{DisplayName: "grpvm", VMXPath: vmx, MemMB: 4096, CPUs: 4}}
	payload, err := json.Marshal(probe)
	if err != nil {
		t.Fatalf("marshal probe: %v", err)
	}
	stubRemoteChannel(svc, payload)

	res, err := svc.SyncRemote(context.Background())
	if err != nil {
		t.Fatalf("SyncRemote: %v", err)
	}
	if res.Updated != 1 {
		t.Fatalf("res = %+v, want updated=1", res)
	}
	got, ok := st.Get(vm.ID)
	if !ok {
		t.Fatalf("remote VM %s missing", vm.ID)
	}
	if got.Group != "开发" {
		t.Fatalf("sync cleared group: %q", got.Group)
	}
	if got.MemoryMB != 4096 || got.CPUs != 4 {
		t.Fatalf("sync did not apply probe values: mem=%d cpus=%d", got.MemoryMB, got.CPUs)
	}
	view, err := svc.Get(context.Background(), vm.ID)
	if err != nil || view.Group != "开发" {
		t.Fatalf("remote view group = %q (%v)", view.Group, err)
	}
}

// TestRemoteSetupInfo pins the setup-info payload: two script entries with
// relative download URLs, preparation steps, public keys discovered from
// ~/.ssh/*.pub and the whitelist-only script reader.
func TestRemoteSetupInfo(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id_ed25519.pub"),
		[]byte("ssh-ed25519 AAAAC3Nza test@host\n"), 0o600); err != nil {
		t.Fatalf("write pubkey: %v", err)
	}

	svc, _, _, _ := newTestService(t)
	info := svc.RemoteSetupInfo()
	if len(info.Scripts) != 2 {
		t.Fatalf("scripts = %d, want 2", len(info.Scripts))
	}
	wantURLs := map[string]string{
		"qm_vm_probe.ps1": "/api/remotes/scripts/qm_vm_probe.ps1",
		"qm_vm_op.ps1":    "/api/remotes/scripts/qm_vm_op.ps1",
	}
	for _, s := range info.Scripts {
		if wantURLs[s.Name] == "" || s.URL != wantURLs[s.Name] {
			t.Fatalf("script %+v has wrong URL", s)
		}
		if strings.TrimSpace(s.Purpose) == "" {
			t.Fatalf("script %s purpose empty", s.Name)
		}
	}
	if len(info.Steps) == 0 {
		t.Fatal("steps must not be empty")
	}
	if len(info.PublicKeys) != 1 {
		t.Fatalf("public_keys = %d, want 1", len(info.PublicKeys))
	}
	if !strings.Contains(info.PublicKeys[0].Content, "ssh-ed25519") ||
		!strings.HasSuffix(info.PublicKeys[0].Path, "id_ed25519.pub") {
		t.Fatalf("public key = %+v", info.PublicKeys[0])
	}

	for _, name := range []string{"qm_vm_probe.ps1", "qm_vm_op.ps1"} {
		data, ok := svc.RemoteScript(name)
		if !ok || len(data) == 0 {
			t.Fatalf("%s = ok:%v len:%d", name, ok, len(data))
		}
		if !strings.Contains(strings.ToLower(string(data)), "vmrun") {
			t.Fatalf("%s must be the real embedded script mentioning vmrun", name)
		}
	}
	for _, bad := range []string{"../remote.go", "other.ps1", ""} {
		if _, ok := svc.RemoteScript(bad); ok {
			t.Fatalf("RemoteScript(%q) must be rejected", bad)
		}
	}

	// No public keys: empty list plus a keygen hint in Steps.
	emptyHome := t.TempDir()
	t.Setenv("HOME", emptyHome)
	t.Setenv("USERPROFILE", emptyHome)
	empty := svc.RemoteSetupInfo()
	if len(empty.PublicKeys) != 0 {
		t.Fatalf("expected no keys, got %+v", empty.PublicKeys)
	}
	hasHint := false
	for _, step := range empty.Steps {
		if strings.Contains(step, "ssh-keygen") {
			hasHint = true
		}
	}
	if !hasHint {
		t.Fatalf("steps missing ssh-keygen hint: %v", empty.Steps)
	}
}
