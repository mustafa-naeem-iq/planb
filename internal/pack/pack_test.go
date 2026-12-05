package pack_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mustafa-naeem-iq/planb/internal/pack"
)

func TestPackInspectAndExtractCached(t *testing.T) {
	tmp := t.TempDir()
	stub := filepath.Join(tmp, "planb-stub")
	if err := os.WriteFile(stub, []byte("FAKE_ELF_STUB_BINARY"), 0755); err != nil {
		t.Fatal(err)
	}

	// Plain binary must report ok=false.
	if _, ok, err := pack.Inspect(stub); err != nil || ok {
		t.Fatalf("Inspect plain stub = (%v, %v), want (false, nil)", ok, err)
	}

	lower := filepath.Join(tmp, "lower")
	upper := filepath.Join(tmp, "upper")
	for _, d := range []string{
		filepath.Join(lower, "etc"),
		filepath.Join(lower, "usr/bin"),
		filepath.Join(lower, "dev"),
		filepath.Join(upper, "etc"),
		filepath.Join(upper, "app"),
		filepath.Join(upper, "bin"),
	} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}

	_ = os.WriteFile(filepath.Join(lower, "etc/conf"), []byte("from-lower"), 0644)
	_ = os.WriteFile(filepath.Join(lower, "usr/bin/tool"), []byte("tool-bin"), 0755)
	_ = os.WriteFile(filepath.Join(lower, "dev/null"), []byte("skip-dev"), 0666)

	_ = os.WriteFile(filepath.Join(upper, "etc/conf"), []byte("from-upper"), 0644)
	_ = os.WriteFile(filepath.Join(upper, "app/main.txt"), []byte("hello-app"), 0644)
	_ = os.WriteFile(filepath.Join(upper, ".planb"), []byte("skip-meta"), 0644)
	_ = os.WriteFile(filepath.Join(upper, "bin/planb"), []byte("skip-planb"), 0755)
	_ = os.Symlink("/usr/bin/tool", filepath.Join(upper, "bin/tool-link"))

	outBin := filepath.Join(tmp, "myapp-bin")
	err := pack.Pack(outBin, stub, lower, upper, pack.Manifest{
		Name:    "myapp",
		Net:     "none",
		WorkDir: "/app",
		Command: []string{"/usr/bin/tool"},
	})
	if err != nil {
		t.Fatalf("Pack failed: %v", err)
	}

	info, ok, err := pack.Inspect(outBin)
	if err != nil || !ok {
		t.Fatalf("Inspect packed = (%v, %v), want (true, nil)", ok, err)
	}
	if info.PayloadOffset != uint64(len("FAKE_ELF_STUB_BINARY")) {
		t.Fatalf("PayloadOffset = %d, want %d", info.PayloadOffset, len("FAKE_ELF_STUB_BINARY"))
	}
	if info.Manifest.Name != "myapp" || info.Manifest.WorkDir != "/app" {
		t.Fatalf("unexpected manifest: %+v", info.Manifest)
	}

	cacheRoot := filepath.Join(tmp, "cache")
	extracted, err := pack.ExtractCached(outBin, info, cacheRoot)
	if err != nil {
		t.Fatalf("ExtractCached cold failed: %v", err)
	}

	// Verify upper precedence over lower.
	if got, err := os.ReadFile(filepath.Join(extracted, "etc/conf")); err != nil || string(got) != "from-upper" {
		t.Fatalf("etc/conf = %q (%v), want 'from-upper'", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(extracted, "app/main.txt")); err != nil || string(got) != "hello-app" {
		t.Fatalf("app/main.txt = %q (%v), want 'hello-app'", string(got), err)
	}
	if link, err := os.Readlink(filepath.Join(extracted, "bin/tool-link")); err != nil || link != "/usr/bin/tool" {
		t.Fatalf("symlink bin/tool-link = %q (%v), want '/usr/bin/tool'", link, err)
	}

	// Verify excluded transient files were not packed.
	for _, excluded := range []string{".planb", "bin/planb", "dev/null"} {
		if _, err := os.Stat(filepath.Join(extracted, excluded)); !os.IsNotExist(err) {
			t.Fatalf("expected %s excluded from packed archive", excluded)
		}
	}

	// Second call must hit cache immediately.
	marker := filepath.Join(extracted, "cache-hit-marker")
	if err := os.WriteFile(marker, []byte("cached"), 0644); err != nil {
		t.Fatal(err)
	}
	extracted2, err := pack.ExtractCached(outBin, info, cacheRoot)
	if err != nil || extracted2 != extracted {
		t.Fatalf("ExtractCached warm = (%q, %v), want %q", extracted2, err, extracted)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected warm cache hit to preserve cache directory: %v", err)
	}
}
