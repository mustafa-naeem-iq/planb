package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/mustafa-naeem-iq/planb/internal/pack"
)

func TestInitAndProjectConfig(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rails-app")
	if _, err := initProjectDir(dir, "", "alpine", "host"); err != nil {
		t.Fatalf("initProjectDir failed: %v", err)
	}

	if info, err := os.Stat(filepath.Join(dir, "app")); err != nil || !info.IsDir() {
		t.Fatalf("expected %s/app directory to exist, err=%v", dir, err)
	}

	cfg, err := loadProjectConfig(dir)
	if err != nil {
		t.Fatalf("loadProjectConfig failed: %v", err)
	}
	if cfg.Name != "rails-app" || cfg.Pkg != "alpine" || cfg.Net != "host" || cfg.Dir != dir {
		t.Fatalf("unexpected projectConfig: %+v", cfg)
	}

	line := buildSpawnLine(cfg.Name, cfg.Pkg, cfg.Net, cfg.Dir, []string{"/bin/sh"})
	want := "spawn rails-app pkg=alpine upper=" + dir + " net=host cmd=/bin/sh\n"
	if line != want {
		t.Fatalf("buildSpawnLine = %q, want %q", line, want)
	}
}

func TestCmdPackPositionalDirBeforeFlags(t *testing.T) {
	tmp := t.TempDir()
	pkgDir := filepath.Join(tmp, "pkgdb")
	if err := os.MkdirAll(filepath.Join(pkgDir, "alpine/bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "alpine/bin/sh"), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}

	proj := filepath.Join(tmp, "myapp")
	if _, err := initProjectDir(proj, "", "alpine", "none"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "app/run"), []byte("ok\n"), 0755); err != nil {
		t.Fatal(err)
	}

	stub := filepath.Join(tmp, "stub")
	if err := os.WriteFile(stub, []byte("STUB"), 0755); err != nil {
		t.Fatal(err)
	}
	outBin := filepath.Join(tmp, "myapp-packed")

	err := cmdPack([]string{proj, "-o", outBin, "--pkgdir", pkgDir, "--stub", stub, "--", "/app/run", "--flag"})
	if err != nil {
		t.Fatalf("cmdPack failed: %v", err)
	}

	info, ok, err := pack.Inspect(outBin)
	if err != nil || !ok {
		t.Fatalf("pack.Inspect = (%v, %v), want true", ok, err)
	}
	if info.Manifest.Name != "myapp" || info.Manifest.WorkDir != "/app" || info.Manifest.Net != "none" {
		t.Fatalf("unexpected manifest: %+v", info.Manifest)
	}
	if len(info.Manifest.Command) != 2 || info.Manifest.Command[0] != "/app/run" || info.Manifest.Command[1] != "--flag" {
		t.Fatalf("unexpected cmd: %#v", info.Manifest.Command)
	}
}

func TestCmdPackEntrypointSymlink(t *testing.T) {
	tmp := t.TempDir()
	pkgDir := filepath.Join(tmp, "pkgdb")
	if err := os.MkdirAll(filepath.Join(pkgDir, "ubuntu/usr/bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "ubuntu/usr/bin/neofetch"), []byte("#!/bin/sh\necho neo\n"), 0755); err != nil {
		t.Fatal(err)
	}

	proj := filepath.Join(tmp, "myapp2")
	if _, err := initProjectDir(proj, "", "ubuntu", "host"); err != nil {
		t.Fatal(err)
	}
	// Host-dangling symlink pointing inside the Universe's /usr/bin/neofetch
	entryLink := filepath.Join(proj, "app/neofetch")
	if err := os.Symlink("/usr/bin/neofetch", entryLink); err != nil {
		t.Fatal(err)
	}

	stub := filepath.Join(tmp, "stub")
	if err := os.WriteFile(stub, []byte("STUB"), 0755); err != nil {
		t.Fatal(err)
	}
	outBin := filepath.Join(tmp, "neofetch-univ")

	err := cmdPack([]string{entryLink, "-o", outBin, "--pkgdir", pkgDir, "--stub", stub, "--net", "none"})
	if err != nil {
		t.Fatalf("cmdPack entrypoint symlink failed: %v", err)
	}

	info, ok, err := pack.Inspect(outBin)
	if err != nil || !ok {
		t.Fatalf("pack.Inspect = (%v, %v), want true", ok, err)
	}
	if info.Manifest.Name != "myapp2" || info.Manifest.WorkDir != "/app" || info.Manifest.Net != "none" {
		t.Fatalf("unexpected manifest: %+v", info.Manifest)
	}
	if len(info.Manifest.Command) != 1 || info.Manifest.Command[0] != "/app/neofetch" {
		t.Fatalf("Manifest.Command = %#v, want [/app/neofetch]", info.Manifest.Command)
	}
}

func TestResolvePackedTarget(t *testing.T) {
	tmp := t.TempDir()
	plain := filepath.Join(tmp, "plain")
	if err := os.WriteFile(plain, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := resolvePackedTarget(plain); ok {
		t.Fatalf("expected resolvePackedTarget(%q) == false", plain)
	}

	pkgDir := filepath.Join(tmp, "pkgdb")
	if err := os.MkdirAll(filepath.Join(pkgDir, "alpine/bin"), 0755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(pkgDir, "alpine/bin/sh"), []byte("sh"), 0755)
	stub := filepath.Join(tmp, "stub")
	_ = os.WriteFile(stub, []byte("STUB"), 0755)
	packed := filepath.Join(tmp, "mytool")

	if err := cmdPack([]string{"-o", packed, "--pkg", "alpine", "--pkgdir", pkgDir, "--stub", stub, "--name", "mytool"}); err != nil {
		t.Fatal(err)
	}
	gotPath, gotInfo, ok := resolvePackedTarget(packed)
	if !ok || gotPath != packed || gotInfo.Manifest.Name != "mytool" {
		t.Fatalf("resolvePackedTarget(%q) = (%q, %+v, %v)", packed, gotPath, gotInfo.Manifest, ok)
	}
}

func TestCmdPackDefaultUnivExtension(t *testing.T) {
	if got := defaultPackOutput("foo.univ"); got != "./foo.univ" {
		t.Fatalf("defaultPackOutput(\"foo.univ\") = %q, want ./foo.univ", got)
	}

	tmp := t.TempDir()
	pkgDir := filepath.Join(tmp, "pkgdb")
	if err := os.MkdirAll(filepath.Join(pkgDir, "ubuntu/usr/bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "ubuntu/usr/bin/neofetch"), []byte("#!/bin/sh\necho neo\n"), 0755); err != nil {
		t.Fatal(err)
	}

	// Default init (--net omitted -> host) + entrypoint inside myapp2 packs as ./myapp2.univ
	proj := filepath.Join(tmp, "myapp2")
	if _, err := initProjectDir(proj, "", "ubuntu", ""); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadProjectConfig(proj)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Net != "host" {
		t.Fatalf("default init cfg.Net = %q, want host", cfg.Net)
	}
	entryLink := filepath.Join(proj, "app/neofetch")
	if err := os.Symlink("/usr/bin/neofetch", entryLink); err != nil {
		t.Fatal(err)
	}

	stub := filepath.Join(tmp, "stub")
	if err := os.WriteFile(stub, []byte("STUB"), 0755); err != nil {
		t.Fatal(err)
	}

	workDir := filepath.Join(tmp, "out")
	if err := os.MkdirAll(workDir, 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(workDir)

	if err := cmdPack([]string{entryLink, "--pkgdir", pkgDir, "--stub", stub}); err != nil {
		t.Fatalf("cmdPack entrypoint without -o failed: %v", err)
	}
	entryOut := filepath.Join(workDir, "myapp2.univ")
	if info, ok, err := pack.Inspect(entryOut); err != nil || !ok || info.Manifest.Name != "myapp2" || info.Manifest.Net != "host" || len(info.Manifest.Command) != 1 || info.Manifest.Command[0] != "/app/neofetch" {
		t.Fatalf("expected valid myapp2.univ at %s: ok=%v err=%v manifest=%+v", entryOut, ok, err, info.Manifest)
	}

	proj2 := filepath.Join(tmp, "myapp")
	if _, err := initProjectDir(proj2, "", "ubuntu", ""); err != nil {
		t.Fatal(err)
	}
	if err := cmdPack([]string{proj2, "--pkgdir", pkgDir, "--stub", stub}); err != nil {
		t.Fatalf("cmdPack project dir without -o failed: %v", err)
	}
	projOut := filepath.Join(workDir, "myapp.univ")
	if info, ok, err := pack.Inspect(projOut); err != nil || !ok || info.Manifest.Name != "myapp" || info.Manifest.Net != "host" || len(info.Manifest.Command) != 1 || info.Manifest.Command[0] != "/bin/sh" {
		t.Fatalf("expected valid myapp.univ at %s: ok=%v err=%v manifest=%+v", projOut, ok, err, info.Manifest)
	}
}

func TestShouldAutoInitDirAndInitGuard(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)

	if !shouldAutoInitDir(".", false) {
		t.Fatalf("expected shouldAutoInitDir(\".\", false) == true")
	}
	if !shouldAutoInitDir(tmp, false) {
		t.Fatalf("expected shouldAutoInitDir(existingDir, false) == true")
	}
	if !shouldAutoInitDir("./newapp", false) || !shouldAutoInitDir("../sibling", false) {
		t.Fatalf("expected relative new dir paths to auto-init")
	}
	if shouldAutoInitDir("uni1", false) {
		t.Fatalf("expected non-existent bare name uni1 not to auto-init under open")
	}
	if !shouldAutoInitDir("uni1", true) {
		t.Fatalf("expected non-existent bare name uni1 to auto-init under explicit init alias")
	}
	if shouldAutoInitDir("/sub/uni1", false) || shouldAutoInitDir("/sub/uni1", true) {
		t.Fatalf("expected 9P /sub path not to auto-init")
	}

	if _, err := initProjectDir("/", "", "alpine", "host"); err == nil {
		t.Fatalf("expected initProjectDir(\"/\", ...) to refuse root")
	}

	openFlags := map[string]bool{"srv": true, "pkg": true, "net": true, "upper": true, "name": true}
	head, tail := splitFlagsAndTail([]string{".", "--pkg", "ubuntu", "--", "ls", "-la"}, openFlags)
	if !reflect.DeepEqual(head, []string{"--pkg", "ubuntu", "."}) || !reflect.DeepEqual(tail, []string{"ls", "-la"}) {
		t.Fatalf("splitFlagsAndTail = (%#v, %#v)", head, tail)
	}
}
