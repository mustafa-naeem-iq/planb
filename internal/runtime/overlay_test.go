package runtime_test

import (
	"path/filepath"
	"testing"

	"planb/internal/runtime"
)

func TestOverlayPathsAndMountData(t *testing.T) {
	base, upper, work, merged := runtime.OverlayPaths("/var/lib/planb/work", "root/rails/python")
	wantBase := filepath.FromSlash("/var/lib/planb/work/root/rails/python")
	if base != wantBase {
		t.Fatalf("base = %q, want %q", base, wantBase)
	}
	if upper != filepath.Join(wantBase, "upper") {
		t.Fatalf("upper = %q", upper)
	}
	if work != filepath.Join(wantBase, "work") {
		t.Fatalf("work = %q", work)
	}
	if merged != filepath.Join(wantBase, "merged") {
		t.Fatalf("merged = %q", merged)
	}

	gotData := runtime.OverlayMountData("/store/python", upper, work)
	wantData := "lowerdir=/store/python,upperdir=" + upper + ",workdir=" + work
	if gotData != wantData {
		t.Fatalf("OverlayMountData = %q, want %q", gotData, wantData)
	}
}
