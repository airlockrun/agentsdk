package sourcebundle

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
)

func TestConflictReceiptBarriers(t *testing.T) {
	for fail := 0; fail <= 4; fail++ {
		t.Run(strconv.Itoa(fail), func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, root, "value", "original")
			s, err := OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.Begin("operation", []byte(`{}`)); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(s.Area, "conflicts"), "0/1", "native side")
			state, err := Digest(filepath.Join(s.Area, "conflicts"))
			if err != nil {
				t.Fatal(err)
			}
			var trace []string
			injected := errors.New("conflict barrier failure")
			err = s.recordConflictArtifacts(state, func(file *os.File) error {
				rel, err := filepath.Rel(s.Area, file.Name())
				if err != nil {
					t.Fatal(err)
				}
				trace = append(trace, filepath.ToSlash(rel))
				if fail == len(trace) {
					return injected
				}
				return fileBarrier(file)
			})
			want := []string{"conflicts/0/1", "conflicts/0", "conflicts", "."}
			if fail != 0 {
				want = want[:fail]
			}
			if !reflect.DeepEqual(trace, want) {
				t.Fatalf("conflict receipt order %v, want %v", trace, want)
			}
			data, readErr := os.ReadFile(filepath.Join(s.Area, "journal.json"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			var durable SyncJournal
			if err := json.Unmarshal(data, &durable); err != nil {
				t.Fatal(err)
			}
			if fail != 0 {
				if !errors.Is(err, injected) || durable.ConflictArtifactState != "" {
					t.Fatalf("failed barrier published receipt: %+v %v", durable, err)
				}
				if err := s.RecordConflictArtifacts(state); err != nil {
					t.Fatal("retry", err)
				}
			} else if err != nil || durable.ConflictArtifactState != state {
				t.Fatalf("completed receipt: %+v %v", durable, err)
			}
			if got, err := os.ReadFile(filepath.Join(s.Area, "input/value")); err != nil || string(got) != "original" {
				t.Fatal("barrier failure lost original", err)
			}
			if got, err := os.ReadFile(filepath.Join(s.Area, "conflicts/0/1")); err != nil || string(got) != "native side" {
				t.Fatal("barrier failure lost side bytes", err)
			}
		})
	}
}

func TestConflictPublicationBarriers(t *testing.T) {
	for fail := 0; fail <= 4; fail++ {
		t.Run(strconv.Itoa(fail), func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, root, "value", "original")
			s, err := OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.Begin("operation", []byte(`{}`)); err != nil {
				t.Fatal(err)
			}
			stage, err := os.MkdirTemp(s.Area, ".conflict-staging-")
			if err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, stage, "0/1", "native side")
			state, err := Digest(stage)
			if err != nil {
				t.Fatal(err)
			}
			injected := errors.New("publication barrier failure")
			var trace []string
			err = s.publishConflictArtifacts(stage, state, func(file *os.File) error {
				rel, err := filepath.Rel(stage, file.Name())
				if err != nil {
					t.Fatal(err)
				}
				trace = append(trace, filepath.ToSlash(rel))
				_, destinationErr := os.Stat(filepath.Join(s.Area, "conflicts"))
				if len(trace) <= 3 && !os.IsNotExist(destinationErr) {
					t.Fatal("name published before staging bytes/tree barriers")
				}
				if len(trace) == 4 && destinationErr != nil {
					t.Fatal("containing-directory barrier precedes rename", destinationErr)
				}
				if fail == len(trace) {
					return injected
				}
				return fileBarrier(file)
			})
			want := []string{"0/1", "0", ".", ".."}
			if fail != 0 {
				want = want[:fail]
			}
			if !reflect.DeepEqual(trace, want) {
				t.Fatalf("publication order %v, want %v", trace, want)
			}
			data, readErr := os.ReadFile(filepath.Join(s.Area, "journal.json"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			var durable SyncJournal
			if err := json.Unmarshal(data, &durable); err != nil {
				t.Fatal(err)
			}
			if fail != 0 {
				if !errors.Is(err, injected) || durable.ConflictArtifactState != "" {
					t.Fatalf("premature publication receipt %+v %v", durable, err)
				}
				if fail <= 3 {
					if data, err := os.ReadFile(filepath.Join(stage, "0/1")); err != nil || string(data) != "native side" {
						t.Fatal("failed staging was discarded", err)
					}
					if err := s.PublishConflictArtifacts(stage, state); err != nil {
						t.Fatal("staging retry", err)
					}
				} else if err := s.RecordConflictArtifacts(state); err != nil {
					t.Fatal("published-name retry", err)
				}
			} else if err != nil || durable.ConflictArtifactState != state {
				t.Fatalf("completed publication %+v %v", durable, err)
			}
		})
	}
}

