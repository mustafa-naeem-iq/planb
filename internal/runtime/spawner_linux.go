//go:build linux

package runtime

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"

	"planb/internal/fs9p"
	"planb/internal/store"
	"planb/internal/universe"
)

// LinuxSpawner spawns Universes inside isolated Linux namespaces with hierarchical cgroups v2 limits,
// optional overlayfs + pivot_root isolation for hermetic store packages, and a scoped /universe 9P mount.
type LinuxSpawner struct {
	CgroupRoot string
	StoreDir   string
	WorkDir    string
	Rootless   bool
	sockSeq    atomic.Int64
}

func NewLinuxSpawner(cgroupRoot, storeDir, workDir string, rootless bool) (*LinuxSpawner, error) {
	if cgroupRoot == "" {
		cgroupRoot = "/sys/fs/cgroup/planb"
	}
	if storeDir == "" {
		storeDir = "/var/lib/planb/store"
	}
	if workDir == "" {
		workDir = "/var/lib/planb/work"
	}
	return &LinuxSpawner{
		CgroupRoot: cgroupRoot,
		StoreDir:   storeDir,
		WorkDir:    workDir,
		Rootless:   rootless,
	}, nil
}

type linuxProcess struct {
	cmd         *exec.Cmd
	cgroupRoot  string
	cgroupPath  string
	overlayBase string
	uniListener net.Listener
	uniSock     string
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
	if p.uniListener != nil {
		_ = p.uniListener.Close()
	}
	if p.uniSock != "" {
		_ = os.Remove(p.uniSock)
	}
	CleanupCgroup(p.cgroupRoot, p.cgroupPath)
	CleanupOverlay(p.overlayBase)
	return err
}

func (s *LinuxSpawner) Spawn(spec universe.Spec) (universe.Process, error) {
	if len(spec.Command) == 0 {
		return nil, fmt.Errorf("runtime: empty command for universe %q", spec.Name)
	}

	var pkgLower, overlayBase string
	if spec.Package != "" {
		st, err := store.New(s.StoreDir)
		if err != nil {
			return nil, err
		}
		pkgLower, err = st.Path(spec.Package)
		if err != nil {
			return nil, err
		}
		overlayBase, _, _, _ = OverlayPaths(s.WorkDir, spec.CgroupPath)
	}

	var uniListener net.Listener
	var uniSock string
	if spec.Self != nil && (pkgLower != "" || spec.RootFS != "") {
		socksDir := filepath.Join(s.WorkDir, "socks")
		if err := os.MkdirAll(socksDir, 0755); err != nil {
			return nil, fmt.Errorf("runtime: mkdir socks: %w", err)
		}
		uniSock = ShortSockPath(s.WorkDir, s.sockSeq.Add(1))
		_ = os.Remove(uniSock)
		ln, err := net.Listen("unix", uniSock)
		if err != nil {
			return nil, fmt.Errorf("runtime: listen universe 9p socket: %w", err)
		}
		uniListener = ln
		srv := fs9p.NewServer(spec.Self)
		go func() {
			err := srv.Serve(ln)
			if err != nil && !strings.Contains(err.Error(), "use of closed network connection") {
				fmt.Fprintf(os.Stderr, "planb: 9p server %s error: %v\n", spec.Name, err)
			}
		}()
	}

	cleanupOnFail := func() {
		if uniListener != nil {
			_ = uniListener.Close()
		}
		if uniSock != "" {
			_ = os.Remove(uniSock)
		}
		CleanupOverlay(overlayBase)
	}

	args := []string{"init-child", "--name", spec.Name}
	if spec.RootFS != "" {
		args = append(args, "--rootfs", spec.RootFS)
	}
	if pkgLower != "" {
		args = append(args, "--pkg-lower", pkgLower, "--overlay-base", overlayBase)
	}
	if uniSock != "" {
		args = append(args, "--universe-sock", uniSock)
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
		cleanupOnFail()
		return nil, fmt.Errorf("runtime: start child %q: %w", spec.Name, err)
	}

	var appliedCgroupRoot string
	if s.CgroupRoot != "" && !s.Rootless {
		if err := AttachCgroup(s.CgroupRoot, spec.CgroupPath, cmd.Process.Pid); err != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
			CleanupCgroup(s.CgroupRoot, spec.CgroupPath)
			cleanupOnFail()
			return nil, err
		}
		appliedCgroupRoot = s.CgroupRoot
	}

	return &linuxProcess{
		cmd:         cmd,
		cgroupRoot:  appliedCgroupRoot,
		cgroupPath:  spec.CgroupPath,
		overlayBase: overlayBase,
		uniListener: uniListener,
		uniSock:     uniSock,
	}, nil
}

