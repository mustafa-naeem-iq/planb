//go:build !linux

package runtime

import "planb/internal/universe"

func NewLinuxSpawner(_ string, _ bool) (universe.Spawner, error) {
	return nil, ErrLinuxRequired
}

func InitChild(_, _ string, _ []string) error {
	return ErrLinuxRequired
}
