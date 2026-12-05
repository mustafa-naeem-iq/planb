package main

import (
	"os"
	"path/filepath"
	"testing"

	"planb/internal/pack"
)

func TestInitAndProjectConfig(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rails-app")
	if err := cmdInit([]string{"--pkg", "alpine", "--net", "host", dir}); err != nil {
		t.Fatalf("cmdInit failed: %v", err)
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
	if err := cmdInit([]string{"--pkg", "alpine", "--net", "none", proj}); err != nil {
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
