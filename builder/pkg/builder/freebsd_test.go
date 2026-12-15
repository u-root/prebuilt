package builder

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/u-root/prebuilt/builder/pkg/runner"
)

func TestFreeBSDValidateAndBuild(t *testing.T) {
	b := FreeBSD{}
	if err := b.Validate("", map[string]any{}); err == nil {
		t.Fatal("expected error when target missing")
	}
	if err := b.Validate("", map[string]any{"target": "amd64", "kernconf": "../BAD"}); err == nil {
		t.Fatal("expected error for invalid kernconf")
	}

	ws := runner.Workspace{
		SpecDir:   t.TempDir(),
		SourceDir: t.TempDir(),
		WorkDir:   t.TempDir(),
		OutDir:    t.TempDir(),
	}
	if err := os.WriteFile(filepath.Join(ws.SpecDir, "MINIMAL"), []byte("include GENERIC\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fr := &fakeRunner{
		digest: "local",
		onRun: func(host runner.Workspace, cmd runner.Cmd) error {
			if slices.Contains(cmd.Args, "installkernel") {
				kdir := filepath.Join(host.WorkDir, "dest/boot/kernel")
				if err := os.MkdirAll(kdir, 0o755); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(kdir, "kernel"), []byte("freebsd-kernel"), 0o644)
			}
			return nil
		},
	}

	err := b.Build(context.Background(), Request{
		ID:        "kernel/freebsd_amd64",
		Workspace: ws,
		Runner:    fr,
		Params: map[string]any{
			"target":       "amd64",
			"target_arch":  "amd64",
			"kernconf":     "MINIMAL",
			"config":       "MINIMAL",
			"cross_bindir": "/usr/lib/llvm-16/bin",
			"jobs":         4,
		},
	})
	if err != nil {
		t.Fatalf("FreeBSD.Build: %v", err)
	}
	if len(fr.cmds) != 3 {
		t.Fatalf("expected 3 make.py steps (kernel-toolchain, buildkernel, installkernel), got %d", len(fr.cmds))
	}
	if !slices.Contains(fr.cmds[0].Args, "kernel-toolchain") || !slices.Contains(fr.cmds[0].Args, "--cross-bindir=/usr/lib/llvm-16/bin") {
		t.Errorf("step 0 args = %v", fr.cmds[0].Args)
	}
	if !slices.Contains(fr.cmds[1].Args, "buildkernel") || !slices.Contains(fr.cmds[1].Args, "KERNCONF=MINIMAL") {
		t.Errorf("step 1 args = %v", fr.cmds[1].Args)
	}
	if !slices.Contains(fr.cmds[2].Args, "installkernel") || !slices.Contains(fr.cmds[2].Args, "-DNO_ROOT") {
		t.Errorf("step 2 args = %v", fr.cmds[2].Args)
	}

	outBytes, err := os.ReadFile(filepath.Join(ws.OutDir, "kernel"))
	if err != nil {
		t.Fatalf("read collected kernel: %v", err)
	}
	if string(outBytes) != "freebsd-kernel" {
		t.Fatalf("kernel = %q, want freebsd-kernel", outBytes)
	}
}

func TestFreeBSDRejectsEscapingDestSymlink(t *testing.T) {
	b := FreeBSD{}
	ws := runner.Workspace{
		SpecDir:   t.TempDir(),
		SourceDir: t.TempDir(),
		WorkDir:   t.TempDir(),
		OutDir:    t.TempDir(),
	}
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outside, "boot/kernel"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "boot/kernel/kernel"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	fr := &fakeRunner{
		digest: "local",
		onRun: func(host runner.Workspace, cmd runner.Cmd) error {
			if slices.Contains(cmd.Args, "installkernel") {
				dest := filepath.Join(host.WorkDir, "dest")
				if err := os.RemoveAll(dest); err != nil {
					return err
				}
				return os.Symlink(outside, dest)
			}
			return nil
		},
	}
	err := b.Build(context.Background(), Request{
		ID:        "kernel/freebsd_amd64",
		Workspace: ws,
		Runner:    fr,
		Params: map[string]any{
			"target": "amd64",
		},
	})
	if err == nil {
		t.Fatal("expected error when WorkDir/dest is replaced with an escaping symlink")
	}
}
