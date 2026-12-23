package agentsdk

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airlockrun/agentsdk/wire"
)

func snapshotAgent(t *testing.T, handler http.HandlerFunc) *Agent {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	a := newTestAgent(t, server.URL)
	a.RegisterDirectory("data", DirectoryOpts{Read: AccessInternal, Write: AccessInternal, List: AccessInternal, Description: "files"})
	a.fileCache = newFileCache(FileCacheConfig{MinBytes: 1})
	t.Cleanup(func() {
		if a.runtimeAvailable() {
			_ = a.Close()
		}
	})
	return a
}

func TestSnapshotStreamFirstByteAndAbort(t *testing.T) {
	for _, mode := range []string{"complete", "early close", "cancel", "truncated", "excess", "disk failure", "agent closed"} {
		t.Run(mode, func(t *testing.T) {
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			data := []byte("abc")
			a := snapshotAgent(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					writeTestRef(w, "data/a", data)
					return
				}
				w.Header().Set("ETag", strconv.Quote(testContentID(data)))
				w.Write(data[:1])
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				if mode != "truncated" {
					w.Write(data[1:])
				}
				if mode == "excess" {
					w.Write([]byte("d"))
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			f, err := a.OpenFile(ctx, "data/a")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			var b [1]byte
			if _, err := io.ReadFull(f, b[:]); err != nil || b[0] != 'a' {
				t.Fatalf("first byte: %q %v", b, err)
			}
			switch mode {
			case "early close":
				f.Close()
			case "cancel":
				cancel()
			case "disk failure":
				if err := a.fileCache.entries[testContentID(data)].tmp.Close(); err != nil {
					t.Fatal(err)
				}
			case "agent closed":
				if err := a.Close(); err != nil {
					t.Fatal(err)
				}
			}
			unblock()
			tail, err := readAllClose(f)
			switch mode {
			case "truncated":
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("truncated: %v", err)
				}
			case "excess":
				if err == nil {
					t.Fatal("accepted oversized body")
				}
			case "early close", "cancel":
			default:
				if err != nil || string(tail) != "bc" {
					t.Fatalf("tail: %q %v", tail, err)
				}
			}
			a.fileCache.mu.Lock()
			defer a.fileCache.mu.Unlock()
			if mode == "complete" {
				if a.fileCache.total != 3 || len(a.fileCache.entries) != 1 {
					t.Fatal("missing fill")
				}
			} else if a.fileCache.total != 0 || len(a.fileCache.entries) != 0 {
				t.Fatal("retained abandoned fill")
			}
		})
	}
}

func TestSnapshotAuthorizationAndConditionalGET(t *testing.T) {
	var refs, gets atomic.Int32
	var denied, unsupported atomic.Bool
	a := snapshotAgent(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("X-Airlock-Run-ID") != "run" || r.Header.Get(wire.InvocationTokenHeader) != "proof" {
			t.Error("missing callback credentials")
		}
		if r.Method == http.MethodPost {
			n := refs.Add(1)
			if denied.Load() {
				http.Error(w, "denied", http.StatusForbidden)
				return
			}
			if unsupported.Load() {
				io.WriteString(w, `{"id":"a","contentId":"old","size":3}`)
				return
			}
			if n == 1 {
				writeTestRef(w, "data/a", []byte("old"))
				return
			}
			writeTestRef(w, "data/a", []byte("new"))
			return
		}
		n := gets.Add(1)
		if n == 1 {
			if r.Header.Get("If-Match") != strconv.Quote(testContentID([]byte("old"))) {
				t.Error("wrong initial condition")
			}
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		tag := strconv.Quote(testContentID([]byte("new")))
		if r.Header.Get("If-Match") != tag {
			t.Error("wrong refreshed condition")
		}
		w.Header().Set("ETag", tag)
		io.WriteString(w, "new")
	})
	r := newRun(a, "run", "", "", t.Context())
	r.invocationToken = "proof"
	ctx := r.checkedCtx()
	if b, err := a.ReadFile(ctx, "data/a"); err != nil || string(b) != "new" {
		t.Fatalf("%q %v", b, err)
	}
	if b, err := a.ReadRange(ctx, "data/a", 1, 9); err != nil || string(b) != "ew" {
		t.Fatalf("%q %v", b, err)
	}
	for _, mode := range []string{"revoked", "unsupported"} {
		denied.Store(mode == "revoked")
		unsupported.Store(mode == "unsupported")
		_, err1 := a.OpenFile(ctx, "data/a")
		_, err2 := a.OpenFileRange(ctx, "data/a", 0, 1)
		_, err3 := a.OpenSeekableFile(ctx, "data/a")
		for _, err := range []error{err1, err2, err3} {
			if err == nil || mode == "unsupported" && !strings.Contains(err.Error(), "upgrade Airlock") {
				t.Fatalf("%s: %v", mode, err)
			}
		}
	}
	if refs.Load() != 9 || gets.Load() != 2 {
		t.Fatalf("refs=%d GETs=%d", refs.Load(), gets.Load())
	}
}

