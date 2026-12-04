//go:build !linux

package runtime

import "planb/internal/box"

func NewLinuxSpawner(_ string, _ bool) (box.Spawner, error) {
	return nil, ErrLinuxRequired
}

func InitChild(_, _ string, _ []string) error {
	return ErrLinuxRequired
}
