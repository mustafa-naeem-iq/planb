package runtime

import (
	"fmt"
	"os"
	"path/filepath"
)

// OverlayPaths computes the per-Universe overlayfs directories under workRoot.
func OverlayPaths(workRoot, cgroupPath string) (base, upper, work, merged string) {
	base = filepath.Join(workRoot, filepath.FromSlash(cgroupPath))
	upper = filepath.Join(base, "upper")
	work = filepath.Join(base, "work")
	merged = filepath.Join(base, "merged")
	return base, upper, work, merged
}

// OverlayMountData formats the Linux overlayfs mount options string.
func OverlayMountData(lower, upper, work string) string {
	return fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", lower, upper, work)
}

// CleanupOverlay removes the per-Universe overlayfs scratch directory (best-effort).
func CleanupOverlay(base string) {
	if base == "" {
		return
	}
	_ = os.RemoveAll(base)
}
