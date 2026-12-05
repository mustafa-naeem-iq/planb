package main

import (
	"os"
	"path/filepath"
	"testing"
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
