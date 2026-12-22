package connector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airlockrun/agentsdk/connector/protocol"
)

func TestLocalDirectoryOperations(t *testing.T) {
	root := t.TempDir()
	directory := LocalDirectory(root)
	t.Cleanup(func() { _ = directory.Close() })
	entry, err := directory.Write("nested/file.txt", []byte("abcdef"), false)
	if err != nil {
		t.Fatal(err)
	}
	if entry.Size != 6 {
		t.Fatalf("size = %d", entry.Size)
	}
	read, err := directory.Read("nested/file.txt", 2, 3)
	if err != nil {
		t.Fatal(err)
	}
	if string(read.Data) != "cde" {
		t.Fatalf("read = %q", read.Data)
	}
	list, err := directory.List("nested", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Entries) != 1 || list.Entries[0].Path != "nested/file.txt" {
		t.Fatalf("list = %+v", list)
	}
	if _, err := directory.Write("nested/file.txt", []byte("x"), false); !errors.Is(err, os.ErrExist) {
		t.Fatalf("non-overwrite error = %v", err)
	}
	if err := directory.Move("nested/file.txt", "moved.txt", false); err != nil {
		t.Fatal(err)
	}
	if err := directory.Delete("moved.txt"); err != nil {
		t.Fatal(err)
	}
}

func TestLocalDirectoryListsEmptyDirectory(t *testing.T) {
	directory := LocalDirectory(t.TempDir())
	t.Cleanup(func() { _ = directory.Close() })
	result, err := directory.List("", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Entries) != 0 {
		t.Fatalf("entries = %+v", result.Entries)
	}
}

func TestDirectoryImportChecksumAndAtomicVisibility(t *testing.T) {
	body := []byte("verified transfer")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	defer server.Close()
	directory := LocalDirectory(t.TempDir(), LocalDirectoryOptions{HTTPClient: server.Client()})
	t.Cleanup(func() { _ = directory.Close() })
	directory.setOrigins([]string{server.URL})
	sum := sha256.Sum256(body)
	entry, err := directory.Import(context.Background(), protocol.DirectoryImportRequest{Path: "good.bin", Grant: protocol.TransferGrant{URL: server.URL, ExpiresAt: time.Now().Add(time.Minute), MaximumSize: 1024, ExpectedSize: int64(len(body)), ExpectedSHA256: hex.EncodeToString(sum[:])}})
	if err != nil || entry.Size != int64(len(body)) {
		t.Fatalf("entry = %+v, error = %v", entry, err)
	}
	_, err = directory.Import(context.Background(), protocol.DirectoryImportRequest{Path: "bad.bin", Grant: protocol.TransferGrant{URL: server.URL, ExpiresAt: time.Now().Add(time.Minute), MaximumSize: 1024, ExpectedSHA256: strings.Repeat("0", 64)}})
	if err == nil {
		t.Fatal("checksum mismatch succeeded")
	}
	if _, statErr := directory.Stat("bad.bin"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("partial destination exists: %v", statErr)
	}
}

const exportPath = "/api/hosts/v1/connector-exports/job/parts/"

func testExportGrant(origin string) protocol.TransferGrant {
	return protocol.TransferGrant{
		URL: origin + exportPath, Headers: map[string]string{"X-Airlock-Upload-Token": "private-grant"},
		MaximumSize: math.MaxInt64, ExpiresAt: time.Now().Add(time.Minute),
	}
}

type exportTransport func(*http.Request) (*http.Response, error)

