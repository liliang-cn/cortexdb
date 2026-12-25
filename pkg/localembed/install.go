package localembed

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// InstallOptions says where a model's files come from and who hears of it.
type InstallOptions struct {
	// From is a folder that already holds the files, for a machine that
	// cannot reach the network. Empty downloads them from Hugging Face, or
	// from the mirror HF_ENDPOINT names. Either way they are checked against
	// the recorded hashes, so a mirror has to be reachable, not trusted.
	From string
	// Progress is called as a file arrives.
	Progress func(file string, done, total int64)
	// Client makes the requests; http.DefaultClient when nil.
	Client *http.Client
}

// Timing of a download over a poor connection. Variables for the tests.
var (
	stallTimeout = 30 * time.Second // no byte for this long, and the connection is given up
	retryPause   = time.Second      // before the second try without progress, doubling after
	fruitless    = 6                // tries in a row that brought nothing before giving up
)

// Install puts the model's files on this machine. One that is there already
// and intact is left alone, so installing again repairs a damaged model, and
// a download that was interrupted goes on from where it stopped.
func (m Model) Install(ctx context.Context, opts InstallOptions) error {
	dir, err := m.dir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, f := range m.Files {
		if err := m.installFile(ctx, dir, f, opts); err != nil {
			return fmt.Errorf("install %s: %s: %w", m.Name, f.Name, err)
		}
	}
	return nil
}

// errDamaged is a file whose hash is not the recorded one.
var errDamaged = errors.New("its contents are not what was expected")

func (m Model) installFile(ctx context.Context, dir string, f File, opts InstallOptions) error {
	path := filepath.Join(dir, f.Name)
	if f.verify(path) == nil {
		return nil
	}
	progress := func(done int64) {
		if opts.Progress != nil {
			opts.Progress(f.Name, done, f.Size)
		}
	}
	// Downloaded bytes accumulate in path+".part" so interrupted transfers can
	// resume, but the .part file itself is never renamed into place: another
	// concurrent Install may still hold an open descriptor to its inode.
	// Instead, verified bytes are staged into a unique temp file before
	// atomically renaming to path.
	part := path + ".part"
	var srcPath string
	if opts.From != "" {
		srcPath = filepath.Join(opts.From, f.Name)
	} else {
		if err := m.download(ctx, opts.Client, path, part, f, progress); err != nil {
			return err
		}
		if f.verify(path) == nil { // another install finished it meanwhile
			_ = os.Remove(part)
			return nil
		}
		srcPath = part
	}
	err := f.stage(dir, srcPath, path, opts.From != "", progress)
	if err == nil {
		if opts.From == "" {
			_ = os.Remove(part)
		}
		return nil
	}
	if opts.From == "" && errors.Is(err, errDamaged) {
		_ = os.Remove(part)
	}
	if f.verify(path) == nil { // another install finished it first
		if opts.From == "" {
			_ = os.Remove(part)
		}
		return nil
	}
	return err
}