func TestSnapshotRejectsWrongResponse(t *testing.T) {
	for _, mode := range []string{"missing tag", "wrong tag", "wrong size", "ignored range", "wrong range", "stale"} {
		t.Run(mode, func(t *testing.T) {
			data := []byte("abc")
			var gets atomic.Int32
			a := snapshotAgent(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					writeTestRef(w, "data/a", data)
					return
				}
				gets.Add(1)
				w.Header().Set("ETag", strconv.Quote(testContentID(data)))
				switch mode {
				case "missing tag":
					w.Header().Del("ETag")
				case "wrong tag":
					w.Header().Set("ETag", `"bad"`)
				case "wrong size":
					w.Header().Set("Content-Length", "4")
				case "wrong range":
					w.Header().Set("Content-Range", "bytes 0-1/3")
					w.WriteHeader(http.StatusPartialContent)
					w.Write(data[:2])
					return
				case "stale":
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
				w.Write(data)
			})
			var err error
			if strings.Contains(mode, "range") {
				_, err = a.OpenFileRange(t.Context(), "data/a", 1, 2)
			} else {
				_, err = a.OpenFile(t.Context(), "data/a")
			}
			if err == nil || a.fileCache.total != 0 || mode == "stale" && gets.Load() != 3 {
				t.Fatalf("err=%v gets=%d total=%d", err, gets.Load(), a.fileCache.total)
			}
		})
	}
}

func TestSeekableConcurrentFill(t *testing.T) {
	var gets, refs atomic.Int32
	const callers = 12
	allResolved := make(chan struct{})
	data := []byte("abcdef")
	a := snapshotAgent(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if refs.Add(1) == callers {
				close(allResolved)
			}
			writeTestRef(w, "data/a", data)
			return
		}
		gets.Add(1)
		select {
		case <-allResolved:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("ETag", strconv.Quote(testContentID(data)))
		w.Write(data)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			f, err := a.OpenSeekableFile(ctx, "data/a")
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			got, err := io.ReadAll(f)
			if err != nil || string(got) != "abcdef" {
				t.Errorf("reader: %q %v", got, err)
			}
		})
	}
	wg.Wait()
	if gets.Load() != 1 || refs.Load() <= callers {
		t.Fatalf("GETs=%d refs=%d", gets.Load(), refs.Load())
	}
}

func TestCacheFailedRemovalRetainsReservation(t *testing.T) {
	c := newFileCache(FileCacheConfig{MaxEntries: 1, MaxBytes: 1})
	defer c.close()
	_, fill, _, err := c.acquire(FileRef{ContentID: "a", Size: 1}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	path := fill.tmp.Name()
	if err := fill.tmp.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	child := path + "/child"
	if err := os.WriteFile(child, nil, 0600); err != nil {
		t.Fatal(err)
	}
	c.abort(fill)
	if _, _, _, err := c.acquire(FileRef{ContentID: "b", Size: 1}, nil, true); !errors.Is(err, ErrFileCacheCapacity) || c.total != 1 {
		t.Fatalf("capacity: %v total=%d", err, c.total)
	}
	if err := os.Remove(child); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := c.acquire(FileRef{ContentID: "b", Size: 1}, nil, true); err != nil {
		t.Fatal(err)
	}
}
