package pkg_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mustafa-naeem-iq/planb/internal/pkg"
)

type tarEntry struct {
	name     string
	typeflag byte
	body     string
	linkname string
	mode     int64
}

func makeGzipTar(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			if e.typeflag == tar.TypeDir {
				mode = 0755
			} else {
				mode = 0644
			}
		}
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typeflag,
			Size:     int64(len(e.body)),
			Mode:     mode,
			Linkname: e.linkname,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader(%s): %v", e.name, err)
		}
		if e.typeflag == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("Write(%s): %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func TestPkgExtractLayerAndWhiteouts(t *testing.T) {
	db, err := pkg.New(t.TempDir())
	if err != nil {
		t.Fatalf("pkg.New: %v", err)
	}

	dest := filepath.Join(db.Root(), "demo")
	layer1 := makeGzipTar(t, []tarEntry{
		{name: "usr", typeflag: tar.TypeDir},
		{name: "usr/bin", typeflag: tar.TypeDir},
		{name: "usr/bin/hello", typeflag: tar.TypeReg, body: "#!/bin/sh\necho hi\n", mode: 0755},
		{name: "bin", typeflag: tar.TypeDir},
		{name: "bin/hello", typeflag: tar.TypeSymlink, linkname: "../usr/bin/hello"},
		{name: "etc", typeflag: tar.TypeDir},
		{name: "etc/old.conf", typeflag: tar.TypeReg, body: "old=1"},
		{name: "etc/keep.conf", typeflag: tar.TypeReg, body: "keep=1"},
		{name: "dir", typeflag: tar.TypeDir},
		{name: "dir/a.txt", typeflag: tar.TypeReg, body: "a"},
		{name: "tmp", typeflag: tar.TypeDir, mode: 01777},
	})
	if err := pkg.ExtractGzipLayer(dest, bytes.NewReader(layer1)); err != nil {
		t.Fatalf("ExtractGzipLayer(layer1): %v", err)
	}

	layer2 := makeGzipTar(t, []tarEntry{
		{name: "etc/.wh.old.conf", typeflag: tar.TypeReg},
		{name: "dir/.wh..wh..opq", typeflag: tar.TypeReg},
		{name: "dir/b.txt", typeflag: tar.TypeReg, body: "b"},
	})
	if err := pkg.ExtractGzipLayer(dest, bytes.NewReader(layer2)); err != nil {
		t.Fatalf("ExtractGzipLayer(layer2): %v", err)
	}

	if _, err := os.Stat(filepath.Join(dest, "etc/old.conf")); !os.IsNotExist(err) {
		t.Fatalf("expected etc/old.conf deleted by whiteout")
	}
	if _, err := os.Stat(filepath.Join(dest, "etc/keep.conf")); err != nil {
		t.Fatalf("expected etc/keep.conf preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "dir/a.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected dir/a.txt cleared by opaque whiteout")
	}
	if got, err := os.ReadFile(filepath.Join(dest, "dir/b.txt")); err != nil || string(got) != "b" {
		t.Fatalf("expected dir/b.txt == 'b', got %q (%v)", string(got), err)
	}
	linkTarget, err := os.Readlink(filepath.Join(dest, "bin/hello"))
	if err != nil || linkTarget != "../usr/bin/hello" {
		t.Fatalf("expected symlink ../usr/bin/hello, got %q (%v)", linkTarget, err)
	}
	tmpInfo, err := os.Stat(filepath.Join(dest, "tmp"))
	if err != nil {
		t.Fatalf("stat tmp: %v", err)
	}
	if tmpInfo.Mode()&os.ModeSticky == 0 || tmpInfo.Mode().Perm() != 0777 {
		t.Fatalf("tmp mode = %v (%04o), want 1777", tmpInfo.Mode(), tmpInfo.Mode().Perm())
	}

	// Path traversal entry must fail cleanly.
	badLayer := makeGzipTar(t, []tarEntry{
		{name: "../../evil", typeflag: tar.TypeReg, body: "pwn"},
	})
	if err := pkg.ExtractGzipLayer(dest, bytes.NewReader(badLayer)); err == nil {
		t.Fatalf("expected path traversal error")
	}
}

func TestParseRef(t *testing.T) {
	cases := []struct {
		ref      string
		registry string
		repo     string
		tag      string
	}{
		{"python:3.12-alpine", "registry-1.docker.io", "library/python", "3.12-alpine"},
		{"alpine", "registry-1.docker.io", "library/alpine", "latest"},
		{"ghcr.io/org/tool:v1.2", "ghcr.io", "org/tool", "v1.2"},
		{"myuser/myapp:dev", "registry-1.docker.io", "myuser/myapp", "dev"},
	}
	for _, tc := range cases {
		reg, repo, tag := pkg.ParseRef(tc.ref)
		if reg != tc.registry || repo != tc.repo || tag != tc.tag {
			t.Errorf("ParseRef(%q) = (%q, %q, %q), want (%q, %q, %q)",
				tc.ref, reg, repo, tag, tc.registry, tc.repo, tc.tag)
		}
	}
}

func sha256Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestPullOCIMockRegistry(t *testing.T) {
	armLayer := makeGzipTar(t, []tarEntry{
		{name: "usr/local/bin", typeflag: tar.TypeDir},
		{name: "usr/local/bin/py-mock", typeflag: tar.TypeReg, body: "ok\n", mode: 0755},
	})
	armLayerDigest := sha256Digest(armLayer)

	armManifestBytes, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"layers": []map[string]any{
			{
				"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip",
				"digest":    armLayerDigest,
				"size":      len(armLayer),
			},
		},
	})
	armManifestDigest := sha256Digest(armManifestBytes)

	indexBytes, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests": []map[string]any{
			{
				"mediaType": "application/vnd.oci.image.manifest.v1+json",
				"digest":    "sha256:0000000000000000000000000000000000000000000000000000000000000000",
				"platform":  map[string]string{"os": "linux", "architecture": "amd64"},
			},
			{
				"mediaType": "application/vnd.oci.image.manifest.v1+json",
				"digest":    armManifestDigest,
				"platform":  map[string]string{"os": "linux", "architecture": "arm64"},
			},
		},
	})

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"secret-token"}`))
		case "/v2/library/demo/manifests/latest":
			if r.Header.Get("Authorization") != "Bearer secret-token" {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registry",scope="repository:library/demo:pull"`, srvURL))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
			_, _ = w.Write(indexBytes)
		case "/v2/library/demo/manifests/" + armManifestDigest:
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			_, _ = w.Write(armManifestBytes)
		case "/v2/library/demo/blobs/" + armLayerDigest:
			_, _ = w.Write(armLayer)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	host := strings.TrimPrefix(srv.URL, "http://")
	db, err := pkg.New(t.TempDir())
	if err != nil {
		t.Fatalf("pkg.New: %v", err)
	}

	dest := filepath.Join(db.Root(), "demo")
	if err := pkg.PullOCI(context.Background(), srv.Client(), host+"/library/demo:latest", "arm64", dest); err != nil {
		t.Fatalf("PullOCI failed: %v", err)
	}

	pkgs, err := db.List()
	if err != nil || len(pkgs) != 1 || pkgs[0] != "demo" {
		t.Fatalf("db.List() = %v (%v), want [demo]", pkgs, err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "usr/local/bin/py-mock"))
	if err != nil || string(got) != "ok\n" {
		t.Fatalf("extracted file mismatch: %q (%v)", string(got), err)
	}

	// Verify digest mismatch fails cleanly without leaving target directory.
	badManifestBytes, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"layers": []map[string]any{
			{
				"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip",
				"digest":    "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
				"size":      len(armLayer),
			},
		},
	})
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/library/bad/manifests/latest":
			_, _ = w.Write(badManifestBytes)
		case "/v2/library/bad/blobs/sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff":
			_, _ = w.Write(armLayer) // wrong bytes for digest!
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer badSrv.Close()
	badHost := strings.TrimPrefix(badSrv.URL, "http://")
	badDest := filepath.Join(db.Root(), "bad")
	if err := pkg.PullOCI(context.Background(), badSrv.Client(), badHost+"/library/bad:latest", "arm64", badDest); err == nil {
		t.Fatalf("expected digest mismatch error")
	}
	if _, err := os.Stat(badDest); !os.IsNotExist(err) {
		t.Fatalf("expected no partial package left at %s", badDest)
	}
}

