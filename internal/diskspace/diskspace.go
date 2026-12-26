// Package diskspace reports filesystem space in bytes.
package diskspace

import (
	"os"

	"golang.org/x/sys/unix"
)

type Space struct {
	Free, Used int64
}

func Of(path string) (Space, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return Space{}, err
	}
	return space(&stat), nil
}

func OfFile(file *os.File) (Space, error) {
	var stat unix.Statfs_t
	if err := unix.Fstatfs(int(file.Fd()), &stat); err != nil {
		return Space{}, err
	}
	return space(&stat), nil
}

func space(stat *unix.Statfs_t) Space {
	unit := blockUnit(stat)
	return Space{
		Free: int64(stat.Bavail) * unit,
		Used: (int64(stat.Blocks) - int64(stat.Bfree)) * unit,
	}
}