// stage copies srcPath into a fresh unique temp file in dir while checking
// both its length and SHA-256, and renames that temp file to dstPath only once
// verified. Because no other process holds a descriptor to the temp file, a
// concurrent Install writing to a shared .part file can never mutate dstPath.
func (f File) stage(dir, srcPath, dstPath string, reportProgress bool, progress func(int64)) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	tmp, err := os.CreateTemp(dir, f.Name+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	r := io.LimitReader(src, f.Size+1)
	buf := make([]byte, 256<<10)
	var written int64
	for {
		n, readErr := r.Read(buf)
		if n > 0 {
			if _, err := tmp.Write(buf[:n]); err != nil {
				_ = tmp.Close()
				return err
			}
			_, _ = h.Write(buf[:n])
			written += int64(n)
			if reportProgress {
				progress(min(written, f.Size))
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			_ = tmp.Close()
			return readErr
		}
	}
	if written != f.Size {
		_ = tmp.Close()
		return fmt.Errorf("%w: %d bytes, want %d", errDamaged, written, f.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != f.SHA256 {
		_ = tmp.Close()
		return fmt.Errorf("%w: SHA-256 %s, want %s", errDamaged, got, f.SHA256)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	keep = true
	return nil
}

// verify reads the whole file and compares its hash.
func (f File) verify(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.Size() != f.Size {
		return fmt.Errorf("%w: %d bytes, want %d", errDamaged, st.Size(), f.Size)
	}
	r, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != f.SHA256 {
		return fmt.Errorf("%w: SHA-256 %s, want %s", errDamaged, got, f.SHA256)
	}
	return nil
}

func (m Model) download(ctx context.Context, client *http.Client, path, part string, f File, progress func(int64)) error {
	endpoint := strings.TrimRight(strings.TrimSpace(os.Getenv("HF_ENDPOINT")), "/")
	if endpoint == "" {
		endpoint = "https://huggingface.co"
	}
	from, err := url.JoinPath(endpoint, m.Repo, "resolve", m.Revision, f.Name)
	if err != nil {
		return fmt.Errorf("HF_ENDPOINT: %w", err)
	}
	if client == nil {
		client = http.DefaultClient
	}
	pause := retryPause
	begun := false
	for tries := 0; ; begun = true {
		have := int64(0)
		if st, err := os.Stat(part); err == nil {
			have = st.Size()
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		} else if st, err := os.Stat(path); err == nil && st.Size() == f.Size && begun {
			return nil // another install finished it meanwhile
		}
		if have > f.Size {
			if err := os.Remove(part); err != nil {
				return err
			}
			have = 0
		}
		if have == f.Size {
			return nil
		}
		got, err := fetch(ctx, client, from, part, have, f.Size, progress)
		var refused refusedError
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.As(err, &refused):
			return err
		case got > 0:
			tries, pause = 0, retryPause
			continue
		case err == nil:
			err = errors.New("the server sent nothing")
		}
		if tries++; tries >= fruitless {
			return fmt.Errorf("gave up after %d tries without a byte (what has arrived is kept): %w", tries, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
		pause *= 2
	}
}

// refusedError is an answer that asking again will not change.
type refusedError struct{ url, status string }

func (e refusedError) Error() string { return fmt.Sprintf("%s answered %s", e.url, e.status) }

// fetch asks for the file from byte have on and returns how many new bytes
// came, which can be some even when it fails.
func fetch(ctx context.Context, client *http.Client, from, part string, have, size int64, progress func(int64)) (int64, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stalled := time.AfterFunc(stallTimeout, func() { cancel(fmt.Errorf("no data for %s", stallTimeout)) })
	defer stalled.Stop()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, from, nil)
	if err != nil {
		return 0, err
	}
	if have > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", have))
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, cause(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	start := have
	switch {
	case resp.StatusCode == http.StatusPartialContent:
		want := fmt.Sprintf("bytes %d-", have)
		if cr := resp.Header.Get("Content-Range"); !strings.HasPrefix(cr, want) {
			return 0, fmt.Errorf("%s answered 206 with Content-Range %q, want %q", from, cr, want)
		}
	case resp.StatusCode == http.StatusOK:
		start = 0 // the server does not do ranges: the same bytes over again
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout:
		return 0, fmt.Errorf("%s answered %s", from, resp.Status)
	default:
		return 0, refusedError{from, resp.Status}
	}
	remain := size - start
	if resp.ContentLength > remain {
		return 0, fmt.Errorf("%s offered %d bytes, want at most %d", from, resp.ContentLength, remain)
	}
	end, err := writeAt(part, start, io.LimitReader(resp.Body, remain+1), func(done int64) {
		stalled.Reset(stallTimeout)
		progress(min(done, size))
	})
	if end > size {
		_ = os.Remove(part)
		return 0, fmt.Errorf("%s sent more than %d bytes", from, size)
	}
	return max(0, end-have), cause(ctx, err)
}

// cause prefers the reason a context was cancelled for over "context canceled".
func cause(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}

// writeAt copies r into the file from offset start on and returns the offset
// it got to.
func writeAt(path string, start int64, r io.Reader, progress func(done int64)) (int64, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return start, err
	}
	at := start
	buf := make([]byte, 256<<10)
	for {
		n, readErr := r.Read(buf)
		if n > 0 {
			if _, err := f.WriteAt(buf[:n], at); err != nil {
				_ = f.Close()
				return at, err
			}
			at += int64(n)
			progress(at)
		}
		if readErr != nil {
			if readErr == io.EOF {
				readErr = nil
			}
			return at, errors.Join(readErr, f.Close())
		}
	}
}

// Remove deletes the model's files from this machine.
func (m Model) Remove() error {
	dir, err := m.dir()
	if err != nil {
		return err
	}
	for _, f := range m.Files {
		for _, name := range []string{f.Name, f.Name + ".part"} {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	// Anything else in the folder is not this package's to delete.
	_ = os.Remove(dir)
	return nil
}
