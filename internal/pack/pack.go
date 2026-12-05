package pack

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/mustafa-naeem-iq/planb/internal/pkg"
)

const (
	Magic      = "PLANBPK1"
	FooterSize = 32
)

// Manifest describes the runtime configuration embedded inside a packed binary.
type Manifest struct {
	Name    string   `json:"name"`
	Net     string   `json:"net,omitempty"`
	WorkDir string   `json:"workdir,omitempty"`
	Command []string `json:"cmd"`
	SHA256  string   `json:"sha256"`
}

// BundleInfo contains parsed footer offsets and manifest metadata for a packed binary.
type BundleInfo struct {
	PayloadOffset uint64
	PayloadLen    uint64
	Manifest      Manifest
}

type countingWriter struct {
	n uint64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += uint64(len(p))
	return len(p), nil
}

func shouldSkipRel(rel string) bool {
	if rel == "." {
		return true
	}
	clean := strings.TrimPrefix(path.Clean(filepath.ToSlash(rel)), "./")
	switch {
	case clean == ".planb",
		clean == "mnt/univ" || strings.HasPrefix(clean, "mnt/univ/"),
		clean == "mnt/u" || strings.HasPrefix(clean, "mnt/u/"),
		clean == "universe" || strings.HasPrefix(clean, "universe/"),
		clean == "proc" || strings.HasPrefix(clean, "proc/"),
		clean == "sys" || strings.HasPrefix(clean, "sys/"),
		clean == "bin/planb",
		strings.HasPrefix(clean, "dev/"),
		strings.HasPrefix(clean, "tmp/"),
		strings.HasPrefix(clean, "var/cache/apk/"):
		return true
	}
	return false
}

