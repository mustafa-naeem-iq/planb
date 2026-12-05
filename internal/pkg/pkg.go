package pkg

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

var (
	ErrPackageNotFound = errors.New("pkg: package not found")
	ErrInvalidPackage  = errors.New("pkg: invalid package name")
	ErrUnsafePath      = errors.New("pkg: unsafe archive path")
)

// DB manages unpacked hermetic rootfs directories under a single package database root.
type DB struct {
	root string
}

func New(root string) (*DB, error) {
	if root == "" {
		return nil, fmt.Errorf("%w: empty pkg database root", ErrInvalidPackage)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0755); err != nil {
		return nil, err
	}
	return &DB{root: abs}, nil
}

func (db *DB) Root() string {
	return db.root
}

func ValidatePackageName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00 \t\n\r") {
		return fmt.Errorf("%w: %q", ErrInvalidPackage, name)
	}
	return nil
}

// Path resolves and verifies that package `name` exists as a directory in the database.
func (db *DB) Path(name string) (string, error) {
	if err := ValidatePackageName(name); err != nil {
		return "", err
	}
	p := filepath.Join(db.root, name)
	info, err := os.Stat(p)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("%w: %s", ErrPackageNotFound, name)
	}
	return p, nil
}

// TargetPath validates `name` and returns its destination directory path (whether or not it exists yet).
func (db *DB) TargetPath(name string) (string, error) {
	if err := ValidatePackageName(name); err != nil {
		return "", err
	}
	return filepath.Join(db.root, name), nil
}

func (db *DB) Exists(name string) bool {
	_, err := db.Path(name)
	return err == nil
}

func (db *DB) List() ([]string, error) {
	entries, err := os.ReadDir(db.root)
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
		return fmt.Errorf("pkg: gzip open: %w", err)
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
			return fmt.Errorf("pkg: tar read: %w", err)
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
			mode := tarFileMode(hdr.Mode, true)
			// Keep directories owner-writable during extraction; multi-layer archives may write inside.
			if err := os.MkdirAll(target, (mode&0777)|0700); err != nil {
				return err
			}
			if err := os.Chmod(target, mode|0700); err != nil {
				return err
			}

		case tar.TypeReg, tar.TypeRegA:
			_ = os.RemoveAll(target)
			mode := tarFileMode(hdr.Mode, false)
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode&0777)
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
			if err := os.Chmod(target, mode); err != nil {
				return err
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

func tarFileMode(raw int64, isDir bool) os.FileMode {
	if raw&07777 == 0 {
		if isDir {
			return 0755
		}
		return 0644
	}
	mode := os.FileMode(raw & 0777)
	if raw&01000 != 0 {
		mode |= os.ModeSticky
	}
	if raw&02000 != 0 {
		mode |= os.ModeSetgid
	}
	if raw&04000 != 0 {
		mode |= os.ModeSetuid
	}
	return mode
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

// CopyRootFS recursively copies a package rootfs tree (src) into dst, preserving regular
// file contents, symlinks (without dereferencing), and POSIX permission/special bits.
func CopyRootFS(src, dst string) error {
	absSrc, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	absDst, err := filepath.Abs(dst)
	if err != nil {
		return err
	}
	srcInfo, err := os.Stat(absSrc)
	if err != nil {
		return err
	}
	if !srcInfo.IsDir() {
		return fmt.Errorf("pkg: source rootfs %s is not a directory", absSrc)
	}
	if err := os.MkdirAll(absDst, 0755); err != nil {
		return err
	}

	type dirMode struct {
		path string
		mode fs.FileMode
	}
	var dirModes []dirMode

	err = filepath.WalkDir(absSrc, func(cur string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(absSrc, cur)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(absDst, rel)

		info, err := os.Lstat(cur)
		if err != nil {
			return err
		}
		mode := info.Mode()

		switch {
		case mode&os.ModeSymlink != 0:
			linkTarget, err := os.Readlink(cur)
			if err != nil {
				return err
			}
			_ = os.RemoveAll(target)
			return os.Symlink(linkTarget, target)

		case mode.IsDir():
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
			dirModes = append(dirModes, dirMode{path: target, mode: mode})
			return nil

		case mode.IsRegular():
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			_ = os.Remove(target)
			in, err := os.Open(cur)
			if err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
			if err != nil {
				_ = in.Close()
				return err
			}
			_, copyErr := io.Copy(out, in)
			closeErr := out.Close()
			_ = in.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			return os.Chmod(target, mode)

		default:
			// Skip device nodes, FIFOs, and Unix sockets.
			return nil
		}
	})
	if err != nil {
		return err
	}

	for i := len(dirModes) - 1; i >= 0; i-- {
		if err := os.Chmod(dirModes[i].path, dirModes[i].mode); err != nil {
			return err
		}
	}
	return nil
}
