package launchd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Runner executes launchctl. Tests inject a fake so no system service is ever
// touched.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) error
}

// ExecRunner runs commands with argv (never a shell) and echoes them.
type ExecRunner struct {
	Out io.Writer
}

// Run implements Runner.
func (r ExecRunner) Run(ctx context.Context, name string, args ...string) error {
	if r.Out != nil {
		fmt.Fprintf(r.Out, "+ %s %s\n", name, strings.Join(args, " "))
	}
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stdout = r.Out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, detail)
		}
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

// InstallOptions selects output and execution. DryRun prints the plist and
// every launchctl command without creating directories, writing files or
// running launchctl.
type InstallOptions struct {
	DryRun bool
	Out    io.Writer
	Runner Runner
}

func (o InstallOptions) out() io.Writer {
	if o.Out != nil {
		return o.Out
	}
	return io.Discard
}

func (o InstallOptions) runner() Runner {
	if o.Runner != nil {
		return o.Runner
	}
	return ExecRunner{Out: o.out()}
}

func installCommands(c Config) [][]string {
	target := fmt.Sprintf("gui/%d/%s", c.UID, Label)
	domain := fmt.Sprintf("gui/%d", c.UID)
	return [][]string{
		{"bootout", target},
		{"bootstrap", domain, c.PlistPath()},
		{"enable", target},
		{"kickstart", "-k", target},
	}
}

// Install writes the plist and (re)bootstraps the agent. Running it twice is
// safe: the old job is booted out first and bootout "not loaded" is ignored.
func Install(ctx context.Context, c Config, opts InstallOptions) error {
	resolved, err := c.withDefaults()
	if err != nil {
		return err
	}
	if err := validateBase(resolved); err != nil {
		return err
	}
	data, err := Render(resolved)
	if err != nil {
		return err
	}
	out := opts.out()
	plist := resolved.PlistPath()
	commands := installCommands(resolved)

	if opts.DryRun {
		if underVolumes(resolved.BinPath) {
			fmt.Fprintf(out, "warning: 二进制位于 /Volumes，真实安装会拒绝（TCC/EX_CONFIG 风险）\n")
		}
		fmt.Fprintf(out, "plist: %s\n", plist)
		fmt.Fprintln(out, "--- plist begin ---")
		if _, err := out.Write(data); err != nil {
			return fmt.Errorf("write plist preview: %w", err)
		}
		fmt.Fprintln(out, "--- plist end ---")
		for i, args := range commands {
			note := ""
			if i == 0 {
				note = "   # 未加载时返回非 0，安装会忽略"
			}
			fmt.Fprintf(out, "launchctl %s%s\n", strings.Join(args, " "), note)
		}
		return nil
	}

	if err := ValidateForInstall(resolved); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		return fmt.Errorf("create LaunchAgents directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(resolved.Home, "Library", "Logs"), 0o700); err != nil {
		return fmt.Errorf("create Logs directory: %w", err)
	}
	if err := writeFileAtomic(plist, data, 0o644); err != nil {
		return err
	}

	runner := opts.runner()
	if err := runner.Run(ctx, "launchctl", commands[0]...); err != nil {
		fmt.Fprintf(out, "launchctl bootout: %v（未加载时属正常，继续）\n", err)
	}
	if err := runner.Run(ctx, "launchctl", commands[1]...); err != nil {
		return fmt.Errorf("launchctl bootstrap: %w", err)
	}
	if err := runner.Run(ctx, "launchctl", commands[2]...); err != nil {
		return fmt.Errorf("launchctl enable: %w", err)
	}
	if err := runner.Run(ctx, "launchctl", commands[3]...); err != nil {
		return fmt.Errorf("launchctl kickstart: %w", err)
	}
	fmt.Fprintf(out, "installed %s\n", plist)
	return nil
}

// Uninstall boots the agent out and removes the plist. It never deletes state,
// tokens, logs or VM disks.
func Uninstall(ctx context.Context, c Config, opts InstallOptions) error {
	resolved, err := c.withDefaults()
	if err != nil {
		return err
	}
	if resolved.Home == "" || !filepath.IsAbs(resolved.Home) {
		return fmt.Errorf("home directory must be absolute, got %q", resolved.Home)
	}
	plist := resolved.PlistPath()
	target := fmt.Sprintf("gui/%d/%s", resolved.UID, Label)
	out := opts.out()

	if opts.DryRun {
		fmt.Fprintf(out, "plist: %s\n", plist)
		fmt.Fprintf(out, "launchctl bootout %s   # 未加载时忽略\n", target)
		fmt.Fprintf(out, "remove %s\n", plist)
		return nil
	}

	runner := opts.runner()
	if err := runner.Run(ctx, "launchctl", "bootout", target); err != nil {
		fmt.Fprintf(out, "launchctl bootout: %v（未加载时属正常，继续）\n", err)
	}
	if err := os.Remove(plist); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove plist %s: %w", plist, err)
	}
	fmt.Fprintf(out, "uninstalled %s (state, logs and VM disks were not touched)\n", plist)
	return nil
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp plist: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(mode); err != nil {
		cleanup()
		return fmt.Errorf("chmod temp plist: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("write temp plist: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync temp plist: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close temp plist: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename plist into place: %w", err)
	}
	return nil
}