func (f exportTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Compare the same SDK over loopback HTTP/1.1 with one connection (serialized
// requests) and two (overlap). Only the ordered storage latency is synthetic.
func BenchmarkExportPartLatency(b *testing.B) {
	const partSize, parts = 16 << 20, 8
	root := b.TempDir()
	file, err := os.Create(filepath.Join(root, "file"))
	if err != nil {
		b.Fatal(err)
	}
	whole := sha256.New()
	var hashes [parts][sha256.Size]byte
	for i := range parts {
		data := bytes.Repeat([]byte{byte(i + 1)}, partSize)
		hashes[i] = sha256.Sum256(data)
		if _, err := io.MultiWriter(file, whole).Write(data); err != nil {
			b.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		b.Fatal(err)
	}
	for _, connections := range []int{1, 2} {
		b.Run("connections="+strconv.Itoa(connections), func(b *testing.B) {
			var storage sync.Mutex
			var received atomic.Int64
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				part, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, exportPath))
				hash := sha256.New()
				n, readErr := io.Copy(hash, r.Body)
				if err != nil || part < 1 || part > parts || r.ProtoMajor != 1 || readErr != nil || n != partSize || !bytes.Equal(hash.Sum(nil), hashes[part-1][:]) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				storage.Lock()
				defer storage.Unlock()
				if received.Load()%parts+1 != int64(part) {
					w.WriteHeader(http.StatusConflict)
					return
				}
				time.Sleep(20 * time.Millisecond)
				received.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			client := server.Client()
			client.Transport.(*http.Transport).MaxConnsPerHost = connections
			d := LocalDirectory(root, LocalDirectoryOptions{HTTPClient: client})
			defer d.Close()
			d.setOrigins([]string{server.URL})
			request := protocol.DirectoryExportRequest{Path: "file", PartSize: partSize, Grant: testExportGrant(server.URL)}
			request.Grant.ExpectedSHA256 = hex.EncodeToString(whole.Sum(nil))
			b.SetBytes(parts * partSize)
			for b.Loop() {
				if _, err := d.Export(b.Context(), request); err != nil {
					b.Fatal(err)
				}
			}
			if received.Load() != int64(b.N)*parts {
				b.Fatal("incomplete export")
			}
		})
	}
}

func TestExportStalledErrorCancelsSibling(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	siblingStarted := make(chan struct{})
	siblingCanceled := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == exportPath+"2" {
			close(siblingStarted)
			select {
			case <-r.Context().Done():
				close(siblingCanceled)
			case <-ctx.Done():
			}
			return
		}
		select {
		case <-siblingStarted:
		case <-ctx.Done():
			return
		}
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "incomplete")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	defer server.Close()
	defer cancel()
	d := LocalDirectory(t.TempDir(), LocalDirectoryOptions{HTTPClient: server.Client()})
	defer d.Close()
	d.setOrigins([]string{server.URL})
	if _, err := d.Write("file", []byte("ab"), false); err != nil {
		t.Fatal(err)
	}
	_, err := d.Export(ctx, protocol.DirectoryExportRequest{Path: "file", PartSize: 1, Grant: testExportGrant(server.URL)})
	if err == nil || !strings.Contains(err.Error(), "part 1 returned HTTP 503") || ctx.Err() != nil {
		t.Fatalf("expected immediate status failure, got %v (context: %v)", err, ctx.Err())
	}
	select {
	case <-siblingCanceled:
	case <-ctx.Done():
		t.Fatal("sibling PUT was not canceled")
	}
}

func TestExportPartBoundaries(t *testing.T) {
	const origin = "https://airlock.example"
	for _, size := range []int{513, 10000, 10001} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			var puts atomic.Int64
			client := &http.Client{Transport: exportTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				number := puts.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != "x" || r.ContentLength != 1 || r.URL.String() != origin+exportPath+strconv.FormatInt(number, 10) {
					t.Errorf("part %d: %s body %q, err=%v", number, r.URL, body, err)
				}
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
			})}
			d := LocalDirectory(t.TempDir(), LocalDirectoryOptions{HTTPClient: client})
			defer d.Close()
			d.setOrigins([]string{origin})
			data := strings.Repeat("x", size)
			if _, err := d.Write("file", []byte(data), false); err != nil {
				t.Fatal(err)
			}
			reports := 0
			out, err := d.export(t.Context(), protocol.DirectoryExportRequest{Path: "file", PartSize: 1, Grant: testExportGrant(origin)}, func(n, total int64) error {
				reports++
				if started := puts.Load(); n > started || started-n > 1 || total != int64(size) {
					t.Fatalf("progress %d/%d after %d PUTs", n, total, started)
				}
				return nil
			})
			if size > 10000 {
				if err == nil || puts.Load() != 0 || reports != 0 {
					t.Fatalf("preflight error = %v, PUTs = %d, reports = %d", err, puts.Load(), reports)
				}
				return
			}
			sum := sha256.Sum256([]byte(data))
			if err != nil || puts.Load() != int64(size) || out.Size != int64(size) || out.SHA256 != hex.EncodeToString(sum[:]) || reports < 3 || reports > maxExportProgressEvents {
				t.Fatalf("output = %+v, error = %v, PUTs = %d, reports = %d", out, err, puts.Load(), reports)
			}
		})
	}
}

