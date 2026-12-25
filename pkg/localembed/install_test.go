package localembed

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// repo is a stand-in for Hugging Face serving one file, badly.
type repo struct {
	body     []byte
	requests atomic.Int64
	ranges   sync.Map // the Range headers seen
	serve    func(w http.ResponseWriter, r *http.Request, n int64, from int)
}

func (s *repo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := s.requests.Add(1)
	from := 0
	if h := r.Header.Get("Range"); h != "" {
		s.ranges.Store(h, true)
		from, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(h, "bytes="), "-"))
	}
	if r.URL.Path != "/owner/repo/resolve/rev1/weights.bin" {
		http.NotFound(w, r)
		return
	}
	s.serve(w, r, n, from)
}

func (s *repo) whole(w http.ResponseWriter, from int) {
	if from > 0 {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(s.body)-1, len(s.body)))
		w.WriteHeader(http.StatusPartialContent)
	}
	_, _ = w.Write(s.body[from:])
}

// drop sends n bytes and breaks the connection.
func (s *repo) drop(w http.ResponseWriter, from, n int) {
	w.Header().Set("Content-Length", strconv.Itoa(len(s.body)-from))
	if from > 0 {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(s.body)-1, len(s.body)))
		w.WriteHeader(http.StatusPartialContent)
	}
	_, _ = w.Write(s.body[from : from+n])
	w.(http.Flusher).Flush()
	panic(http.ErrAbortHandler)
}

func testRepo(t *testing.T, serve func(s *repo, w http.ResponseWriter, r *http.Request, n int64, from int)) (*repo, Model, string) {
	t.Helper()
	body := make([]byte, 1<<20)
	for i := range body {
		body[i] = byte(i * 7 >> 3)
	}
	s := &repo{body: body}
	s.serve = func(w http.ResponseWriter, r *http.Request, n int64, from int) { serve(s, w, r, n, from) }
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	dir := t.TempDir()
	t.Setenv("HF_ENDPOINT", server.URL+"/")
	t.Setenv("CORTEXDB_MODELS_DIR", dir)
	pause, stall := retryPause, stallTimeout
	retryPause, stallTimeout = time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { retryPause, stallTimeout = pause, stall })
	sum := sha256.Sum256(body)
	m := Model{Name: "m", Repo: "owner/repo", Revision: "rev1", Files: []File{{"weights.bin", int64(len(body)), hex.EncodeToString(sum[:])}}}
	return s, m, filepath.Join(dir, "m", "weights.bin")
}

func (m Model) mustBeWhole(t *testing.T, path string) {
	t.Helper()
	if err := m.Files[0].verify(path); err != nil {
		t.Error(err)
	}
	if !m.Installed() {
		t.Error("Installed says no")
	}
	if _, err := os.Stat(path + ".part"); !os.IsNotExist(err) {
		t.Errorf("the partial file is still there: %v", err)
	}
}

