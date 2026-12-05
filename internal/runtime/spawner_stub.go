//go:build !linux

package runtime

import "github.com/mustafa-naeem-iq/planb/internal/universe"

func NewLinuxSpawner(_, _, _ string, _ bool) (universe.Spawner, error) {
	return nil, ErrLinuxRequired
}

func InitChild(_, _, _, _, _, _, _, _, _, _ string, _ []string) error {
	return ErrLinuxRequired
}

func Enter(_ int, _ []string) error {
	return ErrLinuxRequired
}
