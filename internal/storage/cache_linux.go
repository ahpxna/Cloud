package storage

import (
	"os"

	"golang.org/x/sys/unix"
)

// dropCache makes the next read come from the disk instead of memory.
func dropCache(file *os.File) {
	_ = unix.Fadvise(int(file.Fd()), 0, 0, unix.FADV_DONTNEED)
}
