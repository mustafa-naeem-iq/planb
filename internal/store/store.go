package store

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

var (
	ErrPackageNotFound = errors.New("store: package not found")
	ErrInvalidPackage  = errors.New("store: invalid package name")
	ErrUnsafePath      = errors.New("store: unsafe archive path")
)

// Store manages unpacked hermetic rootfs directories under a single root path.
type Store struct {
	root string
}

func New(root string) (*Store, error) {
	if root == "" {
		return nil, fmt.Errorf("%w: empty store root", ErrInvalidPackage)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0755); err != nil {
		return nil, err
	}
	return &Store{root: abs}, nil
}

func (s *Store) Root() string {
	return s.root
}

func ValidatePackageName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00 \t\n\r") {
		return fmt.Errorf("%w: %q", ErrInvalidPackage, name)
	}
	return nil
}

// Path resolves and verifies that package `name` exists as a directory in the store.
func (s *Store) Path(name string) (string, error) {
	if err := ValidatePackageName(name); err != nil {
		return "", err
	}
	p := filepath.Join(s.root, name)
	info, err := os.Stat(p)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("%w: %s", ErrPackageNotFound, name)
	}
	return p, nil
}

// TargetPath validates `name` and returns its destination directory path (whether or not it exists yet).
func (s *Store) TargetPath(name string) (string, error) {
	if err := ValidatePackageName(name); err != nil {
		return "", err
	}
	return filepath.Join(s.root, name), nil
}

func (s *Store) Exists(name string) bool {
	_, err := s.Path(name)
	return err == nil
}

func (s *Store) List() ([]string, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasSuffix(e.Name(), ".tmp") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

// ExtractGzipLayer decompresses a gzip-encoded tar stream into destDir with OCI whiteout handling.
func ExtractGzipLayer(destDir string, r io.Reader) error {
	gr, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("store: gzip open: %w", err)
	}
	defer gr.Close()
	return ExtractTarLayer(destDir, gr)
}

// ExtractTarLayer unpacks a tar archive into destDir, enforcing path safety and OCI whiteout semantics.
func ExtractTarLayer(destDir string, r io.Reader) error {
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absDest, 0755); err != nil {
		return err
	}

	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("store: tar read: %w", err)
		}

		rel, err := cleanArchiveRel(hdr.Name)
		if err != nil {
			return err
		}
		if rel == "." {
			continue
		}

		target, err := safeJoin(absDest, rel)
		if err != nil {
			return err
		}

		base := path.Base(rel)
		parent := filepath.Dir(target)

		// OCI opaque whiteout: clear parent directory contents.
		if base == ".wh..wh..opq" {
			if err := clearDirContents(parent); err != nil {
				return err
			}
			continue
		}
		// OCI whiteout: delete specific sibling entry.
		if strings.HasPrefix(base, ".wh.") {
			victim := strings.TrimPrefix(base, ".wh.")
			victimPath, err := safeJoin(absDest, path.Join(path.Dir(rel), victim))
			if err != nil {
				return err
			}
			_ = os.RemoveAll(victimPath)
			continue
		}

		if err := ensureWritableDir(absDest, parent); err != nil {
			return err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			mode := os.FileMode(hdr.Mode) & 0777
			if mode == 0 {
				mode = 0755
			}
			// Keep directories owner-writable during extraction; multi-layer archives may write inside.
			if err := os.MkdirAll(target, mode|0700); err != nil {
				return err
			}

		case tar.TypeReg, tar.TypeRegA:
			_ = os.RemoveAll(target)
			mode := os.FileMode(hdr.Mode) & 0777
			if mode == 0 {
				mode = 0644
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}

		case tar.TypeSymlink:
			_ = os.RemoveAll(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}

		case tar.TypeLink:
			linkRel, err := cleanArchiveRel(hdr.Linkname)
			if err != nil {
				return err
			}
			linkTarget, err := safeJoin(absDest, linkRel)
			if err != nil {
				return err
			}
			_ = os.RemoveAll(target)
			if err := os.Link(linkTarget, target); err != nil {
				return err
			}

		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo, tar.TypeXHeader, tar.TypeXGlobalHeader:
			// Device nodes and extended headers are skipped safely inside rootless/unprivileged unpack.
			continue
		}
	}
	return nil
}

func cleanArchiveRel(raw string) (string, error) {
	norm := strings.ReplaceAll(raw, "\\", "/")
	trimmed := strings.TrimLeft(norm, "/")
	cleaned := path.Clean(trimmed)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("%w: %q", ErrUnsafePath, raw)
	}
	return cleaned, nil
}

func safeJoin(absDest, rel string) (string, error) {
	joined := filepath.Join(absDest, filepath.FromSlash(rel))
	if joined != absDest && !strings.HasPrefix(joined, absDest+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q", ErrUnsafePath, rel)
	}
	return joined, nil
}

func ensureWritableDir(root, dir string) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	for cur := dir; len(cur) >= len(root); cur = filepath.Dir(cur) {
		if info, err := os.Stat(cur); err == nil && info.IsDir() {
			if info.Mode().Perm()&0200 == 0 {
				_ = os.Chmod(cur, info.Mode().Perm()|0700)
			}
		}
		if cur == root {
			break
		}
	}
	return nil
}

func clearDirContents(dir string) error {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}
