package agentsdk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func readAllClose(rc io.ReadCloser) ([]byte, error) {
	defer rc.Close()
	return io.ReadAll(rc)
}

// storageMock is an in-memory agent-storage backend with byte-range support
// and per-path GET counting, so cache tests can prove a second read is served
// from disk (no second backend GET).
type storageMock struct {
	mu       sync.Mutex
	files    map[string][]byte
	getCount map[string]int
	server   *httptest.Server
}

func newStorageMock() *storageMock {
	s := &storageMock{files: map[string][]byte{}, getCount: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/agent/storage/{key...}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("key")
		var buf bytes.Buffer
		buf.ReadFrom(r.Body)
		s.mu.Lock()
		s.files[key] = buf.Bytes()
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /api/agent/storage/{key...}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("key")
		s.mu.Lock()
		delete(s.files, key)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/agent/storage/ref", func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		key := extractJSONPath(string(data))
		s.mu.Lock()
		b, ok := s.files[key]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeTestRef(w, key, b)
	})
	mux.HandleFunc("GET /api/agent/storage/{key...}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("key")
		s.mu.Lock()
		b, ok := s.files[key]
		s.getCount[key]++
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		tag := strconv.Quote(testContentID(b))
		if r.Header.Get("If-Match") != tag {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		w.Header().Set("ETag", tag)
		if rh := r.Header.Get("Range"); rh != "" {
			start, end, valid := parseTestRange(rh, int64(len(b)))
			if !valid {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(b)))
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(b)))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(b[start : end+1])
			return
		}
		w.Write(b)
	})
	mux.HandleFunc("POST /api/agent/storage/info", func(w http.ResponseWriter, r *http.Request) {
		dec := bytes.Buffer{}
		dec.ReadFrom(r.Body)
		// The request body is {"path":"..."}.
		path := extractJSONPath(dec.String())
		s.mu.Lock()
		b, ok := s.files[path]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"path":%q,"filename":%q,"size":%d,"contentType":"application/octet-stream"}`, path, path, len(b))
	})
	s.server = httptest.NewServer(mux)
	return s
}

func testContentID(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func writeTestRef(w http.ResponseWriter, key string, b []byte) {
	id := testContentID(b)
	json.NewEncoder(w).Encode(map[string]any{
		"id": key, "path": "/apps/test-agent/" + key, "size": len(b), "contentId": id, "snapshotETag": strconv.Quote(id),
	})
}

func parseTestRange(h string, size int64) (int64, int64, bool) {
	spec := strings.TrimPrefix(h, "bytes=")
	dash := strings.IndexByte(spec, '-')
	if dash < 0 {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(spec[:dash], 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	end, err := strconv.ParseInt(spec[dash+1:], 10, 64)
	if err != nil || end < start {
		return 0, 0, false
	}
	if end >= size {
		end = size - 1
	}
	return start, end, true
}

func extractJSONPath(s string) string {
	const k = `"path":"`
	i := strings.Index(s, k)
	if i < 0 {
		return ""
	}
	rest := s[i+len(k):]
	j := strings.IndexByte(rest, '"')
	if j < 0 {
		return ""
	}
	return rest[:j]
}

func (s *storageMock) gets(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getCount[key]
}

func (s *storageMock) put(key string, b []byte) {
	s.mu.Lock()
	s.files[key] = b
	s.mu.Unlock()
}

// storageAgent builds an Agent pointed at a fresh storageMock plus a run to
// drive the cache-aware methods.
func storageAgent(t *testing.T) (*Agent, *storageMock, *run) {
	t.Helper()
	mock := newStorageMock()
	t.Cleanup(func() { mock.server.Close() })
	a := newTestAgent(t, mock.server.URL)
	for _, path := range []string{"data", "log"} {
		a.directories = append(a.directories, &directory{
			Path: path, Read: AccessInternal, Write: AccessInternal, List: AccessInternal,
		})
	}
	r := newRun(a, "run-cache-test", "", "", context.Background())
	t.Cleanup(func() {
		if a.runtimeAvailable() {
			_ = a.Close()
		}
	})
	return a, mock, r
}

