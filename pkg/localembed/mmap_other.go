//go:build !unix

package localembed

import (
	"io"
	"os"
)

// mapFile reads the file into memory. Windows can map one too, but then
// refuses to replace or delete it while any session has the model open.
func mapFile(f *os.File, size int64) ([]byte, func() error, error) {
	b := make([]byte, size)
	if _, err := io.ReadFull(f, b); err != nil {
		return nil, nil, err
	}
	return b, func() error { return nil }, nil
}
