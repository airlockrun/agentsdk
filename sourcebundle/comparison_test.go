package sourcebundle

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestDeploymentCompareExactBaseline(t *testing.T) {
	base := t.TempDir()
	writeTestFile(t, base, ".airlockignore", "secret/\n!secret/absent\n")
	writeTestFile(t, base, "secret/absent", "private baseline bytes")
	writeTestFile(t, base, "modified", "one\ntwo\nthree\n")
	writeTestFile(t, base, "removed", "remove me")
	writeTestFile(t, base, "run", "run")
	var archive bytes.Buffer
	if _, err := WriteArchive(&archive, base); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	writeTestFile(t, root, ".airlockignore", "secret/\n!secret/absent\n")
	writeTestFile(t, root, "added", "added\n")
	writeTestFile(t, root, "modified", "one\nTWO\nthree\n")
	writeTestFile(t, root, "run", "run")
	if err := os.Chmod(filepath.Join(root, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := freezeTestDeployment(t, root)
	changes, err := d.Compare(archive.Bytes(), true)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range changes {
		got = append(got, c.Kind+" "+c.Path)
	}
	want := []string{"added added", "modified modified", "deleted removed"}
	if runtime.GOOS != "windows" {
		want = append(want, "mode run")
	}
	want = append(want, "deleted secret/absent")
	if !slices.Equal(got, want) {
		t.Fatal(got)
	}
	if changes[1].Diff != "--- a/modified\n+++ b/modified\n@@ -1,3 +1,3 @@\n one\n-two\n+TWO\n three\n" ||
		!strings.Contains(changes[2].Diff, "-remove me\n\\ No newline at end of file") {
		t.Fatal(changes)
	}
	last := changes[len(changes)-1]
	data, err := json.Marshal(changes)
	if err != nil || !last.Excluded || last.Omitted != "excluded" || bytes.Contains(data, []byte("private baseline bytes")) {
		t.Fatal(string(data), err)
	}
	if same, err := d.Compare(d.Archive(), true); err != nil || len(same) != 0 {
		t.Fatal(same, err)
	}
}

func TestDeploymentCompareLimits(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "binary", "\x00")
	writeTestFile(t, root, "huge", strings.Repeat("x", diffFileBytes+1))
	for _, name := range []string{"one", "two", "three", "four", "five"} {
		writeTestFile(t, root, name, strings.Repeat("a", diffFileBytes))
	}
	d := freezeTestDeployment(t, root)
	changes, err := d.Compare(nil, true)
	if err != nil || len(changes) != 7 {
		t.Fatal(len(changes), err)
	}
	reasons := map[string]int{}
	size := 0
	for _, c := range changes {
		reasons[c.Omitted]++
		size += len(c.Diff)
	}
	if reasons["binary"] != 1 || reasons["oversized"] != 1 || reasons["overbudget"] != 2 || size > diffBudget {
		t.Fatal(reasons, size)
	}
	summary, err := d.Compare(nil, false)
	if err != nil || len(summary) != len(changes) {
		t.Fatal(summary, err)
	}
	for _, c := range summary {
		if c.Diff != "" || c.Omitted != "" {
			t.Fatal("unexpected diff")
		}
	}
	corrupt := d.Archive()
	corrupt[len(corrupt)-1] ^= 1
	var missingTar bytes.Buffer
	if err := gzip.NewWriter(&missingTar).Close(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{{}, missingTar.Bytes(), corrupt, append(d.Archive(), d.Archive()...)} {
		if _, err := d.Compare(bad, false); err == nil {
			t.Fatal("invalid baseline accepted")
		}
	}
}

func TestDeploymentDiffControls(t *testing.T) {
	for _, tc := range []struct {
		name, old, current string
		safe               bool
	}{
		{"CRLF", "old\r\n", "new\r\n", true},
		{"Unicode", "旧\n", "جديد\n", true},
		{"embedded CR", "", "show\rhide\n", false},
		{"trailing CR", "old\r", "new\r\n", false},
		{"double CR", "", "a\r\r\n", false},
		{"override", "old\u202e", "new", false},
		{"isolate", "", "a\u2066b\u2069", false},
		{"mark", "old", "new\u200f", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := DeploymentChange{Kind: "modified", Path: "file"}
			diff, reason := deploymentDiff(c, []byte(tc.old), []byte(tc.current), diffBudget)
			if tc.safe {
				if reason != "" || !strings.Contains(diff, "+"+tc.current) {
					t.Fatalf("safe text omitted or changed: %q %q", reason, diff)
				}
			} else if diff != "" || reason != "binary" {
				t.Fatalf("unsafe diff: %q %q", reason, diff)
			}
		})
	}
}
