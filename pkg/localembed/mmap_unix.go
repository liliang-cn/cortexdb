//go:build unix

package localembed

import (
	"errors"
	"math"
	"os"
	"syscall"
)

// mapFile maps a file for reading. Its pages are shared by every process that
// maps it and read from disk when first touched.
func mapFile(f *os.File, size int64) ([]byte, func() error, error) {
	if size <= 0 || size > math.MaxInt {
		return nil, nil, errors.New("the file is empty or too large to map")
	}
	b, err := syscall.Mmap(int(f.Fd()), 0, int(size), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil, nil, err
	}
	return b, func() error { return syscall.Munmap(b) }, nil
}