// Pack creates a standalone self-booting PlanB binary at outPath from stubPath,
// merging optional lowerDir + upperDir into an embedded gzip tar payload + footer.
func Pack(outPath, stubPath, lowerDir, upperDir string, m Manifest) error {
	if m.Name == "" {
		return fmt.Errorf("pack: empty universe name")
	}
	if len(m.Command) == 0 {
		return fmt.Errorf("pack: empty command")
	}
	if lowerDir == "" && upperDir == "" {
		return fmt.Errorf("pack: at least one of lowerDir or upperDir must be set")
	}

	absOut, err := filepath.Abs(outPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(absOut), 0755); err != nil {
		return err
	}

	stubF, err := os.Open(stubPath)
	if err != nil {
		return fmt.Errorf("pack: open stub %s: %w", stubPath, err)
	}
	defer stubF.Close()

	tmpOut := absOut + ".tmp"
	_ = os.Remove(tmpOut)
	outF, err := os.OpenFile(tmpOut, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = outF.Close()
			_ = os.Remove(tmpOut)
		}
	}()

	stubLen, err := io.Copy(outF, stubF)
	if err != nil {
		return fmt.Errorf("pack: copy stub: %w", err)
	}
	payloadOffset := uint64(stubLen)

	hasher := sha256.New()
	var counter countingWriter
	mw := io.MultiWriter(outF, hasher, &counter)
	gw := gzip.NewWriter(mw)
	tw := tar.NewWriter(gw)

	overridden := make(map[string]bool)
	if upperDir != "" {
		if err := collectUpperPaths(upperDir, overridden); err != nil {
			return err
		}
	}

	seenDirs := make(map[string]bool)
	if upperDir != "" {
		if err := writeLayerTree(tw, upperDir, nil, seenDirs); err != nil {
			return err
		}
	}
	if lowerDir != "" {
		if err := writeLayerTree(tw, lowerDir, overridden, seenDirs); err != nil {
			return err
		}
	}

	if err := tw.Close(); err != nil {
		return fmt.Errorf("pack: tar close: %w", err)
	}
	if err := gw.Close(); err != nil {
		return fmt.Errorf("pack: gzip close: %w", err)
	}

	m.SHA256 = hex.EncodeToString(hasher.Sum(nil))
	metaBytes, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if _, err := outF.Write(metaBytes); err != nil {
		return err
	}

	var footer [FooterSize]byte
	copy(footer[:8], Magic)
	binary.LittleEndian.PutUint64(footer[8:16], payloadOffset)
	binary.LittleEndian.PutUint64(footer[16:24], counter.n)
	binary.LittleEndian.PutUint32(footer[24:28], uint32(len(metaBytes)))
	if _, err := outF.Write(footer[:]); err != nil {
		return err
	}

	if err := outF.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpOut, 0755); err != nil {
		return err
	}
	if err := os.Rename(tmpOut, absOut); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func collectUpperPaths(upperDir string, overridden map[string]bool) error {
	return filepath.WalkDir(upperDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(upperDir, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if shouldSkipRel(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		// Mark any non-dir (regular, symlink, overlayfs char whiteout) as overriding lowerDir.
		overridden[rel] = true
		return nil
	})
}

func writeLayerTree(tw *tar.Writer, rootDir string, skip map[string]bool, seenDirs map[string]bool) error {
	return filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(rootDir, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if shouldSkipRel(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if skip != nil && skip[rel] {
			return nil
		}

		info, lerr := os.Lstat(p)
		if lerr != nil {
			return lerr
		}
		mode := info.Mode()

		switch {
		case mode.IsDir():
			if seenDirs[rel] {
				return nil
			}
			seenDirs[rel] = true
			hdr := &tar.Header{
				Name:     rel + "/",
				Typeflag: tar.TypeDir,
				Mode:     tarUnixMode(mode),
			}
			return tw.WriteHeader(hdr)

		case mode&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			hdr := &tar.Header{
				Name:     rel,
				Typeflag: tar.TypeSymlink,
				Linkname: target,
				Mode:     0777,
			}
			return tw.WriteHeader(hdr)

		case mode.IsRegular():
			hdr := &tar.Header{
				Name:     rel,
				Typeflag: tar.TypeReg,
				Size:     info.Size(),
				Mode:     tarUnixMode(mode),
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(tw, f)
			_ = f.Close()
			return copyErr

		default:
			// Skip char/block devices (including overlayfs whiteouts), sockets, and FIFOs.
			return nil
		}
	})
}

func tarUnixMode(mode os.FileMode) int64 {
	m := int64(mode.Perm())
	if mode&os.ModeSticky != 0 {
		m |= 01000
	}
	if mode&os.ModeSetgid != 0 {
		m |= 02000
	}
	if mode&os.ModeSetuid != 0 {
		m |= 04000
	}
	return m
}

// Inspect checks whether binPath carries a valid PLANBPK1 embedded payload footer.
func Inspect(binPath string) (BundleInfo, bool, error) {
	f, err := os.Open(binPath)
	if err != nil {
		return BundleInfo{}, false, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return BundleInfo{}, false, err
	}
	size := st.Size()
	if size < FooterSize {
		return BundleInfo{}, false, nil
	}

	var footer [FooterSize]byte
	if _, err := f.ReadAt(footer[:], size-FooterSize); err != nil {
		return BundleInfo{}, false, err
	}
	if string(footer[:8]) != Magic {
		return BundleInfo{}, false, nil
	}

	payloadOffset := binary.LittleEndian.Uint64(footer[8:16])
	payloadLen := binary.LittleEndian.Uint64(footer[16:24])
	metaLen := uint64(binary.LittleEndian.Uint32(footer[24:28]))
	if payloadOffset+payloadLen+metaLen+FooterSize != uint64(size) {
		return BundleInfo{}, false, fmt.Errorf("pack: corrupt bundle offsets in %s", binPath)
	}

	metaBuf := make([]byte, metaLen)
	if _, err := f.ReadAt(metaBuf, int64(payloadOffset+payloadLen)); err != nil {
		return BundleInfo{}, false, err
	}
	var m Manifest
	if err := json.Unmarshal(metaBuf, &m); err != nil {
		return BundleInfo{}, false, fmt.Errorf("pack: decode manifest: %w", err)
	}
	return BundleInfo{
		PayloadOffset: payloadOffset,
		PayloadLen:    payloadLen,
		Manifest:      m,
	}, true, nil
}

// ExtractCached unpacks the embedded payload of binPath into cacheRoot/<hash[:12]>
// on first run and returns the cached rootfs path immediately on subsequent hits.
func ExtractCached(binPath string, info BundleInfo, cacheRoot string) (string, error) {
	if len(info.Manifest.SHA256) < 12 {
		return "", fmt.Errorf("pack: invalid manifest sha256 %q", info.Manifest.SHA256)
	}
	if err := os.MkdirAll(cacheRoot, 0755); err != nil {
		return "", err
	}

	dest := filepath.Join(cacheRoot, info.Manifest.SHA256[:12])
	readyFile := filepath.Join(dest, ".planb-ready")
	if _, err := os.Stat(readyFile); err == nil {
		return dest, nil
	}

	f, err := os.Open(binPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	tmpDir := fmt.Sprintf("%s.tmp-%d", dest, os.Getpid())
	_ = os.RemoveAll(tmpDir)
	if err := os.MkdirAll(tmpDir, 0755); err != nil {
		return "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	sr := io.NewSectionReader(f, int64(info.PayloadOffset), int64(info.PayloadLen))
	hasher := sha256.New()
	tr := io.TeeReader(sr, hasher)
	if err := pkg.ExtractGzipLayer(tmpDir, tr); err != nil {
		return "", fmt.Errorf("pack: extract cached rootfs: %w", err)
	}
	_, _ = io.Copy(io.Discard, tr)

	gotHex := hex.EncodeToString(hasher.Sum(nil))
	if gotHex != info.Manifest.SHA256 {
		return "", fmt.Errorf("pack: payload sha256 mismatch: got %s, want %s", gotHex, info.Manifest.SHA256)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, ".planb-ready"), []byte(gotHex+"\n"), 0644); err != nil {
		return "", err
	}

	_ = os.RemoveAll(dest)
	if err := os.Rename(tmpDir, dest); err != nil {
		return "", err
	}
	cleanup = false
	return dest, nil
}