func TestOpenCachedSmallFileNotCached(t *testing.T) {
	_, mock, r := storageAgent(t)
	mock.put("data/small.txt", []byte("hello world"))

	for i := 0; i < 2; i++ {
		rc, err := r.agent.OpenFile(r.checkedCtx(), "data/small.txt")
		if err != nil {
			t.Fatalf("openCached: %v", err)
		}
		got, _ := readAllClose(rc)
		if string(got) != "hello world" {
			t.Fatalf("got %q", got)
		}
	}
	if n := mock.gets("data/small.txt"); n != 2 {
		t.Fatalf("small file should re-fetch each read; got %d GETs, want 2", n)
	}
	if len(r.agent.fileCache.entries) != 0 {
		t.Fatal("small file must not be cached")
	}
}

func TestOpenCachedLargeFileSpillsAndServesLocally(t *testing.T) {
	_, mock, r := storageAgent(t)
	r.agent.fileCache.limits.MinBytes = 1024
	big := bytes.Repeat([]byte("A"), 4096) // > threshold
	mock.put("data/big.bin", big)

	for i := 0; i < 3; i++ {
		rc, err := r.agent.OpenFile(r.checkedCtx(), "data/big.bin")
		if err != nil {
			t.Fatalf("openCached #%d: %v", i, err)
		}
		got, _ := readAllClose(rc)
		if !bytes.Equal(got, big) {
			t.Fatalf("read #%d mismatch: got %d bytes", i, len(got))
		}
	}
	if n := mock.gets("data/big.bin"); n != 1 {
		t.Fatalf("large file should be fetched once then served from disk; got %d GETs, want 1", n)
	}
	if len(r.agent.fileCache.entries) != 1 {
		t.Fatal("large file should be cached")
	}
}

func TestCacheFreshAuthorizationAndReplacement(t *testing.T) {
	_, mock, r := storageAgent(t)
	r.agent.fileCache.limits.MinBytes = 1024
	big := bytes.Repeat([]byte("B"), 4096)
	mock.put("data/x.bin", big)

	readAllClose(mustOpen(t, r, "data/x.bin")) // populate cache (GET #1)
	mock.put("data/alias", big)
	other := newRun(r.agent, "other", "", "", t.Context())
	got, err := readAllClose(mustOpen(t, other, "data/alias"))
	if err != nil || !bytes.Equal(got, big) || mock.gets("data/alias") != 0 {
		t.Fatal("cross-run alias missed")
	}
	mock.put("data/x.bin", bytes.Repeat([]byte("C"), len(big)))
	got, err = readAllClose(mustOpen(t, r, "data/x.bin"))
	if err != nil || got[0] != 'C' || mock.gets("data/x.bin") != 2 {
		t.Fatal("same-size replacement returned stale content")
	}
	if err := r.agent.DeleteFile(t.Context(), "data/x.bin"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.agent.ReadFile(t.Context(), "data/x.bin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted path: %v", err)
	}
}

func TestCleanupRemovesScratch(t *testing.T) {
	_, mock, r := storageAgent(t)
	r.agent.fileCache.limits.MinBytes = 1024
	mock.put("data/y.bin", bytes.Repeat([]byte("C"), 4096))
	readAllClose(mustOpen(t, r, "data/y.bin"))

	dir := r.agent.fileCache.dir
	if dir == "" {
		t.Fatal("expected a scratch dir after a spill")
	}
	if err := r.agent.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("scratch dir %s should be gone (stat err=%v)", dir, err)
	}
	if len(r.agent.fileCache.entries) != 0 {
		t.Fatalf("cleanup should clear entries")
	}
}

func TestLRUEviction(t *testing.T) {
	_, mock, r := storageAgent(t)
	r.agent.fileCache = newFileCache(FileCacheConfig{MinBytes: 1024, MaxBytes: 10000})

	// Three ~4 KiB files; quota holds two. Reading a→b→a→c should evict b
	// (least recently used), keeping a and c.
	for _, name := range []string{"a", "b", "c"} {
		mock.put("data/"+name, bytes.Repeat([]byte(name), 4096))
	}
	for _, name := range []string{"a", "b", "a", "c", "a", "c", "b"} {
		readAllClose(mustOpen(t, r, "data/"+name))
	}
	if mock.gets("data/a") != 1 || mock.gets("data/b") != 2 || mock.gets("data/c") != 1 {
		t.Fatal("expected only b to be fetched twice")
	}
}

