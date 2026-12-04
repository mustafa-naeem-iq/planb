package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"planb/internal/alloc"
	"planb/internal/fs9p"
	"planb/internal/runtime"
	"planb/internal/store"
	"planb/internal/universe"
)

func main() {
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
	case "store":
		err = cmdStore(os.Args[2:])
	case "ls":
		err = cmdLS(os.Args[2:])
	case "cat":
		err = cmdCat(os.Args[2:])
	case "write":
		err = cmdWrite(os.Args[2:])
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
  planb serve [--name root] [--mem 2G] [--cpu 100%] [--sock /tmp/planb.sock] [--store /var/lib/planb/store] [--work /var/lib/planb/work] [--dry-run] [--rootless]
  planb pull  [--store /var/lib/planb/store] [--as <name>] [--arch <arm64|amd64>] <image-ref>
  planb store [--store /var/lib/planb/store]
  planb ls    [--sock /tmp/planb.sock] <path>
  planb cat   [--sock /tmp/planb.sock] <path>
  planb write [--sock /tmp/planb.sock] <path> <text...>
  planb enter [--sock /tmp/planb.sock] <universe-path> [cmd...]`)
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	name := fs.String("name", "root", "root universe name")
	memStr := fs.String("mem", "2G", "root memory limit (e.g. 512M, 2G)")
	cpuStr := fs.String("cpu", "100%", "root CPU limit (e.g. 30%, 100%, 500m)")
	sock := fs.String("sock", "/tmp/planb.sock", "9P2000 Unix socket path")
	cgroupRoot := fs.String("cgroup-root", "/sys/fs/cgroup/planb", "Linux cgroups v2 root directory")
	storeDir := fs.String("store", "/var/lib/planb/store", "hermetic package store directory")
	workDir := fs.String("work", "/var/lib/planb/work", "per-universe overlayfs scratch directory")
	dryRun := fs.Bool("dry-run", false, "simulate child processes in memory (for macOS/local testing)")
	rootless := fs.Bool("rootless", false, "enable Linux user namespaces (CLONE_NEWUSER)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	mem, err := alloc.ParseMemory(*memStr)
	if err != nil {
		return err
	}
	cpu, err := alloc.ParseCPU(*cpuStr)
	if err != nil {
		return err
	}

	var spawner universe.Spawner
	if *dryRun {
		spawner = runtime.NewDryRunSpawner()
	} else {
		spawner, err = runtime.NewLinuxSpawner(*cgroupRoot, *storeDir, *workDir, *rootless)
		if err != nil {
			return err
		}
	}

	root, err := universe.NewRoot(*name, alloc.Resources{MemoryBytes: mem, CPUMilli: cpu}, spawner)
	if err != nil {
		return err
	}
	_ = root.RegisterService("9p", "unix://"+*sock)

	_ = os.Remove(*sock)
	ln, err := net.Listen("unix", *sock)
	if err != nil {
		return err
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(*sock)
		_ = root.Kill()
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		_ = ln.Close()
	}()

	fmt.Fprintf(os.Stderr, "planb: serving 9P2000 root universe %q (mem=%s cpu=%s) on %s\n",
		*name, alloc.FormatMemory(mem), alloc.FormatCPU(cpu), *sock)

	srv := fs9p.NewServer(root)
	err = srv.Serve(ln)
	if err != nil && strings.Contains(err.Error(), "use of closed network connection") {
		return nil
	}
	return err
}

func cmdPull(args []string) error {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	storeDir := fs.String("store", "/var/lib/planb/store", "hermetic package store directory")
	pkgName := fs.String("as", "", "package name in store (defaults to image name)")
	arch := fs.String("arch", goruntime.GOARCH, "target Linux architecture (arm64, amd64)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: planb pull [--store dir] [--as name] [--arch arch] <image-ref>")
	}
	ref := fs.Arg(0)
	name := *pkgName
	if name == "" {
		name = store.DefaultPackageName(ref)
	}

	st, err := store.New(*storeDir)
	if err != nil {
		return err
	}
	dest, err := st.TargetPath(name)
	if err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "planb: pulling %s (linux/%s) into %s...\n", ref, *arch, dest)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	client := &http.Client{Timeout: 2 * time.Minute}
	if err := store.PullOCI(ctx, client, ref, *arch, dest); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "planb: installed package %q at %s\n", name, dest)
	return nil
}

func cmdStore(args []string) error {
	fs := flag.NewFlagSet("store", flag.ContinueOnError)
	storeDir := fs.String("store", "/var/lib/planb/store", "hermetic package store directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := store.New(*storeDir)
	if err != nil {
		return err
	}
	pkgs, err := st.List()
	if err != nil {
		return err
	}
	for _, p := range pkgs {
		fmt.Println(p)
	}
	return nil
}

func dialClient(sock string) (*fs9p.Client, error) {
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return nil, err
	}
	return fs9p.NewClient(conn)
}

func cmdLS(args []string) error {
	fs := flag.NewFlagSet("ls", flag.ContinueOnError)
	sock := fs.String("sock", "/tmp/planb.sock", "9P2000 Unix socket path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	target := "/"
	if fs.NArg() > 0 {
		target = fs.Arg(0)
	}
	cli, err := dialClient(*sock)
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
	sock := fs.String("sock", "/tmp/planb.sock", "9P2000 Unix socket path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: planb cat [--sock path] <path>")
	}
	cli, err := dialClient(*sock)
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
	sock := fs.String("sock", "/tmp/planb.sock", "9P2000 Unix socket path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("usage: planb write [--sock path] <path> <text...>")
	}
	cli, err := dialClient(*sock)
	if err != nil {
		return err
	}
	defer cli.Close()

	path := fs.Arg(0)
	payload := strings.Join(fs.Args()[1:], " ") + "\n"
	return cli.WriteFile(path, []byte(payload))
}

func cmdEnter(args []string) error {
	fs := flag.NewFlagSet("enter", flag.ContinueOnError)
	sock := fs.String("sock", "/tmp/planb.sock", "9P2000 Unix socket path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: planb enter [--sock path] <universe-path> [cmd...]")
	}

	target := strings.TrimRight(fs.Arg(0), "/")
	if target == "" {
		target = "/"
	}
	statusPath := target + "/status"
	if target == "/" {
		statusPath = "/status"
	}

	cli, err := dialClient(*sock)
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
	pkgLower := fs.String("pkg-lower", "", "read-only package store rootfs for overlayfs")
	overlayBase := fs.String("overlay-base", "", "per-universe overlayfs scratch directory")
	uniSock := fs.String("universe-sock", "", "scoped 9P2000 Unix socket mounted at /universe")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return runtime.InitChild(*name, *rootFS, *pkgLower, *overlayBase, *uniSock, fs.Args())
}