func TestAncestorBarriers(t *testing.T) {
	for _, fail := range []int{0, 1, 2, 3} {
		t.Run(strconv.Itoa(fail), func(t *testing.T) {
			path := t.TempDir()
			root, err := os.OpenRoot(path)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			var trace []string
			injected := errors.New("barrier failure")
			barrier := func(file *os.File) error {
				rel, err := filepath.Rel(path, file.Name())
				if err != nil {
					t.Fatal(err)
				}
				trace = append(trace, filepath.ToSlash(rel))
				if fail == len(trace) {
					return injected
				}
				return fileBarrier(file)
			}
			err = syncSafeRootParentsBarrier(root, ".airlock/local/source-sync/lock", true, barrier)
			want := []string{".", ".airlock", ".airlock/local"}
			if fail != 0 {
				want = want[:fail]
			}
			if !reflect.DeepEqual(trace, want) {
				t.Fatalf("barriers %v, want %v", trace, want)
			}
			if fail != 0 && !errors.Is(err, injected) {
				t.Fatalf("failure not propagated: %v", err)
			}
			if fail == 0 && err != nil {
				t.Fatal(err)
			}
			// Retry commits even the ancestor whose mkdir succeeded before the
			// failed barrier; mere existence is not a durability receipt.
			trace, fail = nil, 0
			if err := syncSafeRootParentsBarrier(root, ".airlock/local/source-sync/lock", true, barrier); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(trace, []string{".", ".airlock", ".airlock/local"}) {
				t.Fatal(trace)
			}
		})
	}
}

func TestSnapshotRetryBarriers(t *testing.T) {
	source, parent := t.TempDir(), t.TempDir()
	writeTestFile(t, source, "deep/nested/value", "original")
	destination := filepath.Join(parent, "input")
	if err := syncCopyTree(source, destination); err != nil {
		t.Fatal(err)
	}
	var trace []string
	barrier := func(file *os.File) error {
		rel, err := filepath.Rel(parent, file.Name())
		if err != nil {
			t.Fatal(err)
		}
		trace = append(trace, filepath.ToSlash(rel))
		return fileBarrier(file)
	}
	if err := syncCopyTreeBarrier(source, destination, barrier); err != nil {
		t.Fatal(err)
	}
	want := []string{".", ".", "input", "input/deep", "input/deep/nested/value", "input/deep/nested", "input"}
	if !reflect.DeepEqual(trace, want) {
		t.Fatalf("identical retry barriers %v, want %v", trace, want)
	}
	for index := range trace {
		count := 0
		injected := errors.New("barrier failure")
		err := syncCopyTreeBarrier(source, destination, func(file *os.File) error {
			count++
			if count == index+1 {
				return injected
			}
			return fileBarrier(file)
		})
		if !errors.Is(err, injected) || count != index+1 {
			t.Fatalf("barrier %d continued: %d %v", index, count, err)
		}
	}
}

func TestFlushTreeBarriers(t *testing.T) {
	path := t.TempDir()
	writeTestFile(t, path, "0/1", "native side")
	root, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var trace []string
	if err := flushTree(root, func(file *os.File) error {
		rel, err := filepath.Rel(path, file.Name())
		if err != nil {
			t.Fatal(err)
		}
		trace = append(trace, filepath.ToSlash(rel))
		return fileBarrier(file)
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(trace, []string{"0/1", "0", "."}) {
		t.Fatal(trace)
	}
	for index := range trace {
		count := 0
		injected := errors.New("barrier failure")
		err := flushTree(root, func(file *os.File) error {
			count++
			if count == index+1 {
				return injected
			}
			return fileBarrier(file)
		})
		if !errors.Is(err, injected) || count != index+1 {
			t.Fatalf("barrier %d continued: %d %v", index, count, err)
		}
	}
}
