package diskspace

import "golang.org/x/sys/unix"

func blockUnit(stat *unix.Statfs_t) int64 {
	// Block counts use Frsize, not the preferred I/O size Bsize.
	if stat.Frsize != 0 {
		return int64(stat.Frsize)
	}
	return int64(stat.Bsize)
}
