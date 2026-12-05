//go:build linux

package runtime

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mustafa-naeem-iq/planb/internal/fs9p"
	"github.com/mustafa-naeem-iq/planb/internal/pkg"
	"github.com/mustafa-naeem-iq/planb/internal/universe"
)

// LinuxSpawner spawns Universes inside isolated Linux namespaces with accounting-only
// cgroups v2, stacked overlayfs + pivot_root isolation, auto-injected /bin/planb,
// a scoped /mnt/univ 9P2000 mount, and a live PTY console (/cons).
type LinuxSpawner struct {
	CgroupRoot   string
	PkgDir       string
	RunDir       string
	Rootless     bool
	sockSeq      atomic.Int64
	mu           sync.Mutex
	layersByPath map[string][]string
}

func NewLinuxSpawner(cgroupRoot, pkgDir, runDir string, rootless bool) (*LinuxSpawner, error) {
	if cgroupRoot == "" {
		cgroupRoot = "/sys/fs/cgroup/planb"
	}
	if pkgDir == "" {
		pkgDir = "/var/db/planb/pkg"
	}
	if runDir == "" {
		runDir = "/var/run/planb"
	}
	if err := ensureCgroupV2Mounted(cgroupRoot, rootless); err != nil {
		return nil, err
	}
	return &LinuxSpawner{
		CgroupRoot:   cgroupRoot,
		PkgDir:       pkgDir,
		RunDir:       runDir,
		Rootless:     rootless,
		layersByPath: make(map[string][]string),
	}, nil
}

func ensureCgroupV2Mounted(cgroupRoot string, rootless bool) error {
	if rootless || !IsSysFsCgroupPath(cgroupRoot) {
		return nil
	}
	const cgroupMount = "/sys/fs/cgroup"
	const ctrlFile = cgroupMount + "/cgroup.controllers"
	if _, err := os.Stat(ctrlFile); err != nil {
		_ = os.MkdirAll(cgroupMount, 0755)
		if merr := syscall.Mount("none", cgroupMount, "cgroup2", 0, ""); merr != nil {
			if _, serr := os.Stat(ctrlFile); serr != nil {
				return fmt.Errorf("runtime: auto-mount cgroup2 on %s: %w", cgroupMount, merr)
			}
		}
	}
	if raw, err := os.ReadFile(ctrlFile); err == nil {
		avail := make(map[string]bool)
		for _, f := range strings.Fields(string(raw)) {
			avail[f] = true
		}
		for _, want := range []string{"cpu", "memory"} {
			if avail[want] {
				_ = os.WriteFile(filepath.Join(cgroupMount, "cgroup.subtree_control"), []byte("+"+want+"\n"), 0644)
			}
		}
	}
	return nil
}

func (s *LinuxSpawner) getLayers(path string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ls := s.layersByPath[path]
	return append([]string(nil), ls...)
}

func (s *LinuxSpawner) setLayers(path string, ls []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.layersByPath[path] = append([]string(nil), ls...)
}

func (s *LinuxSpawner) deleteLayers(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.layersByPath, path)
}

type linuxProcess struct {
	cmd          *exec.Cmd
	spawner      *LinuxSpawner
	cgroupRoot   string
	cgroupPath   string
	overlayBase  string
	extraWorkDir string
	uniListener  net.Listener
	uniSock      string
	cons         *universe.ConsoleStream
	waitOnce     sync.Once
}

func (p *linuxProcess) wait() {
	p.waitOnce.Do(func() {
		if p.cmd != nil {
			_ = p.cmd.Wait()
		}
	})
}

