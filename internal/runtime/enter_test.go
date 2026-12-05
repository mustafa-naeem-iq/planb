package runtime_test

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/mustafa-naeem-iq/planb/internal/runtime"
)

func TestBuildEnterArgs(t *testing.T) {
	gotDefault := runtime.BuildEnterArgs(2391, nil)
	wantDefault := []string{"-t", "2391", "-m", "-u", "-i", "-p", "-n", "/bin/sh"}
	if !reflect.DeepEqual(gotDefault, wantDefault) {
		t.Fatalf("BuildEnterArgs default = %v, want %v", gotDefault, wantDefault)
	}

	gotCustom := runtime.BuildEnterArgs(42, []string{"/usr/local/bin/python3", "-i"})
	wantCustom := []string{"-t", "42", "-m", "-u", "-i", "-p", "-n", "/usr/local/bin/python3", "-i"}
	if !reflect.DeepEqual(gotCustom, wantCustom) {
		t.Fatalf("BuildEnterArgs custom = %v, want %v", gotCustom, wantCustom)
	}
}

func TestShortSockPath(t *testing.T) {
	got := runtime.ShortSockPath("/var/run/planb", 7)
	want := filepath.FromSlash("/var/run/planb/srv/u-7.sock")
	if got != want {
		t.Fatalf("ShortSockPath = %q, want %q", got, want)
	}
	if len(got) >= 108 {
		t.Fatalf("ShortSockPath exceeds Unix sun_path limit: %d", len(got))
	}
}
