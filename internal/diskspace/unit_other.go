//go:build !linux

package diskspace

import "golang.org/x/sys/unix"

func blockUnit(stat *unix.Statfs_t) int64 {
	return int64(stat.Bsize)
}