func mustOpen(t *testing.T, r *run, path string) io.ReadCloser {
	t.Helper()
	got, err := r.agent.OpenFile(r.checkedCtx(), path)
	if err != nil {
		t.Fatalf("openCached %s: %v", path, err)
	}
	return got
}

func TestSeekablePinsAndLimits(t *testing.T) {
	a, mock, r := storageAgent(t)
	a.fileCache = newFileCache(FileCacheConfig{MaxBytes: 6, MaxEntries: 1, MinBytes: 1})
	mock.put("data/a", []byte("abcdef"))
	mock.put("data/b", []byte("xyz"))
	mock.put("data/c", []byte("toolarge"))
	stalled := mustOpen(t, r, "data/a")
	defer stalled.Close()
	if _, err := a.OpenSeekableFile(t.Context(), "data/b"); !errors.Is(err, ErrFileCacheCapacity) {
		t.Fatalf("pending: %v", err)
	}
	f, err := a.OpenSeekableFile(t.Context(), "data/a")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Seek(3, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	var buf [2]byte
	if _, err := f.ReadAt(buf[:], 1); err != nil || string(buf[:]) != "bc" {
		t.Fatalf("ReadAt: %s %v", buf, err)
	}
	part, err := a.OpenFileRange(t.Context(), "data/a", 2, 99)
	if err != nil {
		t.Fatal(err)
	}
	defer part.Close()
	if b, err := io.ReadAll(f); err != nil || string(b) != "def" {
		t.Fatalf("offset: %q %v", b, err)
	}
	f.Close()
	f.Close()
	for _, path := range []string{"data/b", "data/c"} {
		if _, err := a.OpenSeekableFile(t.Context(), path); !errors.Is(err, ErrFileCacheCapacity) {
			t.Fatalf("%s: %v", path, err)
		}
		if _, err := a.ReadFile(t.Context(), path); err != nil {
			t.Fatal(err)
		}
	}
	dir := a.fileCache.dir
	a.db = nil
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if b, err := readAllClose(part); err != nil || string(b) != "cdef" || mock.gets("data/a") != 2 {
		t.Fatalf("range: %q %v", b, err)
	}
	if b, err := readAllClose(stalled); err != nil || string(b) != "abcdef" {
		t.Fatalf("stream: %q %v", b, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("scratch: %v", err)
	}
}

func TestCacheIdleExpiry(t *testing.T) {
	a, mock, _ := storageAgent(t)
	mock.put("data/a", []byte("a"))
	a.fileCache = newFileCache(FileCacheConfig{TTL: time.Minute})
	f, err := a.OpenSeekableFile(t.Context(), "data/a")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	age := func() {
		a.fileCache.mu.Lock()
		defer a.fileCache.mu.Unlock()
		a.fileCache.entries[testContentID([]byte("a"))].used = time.Now().Add(-2 * time.Minute)
		a.fileCache.pruneLocked()
	}
	age()
	second, err := a.OpenSeekableFile(t.Context(), "data/a")
	if err != nil {
		t.Fatalf("active pin expired: %v", err)
	}
	second.Close()
	age()
	f.Close()
	if b, err := a.ReadFile(t.Context(), "data/a"); err != nil || string(b) != "a" || mock.gets("data/a") != 1 {
		t.Fatalf("idle lifetime did not start at last release: %q, %v", b, err)
	}
	age()
	if _, err := a.ReadFile(t.Context(), "data/a"); err != nil || mock.gets("data/a") != 2 {
		t.Fatalf("expired: %v", err)
	}
}

func TestAgentFileCacheConfig(t *testing.T) {
	for name, cfg := range map[string]FileCacheConfig{
		"bytes": {MaxBytes: -1}, "entries": {MaxEntries: -1},
		"ttl": {TTL: -1}, "threshold": {MinBytes: -1},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("accepted negative cache limit")
				}
			}()
			newAgentRegistrationState(Config{Description: "cache test", FileCache: cfg})
		})
	}
}