func (p *linuxProcess) PID() int {
	if p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

func (p *linuxProcess) Console() universe.Console {
	return p.cons
}

func (p *linuxProcess) Kill() error {
	if p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	err := p.cmd.Process.Kill()
	p.wait()
	if p.cons != nil {
		_ = p.cons.Close()
	}
	if p.uniListener != nil {
		_ = p.uniListener.Close()
	}
	if p.uniSock != "" {
		_ = os.Remove(p.uniSock)
	}
	if p.spawner != nil {
		p.spawner.deleteLayers(p.cgroupPath)
	}
	CleanupCgroup(p.cgroupRoot, p.cgroupPath)
	CleanupOverlay(p.overlayBase)
	CleanupOverlay(p.extraWorkDir)
	return err
}

func sameMount(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false
	}
	ast, ok1 := ai.Sys().(*syscall.Stat_t)
	bst, ok2 := bi.Sys().(*syscall.Stat_t)
	return ok1 && ok2 && ast.Dev == bst.Dev
}

func (s *LinuxSpawner) Spawn(spec universe.Spec) (universe.Process, error) {
	if len(spec.Command) == 0 {
		return nil, fmt.Errorf("runtime: empty command for universe %q", spec.Name)
	}

	var lowers []string
	if spec.LowerDir != "" {
		lowers = []string{spec.LowerDir}
	} else if spec.Package != "" {
		db, err := pkg.New(s.PkgDir)
		if err != nil {
			return nil, err
		}
		pkgLower, err := db.Path(spec.Package)
		if err != nil {
			return nil, err
		}
		lowers = []string{pkgLower}
	} else if spec.RootFS == "" && spec.Self != nil && spec.Self.Parent() != nil {
		if parentLowers := s.getLayers(spec.Self.Parent().Path()); len(parentLowers) > 0 {
			lowers = parentLowers
		}
	}

	var pkgLowerFlag, overlayBase, extraWorkDir string
	if len(lowers) > 0 {
		var upper string
		_ = os.MkdirAll(s.RunDir, 0755)
		overlayBase, upper, _, _ = OverlayPaths(s.RunDir, spec.CgroupPath)
		if spec.UpperDir != "" {
			upper = spec.UpperDir
			if !sameMount(spec.UpperDir, s.RunDir) {
				wd, werr := os.MkdirTemp(filepath.Dir(spec.UpperDir), ".planb-work-")
				if werr != nil {
					return nil, fmt.Errorf("runtime: same-mount overlay workdir: %w", werr)
				}
				extraWorkDir = wd
			}
		}
		pkgLowerFlag = FormatLowerDirs(lowers)
		s.setLayers(spec.CgroupPath, StackLowerDirs(upper, lowers))
	} else if spec.RootFS != "" {
		s.setLayers(spec.CgroupPath, []string{spec.RootFS})
	}

	var uniListener net.Listener
	var uniSock string
	if spec.Self != nil && (pkgLowerFlag != "" || spec.RootFS != "") {
		srvDir := filepath.Join(s.RunDir, "srv")
		if err := os.MkdirAll(srvDir, 0755); err != nil {
			s.deleteLayers(spec.CgroupPath)
			CleanupOverlay(extraWorkDir)
			return nil, fmt.Errorf("runtime: mkdir srv: %w", err)
		}
		uniSock = ShortSockPath(s.RunDir, s.sockSeq.Add(1))
		_ = os.Remove(uniSock)
		ln, err := net.Listen("unix", uniSock)
		if err != nil {
			s.deleteLayers(spec.CgroupPath)
			CleanupOverlay(extraWorkDir)
			return nil, fmt.Errorf("runtime: listen /mnt/univ 9p socket: %w", err)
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

	master, slave, err := OpenPTY()
	if err != nil {
		if uniListener != nil {
			_ = uniListener.Close()
		}
		if uniSock != "" {
			_ = os.Remove(uniSock)
		}
		s.deleteLayers(spec.CgroupPath)
		CleanupOverlay(extraWorkDir)
		return nil, err
	}

	cleanupOnFail := func() {
		_ = slave.Close()
		_ = master.Close()
		if uniListener != nil {
			_ = uniListener.Close()
		}
		if uniSock != "" {
			_ = os.Remove(uniSock)
		}
		s.deleteLayers(spec.CgroupPath)
		CleanupOverlay(overlayBase)
		CleanupOverlay(extraWorkDir)
	}

	netMode := spec.NetMode
	if netMode == "" {
		netMode = "host"
	}

	args := []string{"init-child", "--name", spec.Name, "--net", netMode}
	if spec.RootFS != "" {
		args = append(args, "--rootfs", spec.RootFS)
	}
	if pkgLowerFlag != "" {
		args = append(args, "--pkg-lower", pkgLowerFlag, "--overlay-base", overlayBase)
	}
	if spec.UpperDir != "" {
		args = append(args, "--upper", spec.UpperDir)
	}
	if extraWorkDir != "" {
		args = append(args, "--overlay-work", extraWorkDir)
	}
	if spec.WorkDir != "" {
		args = append(args, "--chdir", spec.WorkDir)
	}
	if uniSock != "" {
		args = append(args, "--univ-srv", uniSock)
	}
	if selfBin, err := os.Executable(); err == nil && selfBin != "" {
		if resolved, rerr := filepath.EvalSymlinks(selfBin); rerr == nil {
			selfBin = resolved
		}
		args = append(args, "--self-bin", selfBin)
	}
	args = append(args, "--")
	args = append(args, spec.Command...)

	cmd := exec.Command("/proc/self/exe", args...)
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave

	flags := uintptr(syscall.CLONE_NEWUTS | syscall.CLONE_NEWPID | syscall.CLONE_NEWNS | syscall.CLONE_NEWIPC)
	if netMode != "host" {
		flags |= syscall.CLONE_NEWNET
	}
	attr := &syscall.SysProcAttr{
		Cloneflags: flags,
		Setsid:     true,
		Setctty:    true,
		Ctty:       0,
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
	_ = slave.Close()

	var appliedCgroupRoot string
	if s.CgroupRoot != "" && !s.Rootless {
		err := ensureCgroupV2Mounted(s.CgroupRoot, s.Rootless)
		if err == nil {
			err = AttachCgroup(s.CgroupRoot, spec.CgroupPath, cmd.Process.Pid)
		}
		if err != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
			CleanupCgroup(s.CgroupRoot, spec.CgroupPath)
			_ = master.Close()
			if uniListener != nil {
				_ = uniListener.Close()
			}
			if uniSock != "" {
				_ = os.Remove(uniSock)
			}
			s.deleteLayers(spec.CgroupPath)
			CleanupOverlay(overlayBase)
			CleanupOverlay(extraWorkDir)
			return nil, err
		}
		appliedCgroupRoot = s.CgroupRoot
	}

	cons := universe.NewConsoleStream(master, nil)
	proc := &linuxProcess{
		cmd:          cmd,
		spawner:      s,
		cgroupRoot:   appliedCgroupRoot,
		cgroupPath:   spec.CgroupPath,
		overlayBase:  overlayBase,
		extraWorkDir: extraWorkDir,
		uniListener:  uniListener,
		uniSock:      uniSock,
		cons:         cons,
	}

	// Auto-cleanup Universe resources once its root process exits.
	go func() {
		proc.wait()
		if spec.Self != nil {
			spec.Self.MarkStopped()
		}
		cons.WaitDrained(500 * time.Millisecond)
		if spec.Self != nil {
			_ = spec.Self.Kill()
		}
	}()

	return proc, nil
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
func InitChild(name, rootFS, pkgLower, overlayBase, upperDir, overlayWork, chdir, uniSock, selfBin, netMode string, command []string) error {
	goruntime.LockOSThread()
	if len(command) == 0 {
		return fmt.Errorf("init-child: missing target command")
	}
	if netMode == "" {
		netMode = "host"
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
		if upperDir != "" {
			upper = upperDir
		}
		work := filepath.Join(overlayBase, "work")
		if overlayWork != "" {
			work = overlayWork
		}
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
		if err := injectPlanBBinary(rootFS, selfBin); err != nil {
			return fmt.Errorf("init-child: inject /bin/planb: %w", err)
		}
		if netMode == "host" {
			copyHostDNS(rootFS)
		}
		if uniSock != "" {
			uniDir := filepath.Join(rootFS, "mnt", "univ")
			if err := os.MkdirAll(uniDir, 0755); err != nil {
				return fmt.Errorf("init-child: mkdir /mnt/univ: %w", err)
			}
			if err := syscall.Mount(uniSock, uniDir, "9p", 0, "trans=unix,version=9p2000,uname=planb"); err != nil {
				return fmt.Errorf("init-child: mount /mnt/univ 9p: %w", err)
			}
		}
		if err := pivotInto(rootFS); err != nil {
			return fmt.Errorf("init-child: pivot_root: %w", err)
		}
		if chdir != "" {
			_ = os.Chdir(chdir)
		} else if upperDir != "" || rootFS != "" {
			if info, err := os.Stat("/app"); err == nil && info.IsDir() {
				_ = os.Chdir("/app")
			}
		}
		_ = os.Setenv("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
		if os.Getenv("HOME") == "" {
			_ = os.Setenv("HOME", "/root")
		}
	}
	if term := os.Getenv("TERM"); term == "" || term == "unknown" || term == "dumb" {
		_ = os.Setenv("TERM", "xterm-256color")
	}

	if err := os.MkdirAll("/proc", 0555); err == nil {
		_ = syscall.Mount("proc", "/proc", "proc", 0, "")
	}

	if netMode != "host" {
		if err := bringUpLoopback(); err != nil {
			return fmt.Errorf("init-child: loopback: %w", err)
		}
	}

	binPath, err := exec.LookPath(command[0])
	if err != nil {
		return fmt.Errorf("init-child: lookpath %q: %w", command[0], err)
	}
	env := os.Environ()
	if err := applySandbox(); err != nil {
		return fmt.Errorf("init-child: sandbox: %w", err)
	}
	return syscall.Exec(binPath, command, env)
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

func injectPlanBBinary(rootFS, selfBin string) error {
	if selfBin == "" {
		exe, err := os.Executable()
		if err != nil || exe == "" {
			exe = "/proc/self/exe"
		}
		selfBin = exe
	}
	binDir := filepath.Join(rootFS, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		return fmt.Errorf("mkdir %s: %w", binDir, err)
	}
	dst := filepath.Join(binDir, "planb")
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY, 0755)
	if err != nil {
		return fmt.Errorf("create mountpoint %s: %w", dst, err)
	}
	_ = f.Close()
	if err := syscall.Mount(selfBin, dst, "", syscall.MS_BIND, ""); err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("bind-mount %s -> %s: %w", selfBin, dst, err)
	}
	_ = syscall.Mount("", dst, "", syscall.MS_BIND|syscall.MS_REMOUNT|syscall.MS_RDONLY, "")
	return nil
}

func copyHostDNS(rootFS string) {
	data, err := os.ReadFile("/etc/resolv.conf")
	if err != nil || len(data) == 0 {
		return
	}
	etcDir := filepath.Join(rootFS, "etc")
	if err := os.MkdirAll(etcDir, 0755); err != nil {
		return
	}
	dst := filepath.Join(etcDir, "resolv.conf")
	if info, err := os.Stat(dst); err == nil && info.Size() > 0 {
		return
	}
	_ = os.WriteFile(dst, data, 0644)
}

func mountMinimalDev(rootFS string) {
	devDir := filepath.Join(rootFS, "dev")
	if err := os.MkdirAll(devDir, 0755); err != nil {
		return
	}
	for _, name := range []string{"null", "zero", "random", "urandom", "tty"} {
		src := filepath.Join("/dev", name)
		dst := filepath.Join(devDir, name)
		_ = os.Remove(dst)
		if f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY, 0666); err == nil {
			_ = f.Close()
			_ = syscall.Mount(src, dst, "", syscall.MS_BIND, "")
		}
	}
	ptsDir := filepath.Join(devDir, "pts")
	if err := os.MkdirAll(ptsDir, 0755); err == nil {
		_ = syscall.Mount("devpts", ptsDir, "devpts", syscall.MS_NOSUID|syscall.MS_NOEXEC, "newinstance,ptmxmode=0666,mode=0620")
	}
	ptmx := filepath.Join(devDir, "ptmx")
	_ = os.Remove(ptmx)
	_ = os.Symlink("pts/ptmx", ptmx)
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