func TestExportTwoPartWindow(t *testing.T) {
	const origin = "https://airlock.example"
	for _, mode := range []string{"reverse responses", "first fails", "second fails", "cancel", "cancel final report", "early success"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			second := make(chan struct{})
			var completed, active, calls atomic.Int32
			client := &http.Client{Transport: exportTransport(func(r *http.Request) (*http.Response, error) {
				active.Add(1)
				defer active.Add(-1)
				defer r.Body.Close()
				calls.Add(1)
				if mode == "early success" {
					return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
				}
				part, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, exportPath))
				body, err := io.ReadAll(r.Body)
				if err != nil || part < 1 || part > 3 || string(body) != []string{"ab", "cd", "e"}[part-1] {
					t.Errorf("part %d: %q, %v", part, body, err)
				}
				status := http.StatusNoContent
				switch part {
				case 1:
					if mode == "second fails" || mode == "cancel" {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					select {
					case <-second:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					if mode == "first fails" {
						status = 503
					}
				case 2:
					if completed.Load() != 0 {
						t.Error("unacknowledged progress")
					}
					close(second)
					switch mode {
					case "first fails":
						<-r.Context().Done()
						return nil, r.Context().Err()
					case "second fails":
						status = 503
					case "cancel":
						cancel()
						return nil, context.Canceled
					}
				case 3:
					if completed.Load() < 2 {
						t.Error("third PUT before first acknowledgement")
					}
				}
				return &http.Response{StatusCode: status, Body: http.NoBody}, nil
			})}
			d := LocalDirectory(t.TempDir(), LocalDirectoryOptions{HTTPClient: client})
			defer d.Close()
			d.setOrigins([]string{origin})
			if _, err := d.Write("file", []byte("abcde"), false); err != nil {
				t.Fatal(err)
			}
			var progress []int64
			out, err := d.export(ctx, protocol.DirectoryExportRequest{Path: "file", PartSize: 2, Grant: testExportGrant(origin)}, func(n, total int64) error {
				progress = append(progress, n)
				completed.Store(int32(n))
				if mode == "cancel final report" && n == total {
					cancel()
				}
				return nil
			})
			if active.Load() != 0 {
				t.Fatal("returned before workers exited")
			}
			if mode == "cancel final report" {
				if !errors.Is(err, context.Canceled) || out.SHA256 != "" {
					t.Fatalf("completed canceled export: %+v, %v", out, err)
				}
				return
			}
			if mode == "reverse responses" {
				sum := sha256.Sum256([]byte("abcde"))
				if err != nil || out.SHA256 != hex.EncodeToString(sum[:]) || !slices.Equal(progress, []int64{0, 2, 4, 5}) {
					t.Fatalf("out=%+v progress=%v err=%v", out, progress, err)
				}
				return
			}
			if err == nil || errors.Is(err, context.DeadlineExceeded) || len(progress) != 1 || calls.Load() > 2 || out.SHA256 != "" {
				t.Fatalf("unexpected completion: %+v progress=%v err=%v", out, progress, err)
			}
			if mode == "cancel" && !errors.Is(err, context.Canceled) || mode == "early success" && !errors.Is(err, io.ErrUnexpectedEOF) || strings.HasSuffix(mode, "fails") && !strings.Contains(err.Error(), "503") {
				t.Fatalf("lost failure: %v", err)
			}
		})
	}
}

