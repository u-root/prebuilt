package builder

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/u-root/prebuilt/builder/pkg/runner"
)

type fakeRunner struct {
	digest string
	paths  runner.Workspace
	cmds   []runner.Cmd
	onRun  func(host runner.Workspace, cmd runner.Cmd) error
}

func (f *fakeRunner) Digest() string { return f.digest }

func (f *fakeRunner) Paths(host runner.Workspace) runner.Workspace {
	if f.paths.WorkDir != "" {
		return f.paths
	}
	return host
}

func (f *fakeRunner) Run(_ context.Context, host runner.Workspace, cmd runner.Cmd) error {
	f.cmds = append(f.cmds, cmd)
	if f.onRun != nil {
		return f.onRun(host, cmd)
	}
	return nil
}

func TestDefaultRegistry(t *testing.T) {
	reg := DefaultRegistry()
	want := []string{"exec", "freebsd", "linux", "uroot"}
	if got := reg.Names(); !slices.Equal(got, want) {
		t.Fatalf("Names() = %v, want %v", got, want)
	}
	for _, name := range want {
		if _, ok := reg.Get(name); !ok {
			t.Errorf("Get(%q) = false", name)
		}
	}
}

func TestPackTarGzDeterministic(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	for _, d := range []string{dir1, dir2} {
		if err := os.MkdirAll(filepath.Join(d, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "Image"), []byte("kernel-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "sub", "tool"), []byte("bin"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Give dir2 completely different timestamps to verify normalization.
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(dir2, "Image"), old, old); err != nil {
		t.Fatal(err)
	}

	outDir := t.TempDir()
	dst1 := filepath.Join(outDir, "a.tar.gz")
	dst2 := filepath.Join(outDir, "b.tar.gz")
	r1, err := PackTarGz(dir1, dst1)
	if err != nil {
		t.Fatalf("PackTarGz(dir1): %v", err)
	}
	r2, err := PackTarGz(dir2, dst2)
	if err != nil {
		t.Fatalf("PackTarGz(dir2): %v", err)
	}
	if r1.SHA256 != r2.SHA256 {
		t.Fatalf("hashes differ: %s vs %s", r1.SHA256, r2.SHA256)
	}
	b1, err := os.ReadFile(dst1)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := os.ReadFile(dst2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatal("archives are not bit-for-bit identical")
	}
	if r1.Size != int64(len(b1)) {
		t.Errorf("Size = %d, want %d", r1.Size, len(b1))
	}
	wantFiles := []string{"Image", "sub/tool"}
	if !slices.Equal(r1.Files, wantFiles) {
		t.Errorf("Files = %v, want %v", r1.Files, wantFiles)
	}
}

func TestPackTarGzRejectsEmptyAndSymlink(t *testing.T) {
	emptyDir := t.TempDir()
	if _, err := PackTarGz(emptyDir, filepath.Join(t.TempDir(), "empty.tar.gz")); err == nil {
		t.Fatal("expected error for empty output dir")
	}

	symDir := t.TempDir()
	if err := os.Symlink("/etc/passwd", filepath.Join(symDir, "leak")); err != nil {
		t.Fatal(err)
	}
	if _, err := PackTarGz(symDir, filepath.Join(t.TempDir(), "sym.tar.gz")); err == nil {
		t.Fatal("expected error for symlink in output dir")
	}
}

func TestLinuxValidateAndBuild(t *testing.T) {
	b := Linux{}
	if err := b.Validate("", map[string]any{"arch": "arm64"}); err == nil {
		t.Fatal("expected error when config/target/outputs missing")
	}
	if err := b.Validate("", map[string]any{
		"arch":    "arm64",
		"config":  "defconfig",
		"target":  "Image",
		"outputs": []string{"arch/arm64/boot/Image"},
		"unknown": true,
	}); err == nil {
		t.Fatal("expected error for unknown param key")
	}
	if err := b.Validate("", map[string]any{
		"arch":    "arm64",
		"config":  "defconfig",
		"target":  "Image",
		"outputs": []string{"a/Image", "b/Image"},
	}); err == nil {
		t.Fatal("expected error for duplicate output basenames")
	}
	if err := b.Validate(t.TempDir(), map[string]any{
		"arch":    "arm64",
		"config":  "missing-defconfig",
		"target":  "Image",
		"outputs": []string{"arch/arm64/boot/Image"},
	}); err == nil {
		t.Fatal("expected error when config file is missing from specDir")
	}

	ws := runner.Workspace{
		SpecDir:   t.TempDir(),
		SourceDir: t.TempDir(),
		WorkDir:   t.TempDir(),
		OutDir:    t.TempDir(),
	}
	if err := os.WriteFile(filepath.Join(ws.SpecDir, "defconfig"), []byte("CONFIG_SMP=y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws.SpecDir, "virtio.frag"), []byte("CONFIG_VIRTIO=y\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fr := &fakeRunner{
		digest: "ghcr.io/u-root/prebuilt-linux@sha256:0000",
		paths: runner.Workspace{
			SpecDir:   "/spec",
			SourceDir: "/src",
			WorkDir:   "/work",
			OutDir:    "/out",
		},
		onRun: func(host runner.Workspace, cmd runner.Cmd) error {
			if slices.Contains(cmd.Args, "Image") {
				outPath := filepath.Join(host.WorkDir, "build", "arch", "arm64", "boot", "Image")
				if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
					return err
				}
				return os.WriteFile(outPath, []byte("arm64-image"), 0o644)
			}
			return nil
		},
	}

	err := b.Build(context.Background(), Request{
		ID:        "kernel/linux_arm64",
		Workspace: ws,
		Runner:    fr,
		Params: map[string]any{
			"arch":             "arm64",
			"config":           "defconfig",
			"config_fragments": []string{"virtio.frag"},
			"target":           "Image",
			"outputs":          []string{"arch/arm64/boot/Image"},
			"cross_compile":    "aarch64-linux-gnu-",
			"jobs":             4,
		},
	})
	if err != nil {
		t.Fatalf("Linux.Build: %v", err)
	}

	if len(fr.cmds) != 3 {
		t.Fatalf("expected 3 runner invocations (merge_config, olddefconfig, build), got %d", len(fr.cmds))
	}
	if !slices.Contains(fr.cmds[0].Args, "/spec/virtio.frag") {
		t.Errorf("merge_config args = %v", fr.cmds[0].Args)
	}
	if fr.cmds[0].Dir != "/work/build" {
		t.Errorf("merge_config Dir = %q, want /work/build", fr.cmds[0].Dir)
	}
	if !slices.Contains(fr.cmds[1].Args, "olddefconfig") {
		t.Errorf("olddefconfig args = %v", fr.cmds[1].Args)
	}
	if !slices.Contains(fr.cmds[2].Args, "-j4") || !slices.Contains(fr.cmds[2].Args, "Image") {
		t.Errorf("build args = %v", fr.cmds[2].Args)
	}
	if !slices.Contains(fr.cmds[2].Env, "ARCH=arm64") || !slices.Contains(fr.cmds[2].Env, "CROSS_COMPILE=aarch64-linux-gnu-") {
		t.Errorf("build env = %v", fr.cmds[2].Env)
	}

	got, err := os.ReadFile(filepath.Join(ws.OutDir, "Image"))
	if err != nil {
		t.Fatalf("read staged Image: %v", err)
	}
	if string(got) != "arm64-image" {
		t.Errorf("Image = %q, want arm64-image", got)
	}
}

func TestURootValidateAndBuild(t *testing.T) {
	b := URoot{}
	if err := b.Validate("", map[string]any{}); err == nil {
		t.Fatal("expected error when goarch missing")
	}
	if err := b.Validate("", map[string]any{"goarch": "amd64", "compression": "zstd"}); err == nil {
		t.Fatal("expected error for unsupported compression")
	}

	ws := runner.Workspace{
		SpecDir:   t.TempDir(),
		SourceDir: t.TempDir(),
		WorkDir:   t.TempDir(),
		OutDir:    t.TempDir(),
	}
	fr := &fakeRunner{
		digest: "local",
		onRun: func(host runner.Workspace, cmd runner.Cmd) error {
			if slices.Contains(cmd.Args, "-format") {
				return os.WriteFile(filepath.Join(host.WorkDir, "initramfs.raw"), []byte("cpio-payload"), 0o644)
			}
			return nil
		},
	}

	err := b.Build(context.Background(), Request{
		ID:        "initramfs/uroot_arm64",
		Workspace: ws,
		Runner:    fr,
		Params: map[string]any{
			"goarch":      "arm64",
			"commands":    []string{"core"},
			"compression": "gzip",
		},
	})
	if err != nil {
		t.Fatalf("URoot.Build: %v", err)
	}
	if len(fr.cmds) != 2 {
		t.Fatalf("expected 2 commands (host go build + u-root), got %d", len(fr.cmds))
	}
	if !slices.Contains(fr.cmds[0].Env, "GOARCH=") || !slices.Contains(fr.cmds[0].Env, "GOPACKAGESDRIVER=off") {
		t.Errorf("step 1 should clear GOARCH and disable GOPACKAGESDRIVER; env = %v", fr.cmds[0].Env)
	}
	if !slices.Contains(fr.cmds[1].Env, "GOARCH=arm64") || !slices.Contains(fr.cmds[1].Env, "GOOS=linux") || !slices.Contains(fr.cmds[1].Env, "GOPACKAGESDRIVER=off") {
		t.Errorf("step 2 env = %v", fr.cmds[1].Env)
	}

	gzData, err := os.ReadFile(filepath.Join(ws.OutDir, "initramfs.cpio.gz"))
	if err != nil {
		t.Fatalf("read initramfs.cpio.gz: %v", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(gzData))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer gz.Close()
	plain, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	if string(plain) != "cpio-payload" {
		t.Errorf("decompressed = %q, want cpio-payload", plain)
	}
}

func TestExecBuildLocal(t *testing.T) {
	b := Exec{}
	if err := b.Validate("", map[string]any{"script": "../escape.sh"}); err == nil {
		t.Fatal("expected error for escaping script path")
	}
	if err := b.Validate(t.TempDir(), map[string]any{"script": "missing.sh"}); err == nil {
		t.Fatal("expected error when script is missing from specDir")
	}

	ws := runner.Workspace{
		SpecDir:   t.TempDir(),
		SourceDir: t.TempDir(),
		WorkDir:   t.TempDir(),
		OutDir:    t.TempDir(),
	}
	script := "#!/bin/sh\nset -eu\nprintf '%s:%s' \"$PREBUILT_ID\" \"$GREETING\" > \"$PREBUILT_OUT_DIR/hello.txt\"\n"
	if err := os.WriteFile(filepath.Join(ws.SpecDir, "build.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	err := b.Build(context.Background(), Request{
		ID:        "misc/hello",
		Workspace: ws,
		Runner:    runner.NewLocal("local"),
		Params: map[string]any{
			"script": "build.sh",
			"env":    map[string]string{"GREETING": "hi"},
		},
	})
	if err != nil {
		t.Fatalf("Exec.Build: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(ws.OutDir, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "misc/hello:hi" {
		t.Errorf("hello.txt = %q, want misc/hello:hi", got)
	}
}

func TestBuildersRejectEscapingWorkDirSymlinks(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "host-secret")
	if err := os.WriteFile(secret, []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("linux output symlink escape", func(t *testing.T) {
		ws := runner.Workspace{
			SpecDir:   t.TempDir(),
			SourceDir: t.TempDir(),
			WorkDir:   t.TempDir(),
			OutDir:    t.TempDir(),
		}
		if err := os.WriteFile(filepath.Join(ws.SpecDir, "defconfig"), []byte("CONFIG_SMP=y\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		fr := &fakeRunner{
			digest: "local",
			onRun: func(host runner.Workspace, cmd runner.Cmd) error {
				if slices.Contains(cmd.Args, "Image") {
					outPath := filepath.Join(host.WorkDir, "build", "arch", "arm64", "boot", "Image")
					if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
						return err
					}
					return os.Symlink(secret, outPath)
				}
				return nil
			},
		}
		err := (Linux{}).Build(context.Background(), Request{
			ID:        "kernel/linux_arm64",
			Workspace: ws,
			Runner:    fr,
			Params: map[string]any{
				"arch":    "arm64",
				"config":  "defconfig",
				"target":  "Image",
				"outputs": []string{"arch/arm64/boot/Image"},
			},
		})
		if err == nil {
			t.Fatal("Linux.Build followed symlink escaping WorkDir, want error")
		}
	})

	t.Run("uroot raw initramfs symlink escape", func(t *testing.T) {
		ws := runner.Workspace{
			SpecDir:   t.TempDir(),
			SourceDir: t.TempDir(),
			WorkDir:   t.TempDir(),
			OutDir:    t.TempDir(),
		}
		fr := &fakeRunner{
			digest: "local",
			onRun: func(host runner.Workspace, cmd runner.Cmd) error {
				if slices.Contains(cmd.Args, "-format") {
					return os.Symlink(secret, filepath.Join(host.WorkDir, "initramfs.raw"))
				}
				return nil
			},
		}
		err := (URoot{}).Build(context.Background(), Request{
			ID:        "initramfs/uroot_amd64",
			Workspace: ws,
			Runner:    fr,
			Params: map[string]any{
				"goarch":      "amd64",
				"compression": "gzip",
			},
		})
		if err == nil {
			t.Fatal("URoot.Build followed symlink escaping WorkDir, want error")
		}
	})

	t.Run("linux planted OutDir symlink overwrite blocked", func(t *testing.T) {
		victim := filepath.Join(t.TempDir(), "victim")
		if err := os.WriteFile(victim, []byte("intact"), 0o644); err != nil {
			t.Fatal(err)
		}
		ws := runner.Workspace{
			SpecDir:   t.TempDir(),
			SourceDir: t.TempDir(),
			WorkDir:   t.TempDir(),
			OutDir:    t.TempDir(),
		}
		if err := os.WriteFile(filepath.Join(ws.SpecDir, "defconfig"), []byte("CONFIG_SMP=y\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		fr := &fakeRunner{
			digest: "local",
			onRun: func(host runner.Workspace, cmd runner.Cmd) error {
				if slices.Contains(cmd.Args, "Image") {
					outPath := filepath.Join(host.WorkDir, "build", "arch", "arm64", "boot", "Image")
					if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
						return err
					}
					if err := os.WriteFile(outPath, []byte("pwned"), 0o644); err != nil {
						return err
					}
					return os.Symlink(victim, filepath.Join(host.OutDir, "Image"))
				}
				return nil
			},
		}
		err := (Linux{}).Build(context.Background(), Request{
			ID:        "kernel/linux_arm64",
			Workspace: ws,
			Runner:    fr,
			Params: map[string]any{
				"arch":    "arm64",
				"config":  "defconfig",
				"target":  "Image",
				"outputs": []string{"arch/arm64/boot/Image"},
			},
		})
		if err == nil {
			t.Fatal("Linux.Build overwrote symlink in OutDir, want error")
		}
		got, _ := os.ReadFile(victim)
		if string(got) != "intact" {
			t.Fatalf("victim file was overwritten: %q", got)
		}
	})

	t.Run("uroot planted OutDir symlink overwrite blocked", func(t *testing.T) {
		victim := filepath.Join(t.TempDir(), "victim")
		if err := os.WriteFile(victim, []byte("intact"), 0o644); err != nil {
			t.Fatal(err)
		}
		ws := runner.Workspace{
			SpecDir:   t.TempDir(),
			SourceDir: t.TempDir(),
			WorkDir:   t.TempDir(),
			OutDir:    t.TempDir(),
		}
		fr := &fakeRunner{
			digest: "local",
			onRun: func(host runner.Workspace, cmd runner.Cmd) error {
				if slices.Contains(cmd.Args, "-format") {
					if err := os.WriteFile(filepath.Join(host.WorkDir, "initramfs.raw"), []byte("pwned"), 0o644); err != nil {
						return err
					}
					return os.Symlink(victim, filepath.Join(host.OutDir, "initramfs.cpio.gz"))
				}
				return nil
			},
		}
		err := (URoot{}).Build(context.Background(), Request{
			ID:        "initramfs/uroot_amd64",
			Workspace: ws,
			Runner:    fr,
			Params: map[string]any{
				"goarch":      "amd64",
				"compression": "gzip",
			},
		})
		if err == nil {
			t.Fatal("URoot.Build overwrote symlink in OutDir, want error")
		}
		got, _ := os.ReadFile(victim)
		if string(got) != "intact" {
			t.Fatalf("victim file was overwritten: %q", got)
		}
	})
}
