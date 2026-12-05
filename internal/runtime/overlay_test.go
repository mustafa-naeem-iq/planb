package runtime_test

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/mustafa-naeem-iq/planb/internal/runtime"
)

func TestOverlayPathsAndMountData(t *testing.T) {
	base, upper, work, merged := runtime.OverlayPaths("/var/run/planb", "root/rails/python")
	wantBase := filepath.FromSlash("/var/run/planb/root/rails/python")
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

func TestStackLowerDirsAndFormat(t *testing.T) {
	base := []string{"/store/python"}
	uni1 := runtime.StackLowerDirs("/work/uni1/upper", base)
	want1 := []string{"/work/uni1/upper", "/store/python"}
	if !reflect.DeepEqual(uni1, want1) {
		t.Fatalf("uni1 lowers = %v, want %v", uni1, want1)
	}

	nano := runtime.StackLowerDirs("/work/nano/upper", uni1)
	want2 := []string{"/work/nano/upper", "/work/uni1/upper", "/store/python"}
	if !reflect.DeepEqual(nano, want2) {
		t.Fatalf("nano lowers = %v, want %v", nano, want2)
	}

	if got := runtime.FormatLowerDirs(uni1); got != "/work/uni1/upper:/store/python" {
		t.Fatalf("FormatLowerDirs = %q", got)
	}
}
