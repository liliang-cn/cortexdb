//go:build !unix

package localembed

import (
	"errors"
	"io"
	"math"
	"os"
)

// mapFile reads the file into memory. Windows can map one too, but then
// refuses to replace or delete it while any session has the model open.
func mapFile(f *os.File, size int64) ([]byte, func() error, error) {
	if size <= 0 || size > math.MaxInt {
		return nil, nil, errors.New("the file is empty or too large to map")
	}
	b := make([]byte, int(size))
	if _, err := io.ReadFull(f, b); err != nil {
		return nil, nil, err
	}
	return b, func() error { return nil }, nil
}
