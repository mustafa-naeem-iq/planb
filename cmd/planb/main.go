package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"planb/internal/budget"
	"planb/internal/fs9p"
	"planb/internal/runtime"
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
	case "ls":
		err = cmdLS(os.Args[2:])
	case "cat":
		err = cmdCat(os.Args[2:])
	case "write":
		err = cmdWrite(os.Args[2:])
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
  planb serve [--name root] [--mem 2G] [--cpu 100%] [--sock /tmp/planb.sock] [--dry-run] [--rootless]
  planb ls    [--sock /tmp/planb.sock] <path>
  planb cat   [--sock /tmp/planb.sock] <path>
  planb write [--sock /tmp/planb.sock] <path> <text...>`)
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	name := fs.String("name", "root", "root universe name")
	memStr := fs.String("mem", "2G", "root memory budget (e.g. 512M, 2G)")
	cpuStr := fs.String("cpu", "100%", "root CPU budget (e.g. 30%, 100%, 500m)")
	sock := fs.String("sock", "/tmp/planb.sock", "9P2000 Unix socket path")
	cgroupRoot := fs.String("cgroup-root", "/sys/fs/cgroup/planb", "Linux cgroups v2 root directory")
	dryRun := fs.Bool("dry-run", false, "simulate child processes in memory (for macOS/local testing)")
	rootless := fs.Bool("rootless", false, "enable Linux user namespaces (CLONE_NEWUSER)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	mem, err := budget.ParseMemory(*memStr)
	if err != nil {
		return err
	}
	cpu, err := budget.ParseCPU(*cpuStr)
	if err != nil {
		return err
	}

	var spawner universe.Spawner
	if *dryRun {
		spawner = runtime.NewDryRunSpawner()
	} else {
		spawner, err = runtime.NewLinuxSpawner(*cgroupRoot, *rootless)
		if err != nil {
			return err
		}
	}

	root, err := universe.NewRoot(*name, budget.Budget{MemoryBytes: mem, CPUMilli: cpu}, spawner)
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
		*name, budget.FormatMemory(mem), budget.FormatCPU(cpu), *sock)

	srv := fs9p.NewServer(root)
	err = srv.Serve(ln)
	if err != nil && strings.Contains(err.Error(), "use of closed network connection") {
		return nil
	}
	return err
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

func cmdInitChild(args []string) error {
	fs := flag.NewFlagSet("init-child", flag.ContinueOnError)
	name := fs.String("name", "universe", "child universe hostname")
	rootFS := fs.String("rootfs", "", "optional rootfs directory for pivot_root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return runtime.InitChild(*name, *rootFS, fs.Args())
}