func TestExportRejectsInvalidGrant(t *testing.T) {
	const origin = "https://airlock.example"
	client := &http.Client{Transport: exportTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("sent invalid grant")
		return nil, nil
	})}
	d := LocalDirectory(t.TempDir(), LocalDirectoryOptions{HTTPClient: client})
	defer d.Close()
	d.setOrigins([]string{origin})
	if _, err := d.Write("file", []byte("x"), false); err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, grant protocol.TransferGrant) {
		t.Helper()
		if _, err := d.Export(t.Context(), protocol.DirectoryExportRequest{Path: "file", PartSize: 1, Grant: grant}); err == nil {
			t.Fatal("accepted invalid grant")
		}
	}
	for _, raw := range []string{
		exportPath, "http://airlock.example" + exportPath, "https://user@airlock.example" + exportPath,
		"https://other.example" + exportPath, origin + "/parts/", origin + strings.TrimSuffix(exportPath, "/"),
		origin + exportPath + "?", origin + exportPath + "?sig=x", origin + exportPath + "#", origin + exportPath + "#x",
	} {
		t.Run(raw, func(t *testing.T) {
			grant := testExportGrant(origin)
			grant.URL = raw
			check(t, grant)
		})
	}
	for _, id := range []string{"", ".", "..", "a/b", "a//b", "a\\b", "%6Aob", "%2e%2e", "a%2Fb", "a%252fb"} {
		t.Run("job "+id, func(t *testing.T) {
			grant := testExportGrant(origin)
			grant.URL = strings.Replace(grant.URL, "/job/", "/"+id+"/", 1)
			check(t, grant)
		})
	}
	for _, headers := range []map[string]string{
		nil, {"Other": "token"}, {uploadTokenHeader: ""}, {uploadTokenHeader: " "},
		{uploadTokenHeader: "x\r\ny"}, {uploadTokenHeader: "x", "Extra": "value"},
	} {
		grant := testExportGrant(origin)
		grant.Headers = headers
		check(t, grant)
	}
}

func TestImportPresignedQueryAndMaximum(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "sig=a%2Fb" {
			t.Errorf("query = %q", r.URL.RawQuery)
		}
		_, _ = io.WriteString(w, "data")
	}))
	defer server.Close()
	d := LocalDirectory(t.TempDir(), LocalDirectoryOptions{HTTPClient: server.Client(), MaxWriteBytes: math.MaxInt64})
	defer d.Close()
	d.setOrigins([]string{server.URL})
	grant := protocol.TransferGrant{URL: server.URL + "/?sig=a%2Fb", MaximumSize: math.MaxInt64, ExpiresAt: time.Now().Add(time.Minute)}
	entry, err := d.Import(t.Context(), protocol.DirectoryImportRequest{Path: "file", Grant: grant})
	if err != nil || entry.Size != 4 {
		t.Fatalf("entry = %+v, error = %v", entry, err)
	}
}

func TestDirectoryTransferLimitsAndRedirects(t *testing.T) {
	var destinationCalls int
	destination := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { destinationCalls++ }))
	defer destination.Close()
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	directory := LocalDirectory(t.TempDir(), LocalDirectoryOptions{HTTPClient: source.Client()})
	t.Cleanup(func() { _ = directory.Close() })
	directory.setOrigins([]string{source.URL, destination.URL})
	_, err := directory.Import(context.Background(), protocol.DirectoryImportRequest{Path: "redirect.bin", Grant: protocol.TransferGrant{URL: source.URL, ExpiresAt: time.Now().Add(time.Minute), MaximumSize: 1024}})
	if err == nil || destinationCalls != 0 {
		t.Fatalf("redirect error = %v, destination calls = %d", err, destinationCalls)
	}
	if _, err := directory.Write("export.bin", []byte("data"), false); err != nil {
		t.Fatal(err)
	}
	_, err = directory.Export(context.Background(), protocol.DirectoryExportRequest{Path: "export.bin", PartSize: protocol.MaxTransferPartBytes + 1, Grant: testExportGrant(source.URL)})
	if err == nil || !strings.Contains(err.Error(), "part size exceeds") {
		t.Fatal("oversized transfer part succeeded")
	}
}

