//go:build linux

package runtime

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"planb/internal/universe"
)

// LinuxSpawner spawns Universes inside isolated Linux namespaces with hierarchical cgroups v2 limits.
type LinuxSpawner struct {
	CgroupRoot string
	Rootless   bool
}

func NewLinuxSpawner(cgroupRoot string, rootless bool) (*LinuxSpawner, error) {
	if cgroupRoot == "" {
		cgroupRoot = "/sys/fs/cgroup/planb"
	}
	return &LinuxSpawner{
		CgroupRoot: cgroupRoot,
		Rootless:   rootless,
	}, nil
}

type linuxProcess struct {
	cmd        *exec.Cmd
	cgroupRoot string
	cgroupPath string
}

func (p *linuxProcess) PID() int {
	if p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

func (p *linuxProcess) Kill() error {
	if p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	err := p.cmd.Process.Kill()
	_, _ = p.cmd.Process.Wait()
	CleanupCgroup(p.cgroupRoot, p.cgroupPath)
	return err
}

func (s *LinuxSpawner) Spawn(spec universe.Spec) (universe.Process, error) {
	if len(spec.Command) == 0 {
		return nil, fmt.Errorf("runtime: empty command for universe %q", spec.Name)
	}

	args := []string{"init-child", "--name", spec.Name}
	if spec.RootFS != "" {
		args = append(args, "--rootfs", spec.RootFS)
	}
	args = append(args, "--")
	args = append(args, spec.Command...)

	cmd := exec.Command("/proc/self/exe", args...)
	cmd.Stdin = nil
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	flags := uintptr(syscall.CLONE_NEWUTS | syscall.CLONE_NEWPID | syscall.CLONE_NEWNS | syscall.CLONE_NEWIPC)
	attr := &syscall.SysProcAttr{
		Cloneflags: flags,
	}
	if s.Rootless {
		attr.Cloneflags |= syscall.CLONE_NEWUSER
		attr.UidMappings = []syscall.SysProcIDMap{
			{ContainerID: 0, HostID: os.Getuid(), Size: 1},
		}
		attr.GidMappings = []syscall.SysProcIDMap{
			{ContainerID: 0, HostID: os.Getgid(), Size: 1},
		}
	}
	cmd.SysProcAttr = attr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("runtime: start child %q: %w", spec.Name, err)
	}

	// Best-effort cgroups v2 attachment when running with cgroup controller permissions.
	var appliedCgroupRoot string
	if s.CgroupRoot != "" && !s.Rootless {
		if err := ApplyCgroupLimits(s.CgroupRoot, spec.CgroupPath, spec.Resources, cmd.Process.Pid); err != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
			CleanupCgroup(s.CgroupRoot, spec.CgroupPath)
			return nil, err
		}
		appliedCgroupRoot = s.CgroupRoot
	}

	return &linuxProcess{
		cmd:        cmd,
		cgroupRoot: appliedCgroupRoot,
		cgroupPath: spec.CgroupPath,
	}, nil
}

// InitChild executes inside the freshly cloned Linux namespaces before exec'ing the target binary.
func InitChild(name, rootFS string, command []string) error {
	if len(command) == 0 {
		return fmt.Errorf("init-child: missing target command")
	}
	if err := syscall.Sethostname([]byte(name)); err != nil {
		return fmt.Errorf("init-child: sethostname: %w", err)
	}

	// Make mount propagation private so mounts never leak back to OS1.
	if err := syscall.Mount("", "/", "", syscall.MS_PRIVATE|syscall.MS_REC, ""); err != nil {
		return fmt.Errorf("init-child: mount private /: %w", err)
	}

	if rootFS != "" {
		if err := pivotInto(rootFS); err != nil {
			return fmt.Errorf("init-child: pivot_root: %w", err)
		}
	}
	if err := os.MkdirAll("/proc", 0555); err == nil {
		_ = syscall.Mount("proc", "/proc", "proc", 0, "")
	}

	binPath, err := exec.LookPath(command[0])
	if err != nil {
		return fmt.Errorf("init-child: lookpath %q: %w", command[0], err)
	}
	return syscall.Exec(binPath, command, os.Environ())
}

func pivotInto(newRoot string) error {
	absRoot, err := filepath.Abs(newRoot)
	if err != nil {
		return err
	}
	if err := syscall.Mount(absRoot, absRoot, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		return err
	}
	putOld := filepath.Join(absRoot, ".pivot_old")
	if err := os.MkdirAll(putOld, 0700); err != nil {
		return err
	}
	if err := syscall.PivotRoot(absRoot, putOld); err != nil {
		return err
	}
	if err := os.Chdir("/"); err != nil {
		return err
	}
	if err := syscall.Unmount("/.pivot_old", syscall.MNT_DETACH); err != nil {
		return err
	}
	return os.RemoveAll("/.pivot_old")
}