func TestInstallGoesOnFromWhereTheConnectionBroke(t *testing.T) {
	s, m, path := testRepo(t, func(s *repo, w http.ResponseWriter, r *http.Request, n int64, from int) {
		if n <= 3 {
			s.drop(w, from, 200_000)
		}
		s.whole(w, from)
	})
	var last int64
	err := m.Install(context.Background(), InstallOptions{Progress: func(file string, done, total int64) {
		if file != "weights.bin" || done < last || total != int64(len(s.body)) {
			t.Errorf("progress: %s %d of %d after %d", file, done, total, last)
		}
		last = done
	}})
	if err != nil {
		t.Fatal(err)
	}
	m.mustBeWhole(t, path)
	if _, ok := s.ranges.Load("bytes=600000-"); !ok || s.requests.Load() != 4 {
		t.Errorf("%d requests, and none asked for the rest after 600,000 bytes", s.requests.Load())
	}
	// Installed already: nothing is asked for again. Damaged: it is.
	if err := m.Install(context.Background(), InstallOptions{}); err != nil || s.requests.Load() != 4 {
		t.Errorf("a second install made requests (%d): %v", s.requests.Load(), err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteAt([]byte("damage"), 5000)
	_ = f.Close()
	if err := m.Install(context.Background(), InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	m.mustBeWhole(t, path)
}

func TestInstallSurvivesAServerWithoutRangesAndAStall(t *testing.T) {
	_, m, path := testRepo(t, func(s *repo, w http.ResponseWriter, r *http.Request, n int64, from int) {
		switch n {
		case 1:
			s.drop(w, 0, 300_000)
		case 2: // connected, and then silent
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(s.body)-1, len(s.body)))
			w.WriteHeader(http.StatusPartialContent)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case 3:
			http.Error(w, "busy", http.StatusServiceUnavailable)
		default: // the whole file whatever was asked
			_, _ = w.Write(s.body)
		}
	})
	if err := m.Install(context.Background(), InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	m.mustBeWhole(t, path)
}

func TestInstallRefusesOtherContents(t *testing.T) {
	_, m, path := testRepo(t, func(s *repo, w http.ResponseWriter, r *http.Request, n int64, from int) {
		b := append([]byte(nil), s.body...)
		b[77]++
		_, _ = w.Write(b)
	})
	if err := m.Install(context.Background(), InstallOptions{}); !errors.Is(err, errDamaged) {
		t.Errorf("installed a file with another hash: %v", err)
	}
	for _, p := range []string{path, path + ".part"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s was kept", p)
		}
	}
}

func TestInstallGivesUp(t *testing.T) {
	t.Run("a file that is not there", func(t *testing.T) {
		s, m, _ := testRepo(t, func(s *repo, w http.ResponseWriter, r *http.Request, n int64, from int) { http.NotFound(w, r) })
		err := m.Install(context.Background(), InstallOptions{})
		if err == nil || !strings.Contains(err.Error(), "404") || s.requests.Load() != 1 {
			t.Errorf("%d requests: %v", s.requests.Load(), err)
		}
	})
	t.Run("a server that is down, keeping what came", func(t *testing.T) {
		s, m, path := testRepo(t, func(s *repo, w http.ResponseWriter, r *http.Request, n int64, from int) {
			if n == 1 {
				s.drop(w, 0, 100_000)
			}
			http.Error(w, "down", http.StatusBadGateway)
		})
		err := m.Install(context.Background(), InstallOptions{})
		if err == nil || !strings.Contains(err.Error(), "502") || s.requests.Load() != int64(1+fruitless) {
			t.Errorf("%d requests: %v", s.requests.Load(), err)
		}
		if st, err := os.Stat(path + ".part"); err != nil || st.Size() != 100_000 {
			t.Errorf("what had arrived was not kept: %v %v", st, err)
		}
	})
	t.Run("when told to", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		_, m, _ := testRepo(t, func(s *repo, w http.ResponseWriter, r *http.Request, n int64, from int) {
			cancel()
			<-r.Context().Done()
		})
		if err := m.Install(ctx, InstallOptions{}); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
}

func TestTwoInstallsAtOnce(t *testing.T) {
	_, m, path := testRepo(t, func(s *repo, w http.ResponseWriter, r *http.Request, n int64, from int) {
		if n%3 != 0 {
			s.drop(w, from, min(150_000, len(s.body)-from))
		}
		s.whole(w, from)
	})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := m.Install(context.Background(), InstallOptions{}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	m.mustBeWhole(t, path)
}

func TestInstallFromAFolderAndRemove(t *testing.T) {
	s, m, path := testRepo(t, func(s *repo, w http.ResponseWriter, r *http.Request, n int64, from int) {
		t.Error("asked the network")
	})
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "weights.bin"), s.body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.Install(context.Background(), InstallOptions{From: src}); err != nil {
		t.Fatal(err)
	}
	m.mustBeWhole(t, path)
	mine := filepath.Join(filepath.Dir(path), "notes.txt")
	if err := os.WriteFile(mine, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.Remove(); err != nil {
		t.Fatal(err)
	}
	if m.Installed() {
		t.Error("still installed")
	}
	if _, err := os.Stat(mine); err != nil {
		t.Errorf("removed a file that is not the model's: %v", err)
	}
}

func TestInstallRejectsOversizedResponses(t *testing.T) {
	t.Run("declared Content-Length too large", func(t *testing.T) {
		s, m, path := testRepo(t, func(s *repo, w http.ResponseWriter, r *http.Request, n int64, from int) {
			w.Header().Set("Content-Length", strconv.Itoa(len(s.body)+1024))
			w.WriteHeader(http.StatusOK)
		})
		err := m.Install(context.Background(), InstallOptions{})
		if err == nil || !strings.Contains(err.Error(), "offered") {
			t.Fatalf("expected oversized Content-Length error, got %v", err)
		}
		if s.requests.Load() != int64(fruitless) {
			t.Errorf("requests = %d, want %d", s.requests.Load(), fruitless)
		}
		if _, err := os.Stat(path + ".part"); !os.IsNotExist(err) {
			t.Errorf(".part should not exist: %v", err)
		}
	})

	t.Run("chunked body exceeds expected size without looping forever", func(t *testing.T) {
		s, m, path := testRepo(t, func(s *repo, w http.ResponseWriter, r *http.Request, n int64, from int) {
			// Flush header without Content-Length so Transfer-Encoding: chunked is used
			// (e.g., captive portal HTML larger than expected file size).
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			_, _ = w.Write(s.body)
			_, _ = w.Write([]byte("extra captive portal bytes"))
		})
		err := m.Install(context.Background(), InstallOptions{})
		if err == nil || !strings.Contains(err.Error(), "more than") {
			t.Fatalf("expected oversized body error, got %v", err)
		}
		if s.requests.Load() != int64(fruitless) {
			t.Errorf("requests = %d, want %d (must not reset retry counter on oversize)", s.requests.Load(), fruitless)
		}
		if _, err := os.Stat(path + ".part"); !os.IsNotExist(err) {
			t.Errorf("oversized .part was kept: %v", err)
		}
	})
}

func TestInstallRejectsBad206ContentRange(t *testing.T) {
	s, m, _ := testRepo(t, func(s *repo, w http.ResponseWriter, r *http.Request, n int64, from int) {
		if n == 1 {
			s.drop(w, 0, 100_000)
		}
		w.Header().Set("Content-Range", "bytes 0-999999/1048576")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(s.body)
	})
	err := m.Install(context.Background(), InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "Content-Range") {
		t.Fatalf("expected Content-Range error, got %v", err)
	}
	if s.requests.Load() != int64(1+fruitless) {
		t.Errorf("requests = %d, want %d", s.requests.Load(), 1+fruitless)
	}
}