// Usage reads live bottom-up cgroups v2 memory and CPU usage for cgroupPath (self + descendants).
func (s *LinuxSpawner) Usage(cgroupPath string) (universe.Usage, error) {
	if s.CgroupRoot == "" || s.Rootless {
		return universe.Usage{}, nil
	}
	memBytes, cpuUsec, err := ReadCgroupUsage(s.CgroupRoot, cgroupPath)
	if err != nil {
		return universe.Usage{}, err
	}
	return universe.Usage{
		MemoryBytes: memBytes,
		CPUUsec:     cpuUsec,
	}, nil
}

// InitChild executes inside the freshly cloned Linux namespaces before exec'ing the target binary.
func InitChild(name, rootFS, pkgLower, overlayBase, uniSock string, command []string) error {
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

	if pkgLower != "" && overlayBase != "" {
		upper := filepath.Join(overlayBase, "upper")
		work := filepath.Join(overlayBase, "work")
		merged := filepath.Join(overlayBase, "merged")
		for _, d := range []string{upper, work, merged} {
			if err := os.MkdirAll(d, 0755); err != nil {
				return fmt.Errorf("init-child: overlay mkdir %s: %w", d, err)
			}
		}
		if err := syscall.Mount("overlay", merged, "overlay", 0, OverlayMountData(pkgLower, upper, work)); err != nil {
			return fmt.Errorf("init-child: mount overlay: %w", err)
		}
		rootFS = merged
	}

	if rootFS != "" {
		mountMinimalDev(rootFS)
		if uniSock != "" {
			uniDir := filepath.Join(rootFS, "universe")
			if err := os.MkdirAll(uniDir, 0755); err != nil {
				return fmt.Errorf("init-child: mkdir /universe: %w", err)
			}
			if err := syscall.Mount(uniSock, uniDir, "9p", 0, "trans=unix,version=9p2000,uname=planb"); err != nil {
				return fmt.Errorf("init-child: mount /universe 9p: %w", err)
			}
		}
		if err := pivotInto(rootFS); err != nil {
			return fmt.Errorf("init-child: pivot_root: %w", err)
		}
		_ = os.Setenv("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
		if os.Getenv("HOME") == "" {
			_ = os.Setenv("HOME", "/root")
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

// Enter attaches an interactive or one-shot command inside the target PID's Linux namespaces.
func Enter(pid int, command []string) error {
	nsenterPath, err := exec.LookPath("nsenter")
	if err != nil {
		return fmt.Errorf("runtime: nsenter not found: %w", err)
	}
	cmd := exec.Command(nsenterPath, BuildEnterArgs(pid, command)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func mountMinimalDev(rootFS string) {
	devDir := filepath.Join(rootFS, "dev")
	if err := os.MkdirAll(devDir, 0755); err != nil {
		return
	}
	for _, name := range []string{"null", "zero", "random", "urandom"} {
		src := filepath.Join("/dev", name)
		dst := filepath.Join(devDir, name)
		if f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY, 0666); err == nil {
			_ = f.Close()
			_ = syscall.Mount(src, dst, "", syscall.MS_BIND, "")
		}
	}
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