func TestCopyRootFS(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	dst := filepath.Join(tmp, "dst")

	if err := os.MkdirAll(filepath.Join(src, "usr/bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "tmp"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "ro/nested"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "usr/bin/app"), []byte("hello"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "ro/nested/data"), []byte("locked"), 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../usr/bin/app", filepath.Join(src, "usr/app-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/missing/target", filepath.Join(src, "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(src, "tmp"), os.ModeSticky|0777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(src, "ro"), 0555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(filepath.Join(src, "ro"), 0755) }()

	if err := pkg.CopyRootFS(src, dst); err != nil {
		t.Fatalf("CopyRootFS failed: %v", err)
	}
	defer func() { _ = os.Chmod(filepath.Join(dst, "ro"), 0755) }()

	got, err := os.ReadFile(filepath.Join(dst, "usr/bin/app"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("copied file mismatch: %q (%v)", string(got), err)
	}
	if link, err := os.Readlink(filepath.Join(dst, "usr/app-link")); err != nil || link != "../usr/bin/app" {
		t.Fatalf("symlink mismatch: %q (%v)", link, err)
	}
	if link, err := os.Readlink(filepath.Join(dst, "dangling")); err != nil || link != "/missing/target" {
		t.Fatalf("dangling symlink mismatch: %q (%v)", link, err)
	}
	tmpInfo, err := os.Stat(filepath.Join(dst, "tmp"))
	if err != nil || tmpInfo.Mode()&os.ModeSticky == 0 || tmpInfo.Mode().Perm() != 0777 {
		t.Fatalf("tmp mode = %v (%04o), want 1777", tmpInfo.Mode(), tmpInfo.Mode().Perm())
	}
	roInfo, err := os.Stat(filepath.Join(dst, "ro"))
	if err != nil || roInfo.Mode().Perm() != 0555 {
		t.Fatalf("ro mode = %04o, want 0555", roInfo.Mode().Perm())
	}
}
