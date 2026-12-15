package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/u-root/prebuilt/builder/pkg/spec"
)

const (
	containerSpecDir   = "/spec"
	containerSourceDir = "/src"
	containerWorkDir   = "/work"
	containerOutDir    = "/out"
)

// ContainerRunner executes commands inside an @sha256-pinned OCI image using
// docker or podman with --network=none for hermetic compilation.
type ContainerRunner struct {
	runtime string
	image   string
}

// NewContainer validates image and resolves the container runtime binary
// (auto-detecting docker or podman when runtimeBin is empty).
func NewContainer(runtimeBin, image string) (*ContainerRunner, error) {
	if err := spec.ValidatePinnedImage(image); err != nil {
		return nil, err
	}
	if runtimeBin == "" {
		for _, candidate := range []string{"docker", "podman"} {
			if p, err := exec.LookPath(candidate); err == nil {
				runtimeBin = p
				break
			}
		}
		if runtimeBin == "" {
			return nil, fmt.Errorf("no container runtime found (tried docker, podman); pass --local to run on host")
		}
	}
	return &ContainerRunner{
		runtime: runtimeBin,
		image:   image,
	}, nil
}

// Digest returns the pinned image reference.
func (r *ContainerRunner) Digest() string {
	return r.image
}

// Paths returns the fixed mount paths inside the container.
func (r *ContainerRunner) Paths(Workspace) Workspace {
	return Workspace{
		SpecDir:   containerSpecDir,
		SourceDir: containerSourceDir,
		WorkDir:   containerWorkDir,
		OutDir:    containerOutDir,
	}
}

func (r *ContainerRunner) isPodman() bool {
	return strings.Contains(strings.ToLower(filepath.Base(r.runtime)), "podman")
}

func (r *ContainerRunner) buildArgs(host Workspace, cmd Cmd, containerName string) ([]string, error) {
	if len(cmd.Args) == 0 {
		return nil, fmt.Errorf("runner command args must not be empty")
	}

	args := []string{"run", "--rm", "--init", "--network=none", "--name", containerName}
	uid, gid := os.Getuid(), os.Getgid()
	if r.isPodman() && uid > 0 {
		// Rootless podman maps the host UID to container UID 0 by
		// default; --userns=keep-id preserves host UID ownership on
		// mounted volumes.
		args = append(args, "--userns=keep-id")
	} else if uid >= 0 && gid >= 0 {
		args = append(args, "--user", fmt.Sprintf("%d:%d", uid, gid))
	}

	mounts := []struct {
		name      string
		hostDir   string
		targetDir string
		mode      string
	}{
		{"SpecDir", host.SpecDir, containerSpecDir, "ro"},
		{"SourceDir", host.SourceDir, containerSourceDir, "ro"},
		{"WorkDir", host.WorkDir, containerWorkDir, "rw"},
		{"OutDir", host.OutDir, containerOutDir, "rw"},
	}
	for _, m := range mounts {
		if m.hostDir == "" {
			return nil, fmt.Errorf("workspace %s must not be empty", m.name)
		}
		absDir, err := filepath.Abs(m.hostDir)
		if err != nil {
			return nil, fmt.Errorf("resolve %s: %w", m.name, err)
		}
		if strings.Contains(absDir[len(filepath.VolumeName(absDir)):], ":") {
			return nil, fmt.Errorf("workspace %s path %q must not contain ':'", m.name, absDir)
		}
		args = append(args, "-v", absDir+":"+m.targetDir+":"+m.mode)
	}

	if cmd.Dir != "" {
		args = append(args, "-w", cmd.Dir)
	}
	for _, kv := range cmd.Env {
		args = append(args, "-e", kv)
	}
	args = append(args, r.image)
	args = append(args, cmd.Args...)
	return args, nil
}

// Run invokes the configured container runtime with cmd. On context
// cancellation it force-removes the named container before returning so
// detached containers cannot continue writing to the host workspace.
func (r *ContainerRunner) Run(ctx context.Context, host Workspace, cmd Cmd) error {
	name := randomContainerName()
	args, err := r.buildArgs(host, cmd, name)
	if err != nil {
		return err
	}
	c := exec.CommandContext(ctx, r.runtime, args...)
	c.Stdout = cmd.Stdout
	if c.Stdout == nil {
		c.Stdout = os.Stdout
	}
	c.Stderr = cmd.Stderr
	if c.Stderr == nil {
		c.Stderr = os.Stderr
	}
	runErr := c.Run()
	if ctx.Err() != nil {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = exec.CommandContext(cleanCtx, r.runtime, "rm", "-f", name).Run()
	}
	return runErr
}

func randomContainerName() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "prebuilt-" + hex.EncodeToString(b[:])
}