func TestExportProgressWaitsForCompleteAcknowledgement(t *testing.T) {
	firstReported := make(chan struct{})
	ack := strings.Repeat("x", (64<<10)+2)
	var completed atomic.Int64
	completed.Store(-1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
		}
		// The entire part is on the server, but its response is still pending.
		w.Header().Set("Content-Length", strconv.Itoa(len(ack)))
		body := ack
		if r.URL.Path == exportPath+"1" {
			if got := completed.Load(); got != 0 {
				t.Errorf("before first acknowledgement: completed = %d, want 0", got)
			}
		} else {
			select {
			case <-firstReported:
			case <-r.Context().Done():
				return
			}
			if got := completed.Load(); got != 1 {
				t.Errorf("before second acknowledgement: completed = %d, want 1", got)
			}
			// Truncate a successful response beyond the error diagnostic limit.
			body = ack[:len(ack)-1]
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	directory := LocalDirectory(t.TempDir(), LocalDirectoryOptions{HTTPClient: server.Client()})
	t.Cleanup(func() { _ = directory.Close() })
	directory.setOrigins([]string{server.URL})
	if _, err := directory.Write("file", []byte("ab"), false); err != nil {
		t.Fatal(err)
	}
	request := protocol.DirectoryExportRequest{
		Path: "file", PartSize: 1,
		Grant: testExportGrant(server.URL),
	}
	_, err := directory.export(t.Context(), request, func(n, total int64) error {
		completed.Store(n)
		if n == 1 {
			close(firstReported)
		}
		return nil
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) || completed.Load() != 1 {
		t.Fatalf("error = %v, completed = %d, want unexpected EOF and 1", err, completed.Load())
	}
}

func TestExportStopsOnProgressErrorOrCancellation(t *testing.T) {
	for _, failure := range []error{io.ErrClosedPipe, context.Canceled} {
		t.Run(failure.Error(), func(t *testing.T) {
			var puts atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				puts.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			directory := LocalDirectory(t.TempDir(), LocalDirectoryOptions{HTTPClient: server.Client()})
			t.Cleanup(func() { _ = directory.Close() })
			directory.setOrigins([]string{server.URL})
			if _, err := directory.Write("file", []byte("abc"), false); err != nil {
				t.Fatal(err)
			}
			request := protocol.DirectoryExportRequest{
				Path: "file", PartSize: 1,
				Grant: testExportGrant(server.URL),
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			_, err := directory.export(ctx, request, func(completed, total int64) error {
				calls++
				if completed == 0 {
					return nil
				}
				if failure == context.Canceled {
					cancel()
					return nil
				}
				return failure
			})
			if !errors.Is(err, failure) || calls != 2 || puts.Load() < 1 || puts.Load() > 2 {
				t.Fatalf("error = %v, reports = %d, PUTs = %d", err, calls, puts.Load())
			}
		})
	}
}

func TestDirectoryTransferRedirectsAreHopLimited(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, server.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	directory := LocalDirectory(t.TempDir(), LocalDirectoryOptions{HTTPClient: server.Client()})
	t.Cleanup(func() { _ = directory.Close() })
	directory.setOrigins([]string{server.URL})
	_, err := directory.Import(context.Background(), protocol.DirectoryImportRequest{Path: "redirect.bin", Grant: protocol.TransferGrant{URL: server.URL, ExpiresAt: time.Now().Add(time.Minute), MaximumSize: 1024}})
	if err == nil || !strings.Contains(err.Error(), "10 transfer redirects") {
		t.Fatalf("redirect error = %v", err)
	}
}

func TestLocalDirectoryRejectsEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	directory := LocalDirectory(root)
	t.Cleanup(func() { _ = directory.Close() })
	tests := []string{"../secret", "/etc/passwd", "a/../secret", `escape\secret`, "escape/secret"}
	for _, value := range tests {
		t.Run(value, func(t *testing.T) {
			if _, err := directory.Read(value, 0, 0); err == nil {
				t.Fatalf("Read(%q) succeeded", value)
			}
		})
	}
}
