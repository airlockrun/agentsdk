package connector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
	_, err = directory.Export(context.Background(), protocol.DirectoryExportRequest{Path: "export.bin", PartSize: protocol.MaxTransferPartBytes + 1, Parts: []protocol.UploadPartGrant{{Number: 1, URL: source.URL}}, Grant: protocol.TransferGrant{URL: source.URL, ExpiresAt: time.Now().Add(time.Minute), MaximumSize: 1024}})
	if err == nil {
		t.Fatal("oversized transfer part succeeded")
	}
}

func TestExportProgressWaitsForCompleteAcknowledgement(t *testing.T) {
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
		if r.URL.Path == "/first" {
			if got := completed.Load(); got != 0 {
				t.Errorf("before first acknowledgement: completed = %d, want 0", got)
			}
		} else {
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
		Parts: []protocol.UploadPartGrant{{Number: 1, URL: server.URL + "/first"}, {Number: 2, URL: server.URL + "/second"}},
		Grant: protocol.TransferGrant{URL: server.URL, MaximumSize: 2, ExpiresAt: time.Now().Add(time.Minute)},
	}
	_, err := directory.export(t.Context(), request, func(n, total int64) error {
		completed.Store(n)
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
			if _, err := directory.Write("file", []byte("ab"), false); err != nil {
				t.Fatal(err)
			}
			request := protocol.DirectoryExportRequest{
				Path: "file", PartSize: 1,
				Parts: []protocol.UploadPartGrant{{Number: 1, URL: server.URL}, {Number: 2, URL: server.URL}},
				Grant: protocol.TransferGrant{URL: server.URL, MaximumSize: 2, ExpiresAt: time.Now().Add(time.Minute)},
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
			if !errors.Is(err, failure) || calls != 2 || puts.Load() != 1 {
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
