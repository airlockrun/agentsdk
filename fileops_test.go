package agentsdk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestTailRestartsOnReplacement(t *testing.T) {
	for _, mode := range []string{"growth", "expanding window", "continuous replacement"} {
		t.Run(mode, func(t *testing.T) {
			old := []byte("interior\n")
			if mode == "expanding window" {
				old = []byte(strings.Repeat("x", 70<<10) + "\n")
			}
			current := append(append([]byte(nil), old...), "last\n"...)
			var refs, gets atomic.Int32
			a := snapshotAgent(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					if refs.Add(1) == 1 {
						writeTestRef(w, "data/a", old)
					} else {
						writeTestRef(w, "data/a", current)
					}
					return
				}
				body := current
				if gets.Add(1) == 1 && mode == "expanding window" {
					body = old
				}
				tag := strconv.Quote(testContentID(body))
				if mode == "continuous replacement" || r.Header.Get("If-Match") != tag {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
				start, end, ok := parseTestRange(r.Header.Get("Range"), int64(len(body)))
				if !ok {
					t.Errorf("invalid range: %q", r.Header.Get("Range"))
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				w.Header().Set("ETag", tag)
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(body)))
				w.WriteHeader(http.StatusPartialContent)
				w.Write(body[start : end+1])
			})
			run := newRun(a, "tail", "", "", t.Context())
			got, err := run.tailLines(run.checkedCtx(), "data/a", 1)
			if mode == "continuous replacement" {
				if !errors.Is(err, errSnapshotChanged) || gets.Load() != 3 {
					t.Fatalf("GETs=%d err=%v", gets.Load(), err)
				}
			} else if err != nil || got != "last\n" || gets.Load() != 2 {
				t.Fatalf("tail=%q GETs=%d err=%v", got, gets.Load(), err)
			}
		})
	}
}

func TestReadRangeUncachedUsesS3Range(t *testing.T) {
	_, mock, r := storageAgent(t)
	mock.put("data/f.txt", []byte("0123456789"))

	got, err := r.readRange(context.Background(), "data/f.txt", 2, 3)
	if err != nil {
		t.Fatalf("readRange: %v", err)
	}
	if string(got) != "234" {
		t.Fatalf("got %q, want %q", got, "234")
	}
	if len(r.agent.fileCache.entries) != 0 {
		t.Fatal("readRange must not populate the cache")
	}
}

func TestReadRangeCachedSeeksLocally(t *testing.T) {
	_, mock, r := storageAgent(t)
	r.agent.fileCache.limits.MinBytes = 8
	mock.put("data/g.txt", []byte("abcdefghijklmnop")) // 16 bytes > threshold

	readAllClose(mustOpen(t, r, "data/g.txt")) // spill → cache (GET #1)
	gotsBefore := mock.gets("data/g.txt")

	got, err := r.readRange(context.Background(), "data/g.txt", 4, 5)
	if err != nil {
		t.Fatalf("readRange: %v", err)
	}
	if string(got) != "efghi" {
		t.Fatalf("got %q, want %q", got, "efghi")
	}
	if mock.gets("data/g.txt") != gotsBefore {
		t.Fatal("a cached readRange must seek locally, not issue another GET")
	}
}

const grepText = "alpha\nBeta\ngamma\nbeta two\ndelta\n"

func TestGrep(t *testing.T) {
	_, mock, r := storageAgent(t)
	mock.put("log/app.log", []byte(grepText))

	got, err := r.grepFile(context.Background(), "log/app.log", "beta", grepOpts{})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if got != "beta two\n" {
		t.Fatalf("case-sensitive grep got %q", got)
	}

	got, _ = r.grepFile(context.Background(), "log/app.log", "beta", grepOpts{ignoreCase: true})
	if got != "Beta\nbeta two\n" {
		t.Fatalf("ignoreCase grep got %q", got)
	}

	got, _ = r.grepFile(context.Background(), "log/app.log", "beta", grepOpts{ignoreCase: true, lineNumbers: true})
	if got != "2:Beta\n4:beta two\n" {
		t.Fatalf("lineNumbers grep got %q", got)
	}

	got, _ = r.grepFile(context.Background(), "log/app.log", "beta", grepOpts{invert: true})
	if got != "alpha\nBeta\ngamma\ndelta\n" {
		t.Fatalf("invert grep got %q", got)
	}
}

func TestGrepTruncates(t *testing.T) {
	_, mock, r := storageAgent(t)
	mock.put("log/many.log", []byte(strings.Repeat("match\n", 10)))

	got, err := r.grepFile(context.Background(), "log/many.log", "match", grepOpts{max: 3})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if strings.Count(got, "match\n") != 3 {
		t.Fatalf("expected 3 emitted matches, got %q", got)
	}
	if !strings.Contains(got, "7 more match") {
		t.Fatalf("expected a truncation note, got %q", got)
	}
}

func TestFileOpsMultibyte(t *testing.T) {
	_, mock, r := storageAgent(t)
	// Lines splitting on '\n' (0x0A) can never cut a UTF-8 rune (continuation
	// bytes are >= 0x80), so the line ops must be byte-transparent.
	mock.put("data/m", []byte("café\n世界\n🎉 party\nдобро\n"))

	if got, _ := r.grepFile(context.Background(), "data/m", "世", grepOpts{}); got != "世界\n" {
		t.Fatalf("grep CJK got %q", got)
	}
	if got, _ := r.headLines(context.Background(), "data/m", 1); got != "café\n" {
		t.Fatalf("head got %q", got)
	}
	if got, _ := r.tailLines(context.Background(), "data/m", 1); got != "добро\n" {
		t.Fatalf("tail got %q", got)
	}
	if got, _ := r.readLineWindow(context.Background(), "data/m", 2, 2); got != "世界\n🎉 party\n" {
		t.Fatalf("readLines got %q", got)
	}
	// Exact byte window over the emoji (🎉 = F0 9F 8E 89, the line-3 prefix).
	emojiStart := int64(len("café\n世界\n")) // byte offset where line 3 begins
	got, err := r.readRange(context.Background(), "data/m", emojiStart, 4)
	if err != nil {
		t.Fatalf("readRange: %v", err)
	}
	if string(got) != "🎉" {
		t.Fatalf("byte window over emoji = % x, want F0 9F 8E 89", got)
	}
}

func TestHeadTailReadLines(t *testing.T) {
	_, mock, r := storageAgent(t)
	mock.put("data/f", []byte("l1\nl2\nl3\nl4\nl5\n"))

	if got, _ := r.headLines(context.Background(), "data/f", 2); got != "l1\nl2\n" {
		t.Fatalf("head got %q", got)
	}
	if got, _ := r.tailLines(context.Background(), "data/f", 2); got != "l4\nl5\n" {
		t.Fatalf("tail got %q", got)
	}
	if got, _ := r.readLineWindow(context.Background(), "data/f", 2, 2); got != "l2\nl3\n" {
		t.Fatalf("readLines got %q", got)
	}
}
