package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"github.com/mustafa-naeem-iq/planb/internal/fs9p"
	"github.com/mustafa-naeem-iq/planb/internal/pack"
	"github.com/mustafa-naeem-iq/planb/internal/pkg"
	"github.com/mustafa-naeem-iq/planb/internal/runtime"
	"github.com/mustafa-naeem-iq/planb/internal/universe"
)

const (
	defaultSrvPath  = "/srv/planb"
	defaultPkgDir   = "/var/db/planb/pkg"
	defaultCacheDir = "/var/db/planb/cache"
	defaultRunDir   = "/var/run/planb"
	defaultUniMnt   = "/mnt/univ"
)

func main() {
	if (len(os.Args) < 2 || os.Args[1] != "init-child") && filepath.Base(os.Args[0]) != "planb" {
		if exe, err := os.Executable(); err == nil {
			if info, ok, ierr := pack.Inspect(exe); ierr != nil {
				fmt.Fprintf(os.Stderr, "planb: %v\n", ierr)
				os.Exit(1)
			} else if ok {
				if rerr := runPackedBinary(exe, info, os.Args[1:]); rerr != nil {
					fmt.Fprintf(os.Stderr, "%s: %v\n", filepath.Base(os.Args[0]), rerr)
					os.Exit(1)
				}
				return
			}
		}
	}

	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "serve":
		err = cmdServe(os.Args[2:])
	case "pull":
		err = cmdPull(os.Args[2:])
	case "pkg":
		err = cmdPkg(os.Args[2:])
	case "ls":
		err = cmdLS(os.Args[2:])
	case "cat":
		err = cmdCat(os.Args[2:])
	case "write":
		err = cmdWrite(os.Args[2:])
	case "open":
		err = cmdOpen(os.Args[2:])
	case "init":
		err = cmdInit(os.Args[2:])
	case "pack":
		err = cmdPack(os.Args[2:])
	case "enter":
		err = cmdEnter(os.Args[2:])
	case "init-child":
		err = cmdInitChild(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "planb: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `PlanB — Recursive Plan 9 / 9P2000 Universe Runtime

Usage:
  planb serve [--name root] [--srv /srv/planb] [--pkgdir /var/db/planb/pkg] [--run /var/run/planb] [--dry-run] [--rootless]
  planb pull  [--pkgdir /var/db/planb/pkg] [--as <name>] [--arch <arm64|amd64>] <image-ref>
  planb pkg   [--pkgdir /var/db/planb/pkg]
  planb init  [--pkg alpine] [--pkgdir /var/db/planb/pkg] [--net host|none] [--name <name>] [dir]
  planb pack  [-o <out>] [--pkg <name>] [--pkgdir /var/db/planb/pkg] [--net host|none] [--stub <bin>] [--name <name>] <dir-or-entrypoint> [-- cmd-or-args...]
  planb ls    [--srv /srv/planb] <path>
  planb cat   [--srv /srv/planb] <path>
  planb write [--srv /srv/planb] <path> <text...>
  planb open  [--srv /srv/planb] [--pkg <name>] [--net none|host] [--upper <dir>] <universe-or-dir-or-bin> [-- cmd...]
  planb enter [--srv /srv/planb] <universe-path> [cmd...]`)
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	name := fs.String("name", "root", "root universe name")
	srvPath := fs.String("srv", defaultSrvPath, "9P2000 Unix service path")
	cgroupRoot := fs.String("cgroup-root", "/sys/fs/cgroup/planb", "Linux cgroups v2 root directory")
	pkgDir := fs.String("pkgdir", defaultPkgDir, "hermetic package database directory")
	runDir := fs.String("run", defaultRunDir, "per-universe ephemeral runtime directory")
	dryRun := fs.Bool("dry-run", false, "simulate child processes in memory (for macOS/local testing)")
	rootless := fs.Bool("rootless", false, "enable Linux user namespaces (CLONE_NEWUSER)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	var spawner universe.Spawner
	var err error
	if *dryRun {
		spawner = runtime.NewDryRunSpawner()
	} else {
		spawner, err = runtime.NewLinuxSpawner(*cgroupRoot, *pkgDir, *runDir, *rootless)
		if err != nil {
			return err
		}
	}

	root, err := universe.NewRoot(*name, spawner)
	if err != nil {
		return err
	}
	_ = root.RegisterService("9p", "unix://"+*srvPath)

	if err := os.MkdirAll(filepath.Dir(*srvPath), 0755); err != nil {
		return err
	}
	_ = os.Remove(*srvPath)
	ln, err := net.Listen("unix", *srvPath)
	if err != nil {
		return err
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(*srvPath)
		_ = root.Kill()
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		_ = ln.Close()
	}()

	fmt.Fprintf(os.Stderr, "planb: serving 9P2000 root universe %q on %s\n", *name, *srvPath)

	srv := fs9p.NewServer(root)
	err = srv.Serve(ln)
	if err != nil && strings.Contains(err.Error(), "use of closed network connection") {
		return nil
	}
	return err
}

func cmdPull(args []string) error {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	pkgDir := fs.String("pkgdir", defaultPkgDir, "hermetic package database directory")
	pkgName := fs.String("as", "", "package name in database (defaults to image name)")
	arch := fs.String("arch", goruntime.GOARCH, "target Linux architecture (arm64, amd64)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: planb pull [--pkgdir dir] [--as name] [--arch arch] <image-ref>")
	}
	ref := fs.Arg(0)
	name := *pkgName
	if name == "" {
		name = pkg.DefaultPackageName(ref)
	}

	db, err := pkg.New(*pkgDir)
	if err != nil {
		return err
	}
	dest, err := db.TargetPath(name)
	if err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "planb: pulling %s (linux/%s) into %s...\n", ref, *arch, dest)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	client := &http.Client{Timeout: 2*time.Minute}
	if err := pkg.PullOCI(ctx, client, ref, *arch, dest); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "planb: installed package %q at %s\n", name, dest)
	return nil
}

func cmdPkg(args []string) error {
	fs := flag.NewFlagSet("pkg", flag.ContinueOnError)
	pkgDir := fs.String("pkgdir", defaultPkgDir, "hermetic package database directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	db, err := pkg.New(*pkgDir)
	if err != nil {
		return err
	}
	pkgs, err := db.List()
	if err != nil {
		return err
	}
	for _, p := range pkgs {
		fmt.Println(p)
	}
	return nil
}

func dialClient(srvPath string) (*fs9p.Client, error) {
	conn, err := net.Dial("unix", srvPath)
	if err != nil {
		return nil, err
	}
	return fs9p.NewClient(conn)
}

func inUniverse() bool {
	_, err := os.Stat(filepath.Join(defaultUniMnt, "ctl"))
	return err == nil
}

func flagProvided(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

func universeLocalPath(p string) string {
	clean := strings.TrimLeft(p, "/")
	if clean == "" {
		return defaultUniMnt
	}
	return filepath.Join(defaultUniMnt, filepath.FromSlash(clean))
}

func cmdLS(args []string) error {
	fs := flag.NewFlagSet("ls", flag.ContinueOnError)
	srvPath := fs.String("srv", defaultSrvPath, "9P2000 Unix service path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	target := "/"
	if fs.NArg() > 0 {
		target = fs.Arg(0)
	}
	if !flagProvided(fs, "srv") && inUniverse() {
		entries, err := os.ReadDir(universeLocalPath(target))
		if err != nil {
			return err
		}
		for _, e := range entries {
			kind := "-"
			if e.IsDir() {
				kind = "d"
			}
			var size int64
			if info, ierr := e.Info(); ierr == nil {
				size = info.Size()
			}
			fmt.Printf("%s %8d %s\n", kind, size, e.Name())
		}
		return nil
	}

	cli, err := dialClient(*srvPath)
	if err != nil {
		return err
	}
	defer cli.Close()

	entries, err := cli.List(target)
	if err != nil {
		return err
	}
	for _, st := range entries {
		kind := "-"
		if st.Mode&fs9p.DMDIR != 0 {
			kind = "d"
		}
		fmt.Printf("%s %8d %s\n", kind, st.Length, st.Name)
	}
	return nil
}

func cmdCat(args []string) error {
	fs := flag.NewFlagSet("cat", flag.ContinueOnError)
	srvPath := fs.String("srv", defaultSrvPath, "9P2000 Unix service path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: planb cat [--srv path] <path>")
	}
	if !flagProvided(fs, "srv") && inUniverse() {
		data, err := os.ReadFile(universeLocalPath(fs.Arg(0)))
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(data)
		return err
	}

	cli, err := dialClient(*srvPath)
	if err != nil {
		return err
	}
	defer cli.Close()

	data, err := cli.ReadFile(fs.Arg(0))
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(data)
	return err
}

func cmdWrite(args []string) error {
	fs := flag.NewFlagSet("write", flag.ContinueOnError)
	srvPath := fs.String("srv", defaultSrvPath, "9P2000 Unix service path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("usage: planb write [--srv path] <path> <text...>")
	}
	payload := strings.Join(fs.Args()[1:], " ") + "\n"
	if !flagProvided(fs, "srv") && inUniverse() {
		return os.WriteFile(universeLocalPath(fs.Arg(0)), []byte(payload), 0666)
	}

	cli, err := dialClient(*srvPath)
	if err != nil {
		return err
	}
	defer cli.Close()

	return cli.WriteFile(fs.Arg(0), []byte(payload))
}

func quoteCtlArg(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n\r'\"\\") {
		return s
	}
	escaped := strings.ReplaceAll(s, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

func resolveOpenCommand(name string, extra []string) []string {
	if len(extra) > 0 && extra[0] == "--" {
		extra = extra[1:]
	}
	if len(extra) > 0 {
		return extra
	}
	if _, err := exec.LookPath(name); err == nil {
		return []string{name}
	}
	return []string{"/bin/sh"}
}

type projectConfig struct {
	Name string
	Pkg  string
	Net  string
	Mode string
	Dir  string
}

func writeProjectConfig(dir, name, pkgName, netMode, mode string) error {
	if err := os.MkdirAll(filepath.Join(dir, "app"), 0755); err != nil {
		return err
	}
	content := fmt.Sprintf("name=%s\npkg=%s\nnet=%s\n", name, pkgName, netMode)
	if mode != "" {
		content += fmt.Sprintf("mode=%s\n", mode)
	}
	return os.WriteFile(filepath.Join(dir, ".planb"), []byte(content), 0644)
}

func loadProjectConfig(dir string) (projectConfig, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return projectConfig{}, err
	}
	data, err := os.ReadFile(filepath.Join(absDir, ".planb"))
	if err != nil {
		return projectConfig{}, err
	}
	cfg := projectConfig{
		Name: filepath.Base(absDir),
		Pkg:  "alpine",
		Net:  "host",
		Dir:  absDir,
	}
	for _, line := range strings.Split(string(data), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || v == "" {
			continue
		}
		switch k {
		case "name":
			cfg.Name = v
		case "pkg":
			cfg.Pkg = v
		case "net":
			cfg.Net = v
		case "mode":
			cfg.Mode = v
		}
	}
	return cfg, nil
}

func cmdInit(args []string) error {
	parseArgs, _ := splitPackArgs(args)
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	pkgName := fs.String("pkg", "alpine", "base package name from database")
	pkgDir := fs.String("pkgdir", defaultPkgDir, "hermetic package database directory")
	netMode := fs.String("net", "host", "default network mode (host or none)")
	name := fs.String("name", "", "universe name (defaults to directory basename)")
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}
	if *netMode != "none" && *netMode != "host" {
		return fmt.Errorf("invalid --net %q (want host or none)", *netMode)
	}
	if *pkgName == "" {
		return fmt.Errorf("--pkg must not be empty")
	}
	dir := "."
	if fs.NArg() > 0 {
		dir = fs.Arg(0)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if absDir == "/" {
		return fmt.Errorf("refusing to initialize filesystem root %q", absDir)
	}
	uniName := *name
	if uniName == "" {
		uniName = filepath.Base(absDir)
	}

	db, err := pkg.New(*pkgDir)
	if err != nil {
		return err
	}
	srcRoot, err := db.Path(*pkgName)
	if err != nil {
		return err
	}
	if err := pkg.CopyRootFS(srcRoot, absDir); err != nil {
		return err
	}
	if err := writeProjectConfig(absDir, uniName, *pkgName, *netMode, "full"); err != nil {
		return err
	}
	fmt.Printf("planb: initialized universe root %s (name=%s pkg=%s net=%s mode=full app=%s)\n",
		absDir, uniName, *pkgName, *netMode, filepath.Join(absDir, "app"))
	return nil
}

func buildSpawnLine(name, pkg, rootFS, netMode, upperDir string, command []string) string {
	parts := []string{"spawn", name}
	if pkg != "" {
		parts = append(parts, "pkg="+pkg)
	}
	if rootFS != "" {
		parts = append(parts, "rootfs="+quoteCtlArg(rootFS))
	}
	if upperDir != "" {
		parts = append(parts, "upper="+quoteCtlArg(upperDir))
	}
	if netMode != "" {
		parts = append(parts, "net="+netMode)
	}
	quoted := make([]string, len(command))
	for i, c := range command {
		quoted[i] = quoteCtlArg(c)
	}
	parts = append(parts, "cmd="+quoted[0])
	parts = append(parts, quoted[1:]...)
	return strings.Join(parts, " ") + "\n"
}

func streamConsole(r io.Reader, w io.Writer) error {
	restore, err := runtime.MakeRaw(os.Stdin.Fd())
	if err == nil {
		defer restore()
	}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rerr := os.Stdin.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	// Use explicit Read/Write instead of io.Copy(os.Stdout, r) so Go on Linux does not
	// invoke splice/copy_file_range against a 0-length v9fs stream file (/mnt/univ/*/cons).
	buf := make([]byte, 4096)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if _, werr := os.Stdout.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				return nil
			}
			return rerr
		}
	}
}

func defaultOpenPkg(pkgFlag string, pkgExplicit, insideUniv, isProject bool, parentCtl string) string {
	if pkgFlag == "" && !pkgExplicit && !insideUniv && !isProject && parentCtl == "/ctl" {
		return "alpine"
	}
	return pkgFlag
}

func waitNeedSpawn(readStatus func() ([]byte, error)) bool {
	for i := 0; i < 50; i++ {
		data, err := readStatus()
		if err != nil {
			return true
		}
		if strings.Contains(string(data), "state=running") {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

func cmdOpen(args []string) error {
	fs := flag.NewFlagSet("open", flag.ContinueOnError)
	srvPath := fs.String("srv", defaultSrvPath, "9P2000 Unix service path")
	pkgName := fs.String("pkg", "", "optional package name for new universe")
	netMode := fs.String("net", "host", "network mode: host (default) or none (air-gapped CLONE_NEWNET)")
	upperDir := fs.String("upper", "", "persistent overlayfs upperdir (universe filesystem root)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	var rawTarget, rootFS string
	var extra []string
	var isProjectOpen bool

	if fs.NArg() == 0 {
		if !inUniverse() {
			if _, err := os.Stat(".planb"); err == nil {
				rawTarget = "."
			}
		}
		if rawTarget == "" {
			return fmt.Errorf("usage: planb open [--srv path] [--pkg name] [--net none|host] [--upper dir] <universe-or-dir-or-bin> [-- cmd...]")
		}
	} else {
		rawTarget = fs.Arg(0)
		extra = fs.Args()[1:]
	}

	if !inUniverse() {
		if cfg, err := loadProjectConfig(rawTarget); err == nil {
			rawTarget = cfg.Name
			isProjectOpen = true
			if !flagProvided(fs, "net") {
				*netMode = cfg.Net
			}
			if cfg.Mode == "full" && !flagProvided(fs, "pkg") && !flagProvided(fs, "upper") {
				rootFS = cfg.Dir
			} else {
				if !flagProvided(fs, "pkg") {
					*pkgName = cfg.Pkg
				}
				if !flagProvided(fs, "upper") {
					*upperDir = cfg.Dir
				}
			}
		} else if binPath, info, ok := resolvePackedTarget(rawTarget); ok {
			if flagProvided(fs, "net") {
				if *netMode != "none" && *netMode != "host" {
					return fmt.Errorf("invalid --net %q (want none or host)", *netMode)
				}
				info.Manifest.Net = *netMode
			}
			cmd := extra
			if len(cmd) > 0 && cmd[0] == "--" {
				cmd = cmd[1:]
			}
			if len(cmd) == 0 {
				cmd = []string{"/bin/sh"}
			}
			return runPackedCommand(binPath, info, cmd)
		}
	}

	if *netMode != "none" && *netMode != "host" {
		return fmt.Errorf("invalid --net %q (want none or host)", *netMode)
	}
	if *upperDir != "" {
		absUpper, err := filepath.Abs(*upperDir)
		if err != nil {
			return err
		}
		*upperDir = absUpper
	}

	rawTarget = strings.TrimRight(rawTarget, "/")
	if rawTarget == "" {
		return fmt.Errorf("invalid target %q", rawTarget)
	}

	target := rawTarget
	if !strings.HasPrefix(target, "/") {
		target = "/sub/" + target
	}
	idx := strings.LastIndex(target, "/")
	shortName := target[idx+1:]
	parentCtl := "/ctl"
	if idx > 0 {
		prefix := strings.TrimSuffix(target[:idx], "/sub")
		if prefix != "" {
			parentCtl = prefix + "/ctl"
		}
	}
	*pkgName = defaultOpenPkg(*pkgName, flagProvided(fs, "pkg"), inUniverse(), isProjectOpen, parentCtl)

	openCmd := func() []string {
		if isProjectOpen {
			cleaned := extra
			if len(cleaned) > 0 && cleaned[0] == "--" {
				cleaned = cleaned[1:]
			}
			if len(cleaned) > 0 {
				return cleaned
			}
			return []string{"/bin/sh"}
		}
		return resolveOpenCommand(shortName, extra)
	}

	// Inside a Universe: interact directly via mounted /mnt/univ 9P tree!
	if !flagProvided(fs, "srv") && inUniverse() {
		localDir := universeLocalPath(target)
		statusPath := filepath.Join(localDir, "status")
		if waitNeedSpawn(func() ([]byte, error) { return os.ReadFile(statusPath) }) {
			cmd := openCmd()
			line := buildSpawnLine(shortName, *pkgName, rootFS, *netMode, *upperDir, cmd)
			if err := os.WriteFile(universeLocalPath(parentCtl), []byte(line), 0666); err != nil {
				return err
			}
		}

		consPath := filepath.Join(localDir, "cons")
		for i := 0; i < 20; i++ {
			if _, err := os.Stat(consPath); err == nil {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}

		rFile, err := os.OpenFile(consPath, os.O_RDONLY, 0)
		if err != nil {
			return err
		}
		defer rFile.Close()

		wFile, err := os.OpenFile(consPath, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		defer wFile.Close()

		return streamConsole(rFile, wFile)
	}

	// Host OS1 mode: talk over 9P2000 Unix socket.
	ctrlCli, err := dialClient(*srvPath)
	if err != nil {
		return err
	}
	if waitNeedSpawn(func() ([]byte, error) { return ctrlCli.ReadFile(target + "/status") }) {
		cmd := openCmd()
		line := buildSpawnLine(shortName, *pkgName, rootFS, *netMode, *upperDir, cmd)
		if werr := ctrlCli.WriteFile(parentCtl, []byte(line)); werr != nil {
			_ = ctrlCli.Close()
			return werr
		}
	}
	_ = ctrlCli.Close()

	rCli, err := dialClient(*srvPath)
	if err != nil {
		return err
	}
	defer rCli.Close()

	wCli, err := dialClient(*srvPath)
	if err != nil {
		return err
	}
	defer wCli.Close()

	streamR, err := rCli.OpenStream(target+"/cons", fs9p.OREAD)
	if err != nil {
		return err
	}
	defer streamR.Close()

	streamW, err := wCli.OpenStream(target+"/cons", fs9p.OWRITE)
	if err != nil {
		return err
	}
	defer streamW.Close()

	return streamConsole(streamR, streamW)
}

func cmdEnter(args []string) error {
	fs := flag.NewFlagSet("enter", flag.ContinueOnError)
	srvPath := fs.String("srv", defaultSrvPath, "9P2000 Unix service path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: planb enter [--srv path] <universe-path> [cmd...]")
	}

	target := strings.TrimRight(fs.Arg(0), "/")
	if target == "" {
		target = "/"
	}
	statusPath := target + "/status"
	if target == "/" {
		statusPath = "/status"
	}

	cli, err := dialClient(*srvPath)
	if err != nil {
		return err
	}
	statusData, err := cli.ReadFile(statusPath)
	_ = cli.Close()
	if err != nil {
		return err
	}

	pid, err := universe.ParseStatusPID(string(statusData))
	if err != nil {
		return err
	}

	cmdArgs := fs.Args()[1:]
	if len(cmdArgs) > 0 && cmdArgs[0] == "--" {
		cmdArgs = cmdArgs[1:]
	}
	return runtime.Enter(pid, cmdArgs)
}

func cmdInitChild(args []string) error {
	fs := flag.NewFlagSet("init-child", flag.ContinueOnError)
	name := fs.String("name", "universe", "child universe hostname")
	rootFS := fs.String("rootfs", "", "optional rootfs directory for pivot_root")
	pkgLower := fs.String("pkg-lower", "", "read-only package database rootfs for overlayfs")
	overlayBase := fs.String("overlay-base", "", "per-universe overlayfs scratch directory")
	upperDir := fs.String("upper", "", "persistent overlayfs upperdir")
	overlayWork := fs.String("overlay-work", "", "optional same-mount overlayfs workdir")
	chdir := fs.String("chdir", "", "optional working directory inside child universe")
	uniSock := fs.String("univ-srv", "", "scoped 9P2000 Unix socket mounted at /mnt/univ")
	selfBin := fs.String("self-bin", "", "host planb binary path to bind-mount at /bin/planb")
	netMode := fs.String("net", "host", "network namespace mode (host or none)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return runtime.InitChild(*name, *rootFS, *pkgLower, *overlayBase, *upperDir, *overlayWork, *chdir, *uniSock, *selfBin, *netMode, fs.Args())
}

func splitPackArgs(args []string) ([]string, []string) {
	rawHead := args
	var cmdTail []string
	for i, a := range args {
		if a == "--" {
			rawHead = args[:i]
			cmdTail = args[i+1:]
			break
		}
	}
	var flagArgs, posArgs []string
	for i := 0; i < len(rawHead); i++ {
		a := rawHead[i]
		if strings.HasPrefix(a, "-") && a != "-" {
			flagArgs = append(flagArgs, a)
			if !strings.Contains(a, "=") && i+1 < len(rawHead) {
				i++
				flagArgs = append(flagArgs, rawHead[i])
			}
			continue
		}
		posArgs = append(posArgs, a)
	}
	return append(flagArgs, posArgs...), cmdTail
}

func findProjectRoot(startDir string) (projectConfig, bool) {
	cur := filepath.Clean(startDir)
	for {
		if cfg, err := loadProjectConfig(cur); err == nil {
			return cfg, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return projectConfig{}, false
		}
		cur = parent
	}
}

func defaultPackOutput(base string) string {
	if !strings.HasSuffix(base, ".univ") {
		base += ".univ"
	}
	return "./" + base
}

func cmdPack(args []string) error {
	parseArgs, cmdTail := splitPackArgs(args)

	fs := flag.NewFlagSet("pack", flag.ContinueOnError)
	outPath := fs.String("o", "", "output packed binary path")
	pkgName := fs.String("pkg", "", "base package name from database")
	pkgDir := fs.String("pkgdir", defaultPkgDir, "hermetic package database directory")
	netMode := fs.String("net", "host", "default network mode for packed binary (host or none)")
	stubPath := fs.String("stub", "", "planb stub binary path (defaults to current executable)")
	name := fs.String("name", "", "packed universe name")
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}

	var upperDir, workDir, inferredCmd string
	if fs.NArg() > 0 {
		targetArg := fs.Arg(0)
		absArg, err := filepath.Abs(targetArg)
		if err != nil {
			return err
		}
		linfo, lerr := os.Lstat(absArg)
		if lerr != nil {
			return lerr
		}
		applyCfg := func(cfg projectConfig) {
			upperDir = cfg.Dir
			if !flagProvided(fs, "name") {
				*name = cfg.Name
			}
			if !flagProvided(fs, "pkg") && cfg.Mode != "full" {
				*pkgName = cfg.Pkg
			}
			if !flagProvided(fs, "net") {
				*netMode = cfg.Net
			}
		}

		if !linfo.IsDir() {
			cfg, ok := findProjectRoot(filepath.Dir(absArg))
			if !ok {
				return fmt.Errorf("no .planb project root found above %s", absArg)
			}
			rel, rerr := filepath.Rel(cfg.Dir, absArg)
			if rerr != nil {
				return rerr
			}
			inferredCmd = "/" + filepath.ToSlash(rel)
			applyCfg(cfg)
		} else if cfg, err := loadProjectConfig(absArg); err == nil {
			applyCfg(cfg)
		} else {
			upperDir = absArg
			if !flagProvided(fs, "name") {
				*name = filepath.Base(absArg)
			}
		}

		if info, err := os.Stat(filepath.Join(upperDir, "app")); err == nil && info.IsDir() {
			workDir = "/app"
		}
	}

	if *name == "" {
		*name = *pkgName
	}
	if *name == "" {
		return fmt.Errorf("usage: planb pack [-o out] [--pkg name] [--net none|host] <dir-or-entrypoint> [-- cmd-or-args...]")
	}
	if *netMode != "none" && *netMode != "host" {
		return fmt.Errorf("invalid --net %q (want none or host)", *netMode)
	}

	var lowerDir string
	if *pkgName != "" {
		db, err := pkg.New(*pkgDir)
		if err != nil {
			return err
		}
		lowerDir, err = db.Path(*pkgName)
		if err != nil {
			return err
		}
	}
	if lowerDir == "" && upperDir == "" {
		return fmt.Errorf("pack requires a project directory or --pkg")
	}

	stub := *stubPath
	if stub == "" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
			exe = resolved
		}
		stub = exe
	}

	out := *outPath
	if out == "" {
		out = defaultPackOutput(*name)
	}
	var cmd []string
	if inferredCmd != "" {
		cmd = append([]string{inferredCmd}, cmdTail...)
	} else if len(cmdTail) > 0 {
		cmd = cmdTail
	} else {
		cmd = []string{"/bin/sh"}
	}

	err := pack.Pack(out, stub, lowerDir, upperDir, pack.Manifest{
		Name:    *name,
		Net:     *netMode,
		WorkDir: workDir,
		Command: cmd,
	})
	if err != nil {
		return err
	}

	info, _, ierr := pack.Inspect(out)
	st, _ := os.Stat(out)
	var size int64
	if st != nil {
		size = st.Size()
	}
	shortHash := ""
	if ierr == nil && len(info.Manifest.SHA256) >= 12 {
		shortHash = info.Manifest.SHA256[:12]
	}
	fmt.Printf("packed %s (%s, sha256=%s, cmd=%s)\n",
		out, universe.FormatBytes(uint64(size)), shortHash, strings.Join(cmd, " "))
	return nil
}

func resolvePackedTarget(raw string) (string, pack.BundleInfo, bool) {
	if raw == "" {
		return "", pack.BundleInfo{}, false
	}
	if abs, err := filepath.Abs(raw); err == nil {
		if info, ok, ierr := pack.Inspect(abs); ierr == nil && ok {
			return abs, info, true
		}
	}
	if !strings.Contains(raw, "/") {
		if found, err := exec.LookPath(raw); err == nil {
			if info, ok, ierr := pack.Inspect(found); ierr == nil && ok {
				return found, info, true
			}
		}
	}
	return "", pack.BundleInfo{}, false
}

func runPackedBinary(exe string, info pack.BundleInfo, extraArgs []string) error {
	cmd := append([]string(nil), info.Manifest.Command...)
	if os.Getenv("PLANB_SHELL") == "1" {
		cmd = []string{"/bin/sh"}
	} else {
		cmd = append(cmd, extraArgs...)
	}
	return runPackedCommand(exe, info, cmd)
}

func runPackedCommand(binPath string, info pack.BundleInfo, cmd []string) error {
	cacheDir, err := pack.ExtractCached(binPath, info, defaultCacheDir)
	if err != nil {
		return err
	}

	if len(cmd) == 0 {
		cmd = []string{"/bin/sh"}
	}

	spawner, err := runtime.NewLinuxSpawner("", defaultPkgDir, defaultRunDir, false)
	if err != nil {
		return err
	}
	root, err := universe.NewRoot("root", spawner)
	if err != nil {
		return err
	}
	defer func() { _ = root.Kill() }()

	child, err := root.SpawnChild(universe.Spec{
		Name:     info.Manifest.Name,
		LowerDir: cacheDir,
		NetMode:  info.Manifest.Net,
		WorkDir:  info.Manifest.WorkDir,
		Command:  cmd,
	})
	if err != nil {
		return err
	}

	cons := child.Console()
	if cons == nil {
		return nil
	}
	return streamConsole(cons, cons)
}
