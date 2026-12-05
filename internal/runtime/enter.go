package runtime

import (
	"fmt"
	"path/filepath"
	"strconv"
)

// BuildEnterArgs constructs nsenter arguments to enter a Universe's namespaces.
func BuildEnterArgs(pid int, command []string) []string {
	if len(command) == 0 {
		command = []string{"/bin/sh"}
	}
	args := []string{"-t", strconv.Itoa(pid), "-m", "-u", "-i", "-p", "-n"}
	args = append(args, command...)
	return args
}

// ShortSockPath returns a short Unix domain socket path under workRoot/socks
// to stay well below Linux's 108-byte sun_path limit under deep nesting.
func ShortSockPath(workRoot string, seq int64) string {
	return filepath.Join(workRoot, "socks", fmt.Sprintf("u-%d.sock", seq))
}
