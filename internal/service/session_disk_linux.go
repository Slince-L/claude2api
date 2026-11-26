//go:build linux

package service

import "golang.org/x/sys/unix"

func availableSessionDisk(path string) (uint64, error) {
	var stat unix.Statfs_t
	err := unix.Statfs(path, &stat)
	return stat.Bavail * uint64(stat.Bsize), err
}
