package sourcebundle

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func freezeTestDeployment(t *testing.T, root string) *Deployment {
	t.Helper()
	d, err := FreezeDeployment(root)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDeploymentProjection(t *testing.T) {
	root := t.TempDir()
	for name, body := range map[string]string{
		".gitignore":             "*.git-only\n!local.txt\n",
		".airlockignore":         "/.airlockignore\n.gitignore\n!*.git-only\n!node_modules/\nlocal.txt\nprivate/\n!private/open\n**/*.dev\n!sub/keep.dev\n",
		"sub/.gitignore":         "*.git-only\n!local.txt\n",
		"sub/.airlockignore":     "keep.dev\n",
		"sub/keep.dev":           "include",
		"sub/drop.dev":           "skip",
		"sub/local.txt":          "skip",
		"sub/drop.git-only":      "skip",
		"private/open":           "skip",
		"node_modules/module.js": "skip",
		"go.mod":                 "module example\n",
	} {
		writeTestFile(t, root, name, body)
	}
	d := freezeTestDeployment(t, root)
	var names []string
	for _, file := range d.Files() {
		names = append(names, file.Path)
	}
	want := []string{".airlockignore", ".gitignore", "go.mod", "sub/.airlockignore", "sub/.gitignore", "sub/keep.dev"}
	if !slices.Equal(names, want) || d.Exclusions() != (ExclusionSummary{System: 1, Git: 1, Airlock: 3}) {
		t.Fatal(names, d.Exclusions())
	}
	dev, err := Digest(root)
	if err != nil || dev == d.Digest() {
		t.Fatal(dev, err)
	}
	writeTestFile(t, root, "sub/local.txt", "development edit")
	edited, err := Digest(root)
	if err != nil || edited == dev {
		t.Fatal(edited, err)
	}
	again := freezeTestDeployment(t, root)
	if again.Digest() != d.Digest() || !bytes.Equal(again.Archive(), d.Archive()) {
		t.Fatal("development-only edit affected deployment")
	}
	writeTestFile(t, root, ".airlockignore", "")
	writeTestFile(t, root, "go.mod", "edited")
	d.Archive()[0] = 0
	d.Files()[0].Path = "changed"
	if d.Files()[0].Path != ".airlockignore" || !bytes.Equal(d.Archive(), again.Archive()) {
		t.Fatal("frozen result changed")
	}
	dst := t.TempDir()
	state, err := ExtractArchiveState(bytes.NewReader(d.Archive()), dst)
	if err != nil || state != d.Digest() {
		t.Fatal(state, err)
	}
	if got := freezeTestDeployment(t, dst); !bytes.Equal(got.Archive(), d.Archive()) {
		t.Fatal("projection is not idempotent")
	}
}

func TestReviewDeploymentExclusions(t *testing.T) {
	root := t.TempDir()
	for name, body := range map[string]string{
		".gitignore":             "\\!secret\n密钥.*\n",
		".airlockignore":         "private/\n*.dev\n!keep.dev\n!private/open.dev\n\\!secret\n密钥.*\n",
		"private/.gitignore":     "[z-a]\n",
		"private/open.dev":       "secret",
		"node_modules/token.dev": "secret",
		"!secret":                "secret",
		"密钥.txt":                 "secret",
		"dir/.gitignore":         "git.dev\n",
		"dir/git.dev":            "secret",
		"dir/keep.dev":           "included",
		"dir/local.dev":          "excluded",
	} {
		writeTestFile(t, root, name, body)
	}
	digest, paths, truncated, err := ReviewDeploymentExclusions(root)
	if err != nil || truncated || digest != freezeTestDeployment(t, root).Digest() ||
		!slices.Equal(paths, []string{"dir/local.dev", "private"}) {
		t.Fatalf("digest=%s paths=%q truncated=%t err=%v", digest, paths, truncated, err)
	}
	writeTestFile(t, root, "unsafe\u202e.dev", "secret")
	got, paths, truncated, err := ReviewDeploymentExclusions(root)
	if err != nil || !truncated || got != digest || !slices.Equal(paths, []string{"dir/local.dev", "private"}) {
		t.Fatalf("unsafe entry: digest=%s paths=%q truncated=%t err=%v", got, paths, truncated, err)
	}
}

func TestDeploymentLinksAndPrunedPolicies(t *testing.T) {
	for _, name := range []string{".airlockignore", ".gitignore", "sub/.gitignore", "sub/file", "ignored/.gitignore", "private/.gitignore"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, root, "private/policy", "[z-a]\n")
			writeTestFile(t, root, "sub/other", "ok")
			writeTestFile(t, root, "ignored/other", "no")
			if name != ".gitignore" {
				writeTestFile(t, root, ".gitignore", "ignored/\n")
			}
			if name != ".airlockignore" {
				writeTestFile(t, root, ".airlockignore", "private/\n")
			}
			if err := os.Symlink(filepath.Join(root, "private/policy"), filepath.Join(root, name)); err != nil {
				t.Skip(err)
			}
			_, err := FreezeDeployment(root)
			pruned := name == "ignored/.gitignore" || name == "private/.gitignore"
			if (err == nil) != pruned {
				t.Fatalf("pruned=%t err=%v", pruned, err)
			}
		})
	}
}

func TestDeploymentGitIgnoredPolicy(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, ".gitignore", ".airlockignore\n")
	writeTestFile(t, root, ".airlockignore", "!*.log\n")
	if _, err := FreezeDeployment(root); err == nil {
		t.Fatal("Git-ignored deployment policy accepted")
	}
}

func TestDeploymentLiteralSecretExclusions(t *testing.T) {
	for _, policy := range []string{".gitignore", ".airlockignore", "sub/.gitignore"} {
		t.Run(policy, func(t *testing.T) {
			root := t.TempDir()
			for _, name := range []string{"!secret", "#secret", "secret", "密钥.txt", "é.env", "🔑.key"} {
				writeTestFile(t, root, "sub/"+name, "private bytes")
			}
			before := freezeTestDeployment(t, root)
			writeTestFile(t, root, policy, "# comment\nsecret\n\\!secret\n\\#secret\n密钥.*\n\\é.env\n🔑.key\n")
			d := freezeTestDeployment(t, root)
			if files := d.Files(); len(files) != 1 || files[0].Path != policy {
				t.Fatalf("unexpected deployment entries: %v", files)
			}
			changes, err := d.Compare(before.Archive(), true)
			if err != nil || len(changes) != 7 {
				t.Fatal(len(changes), err)
			}
			for _, c := range changes {
				if c.Path != policy && (c.Kind != "deleted" || !c.Excluded || c.Diff != "") {
					t.Fatalf("unredacted deletion: %q", c.Path)
				}
			}
		})
	}
}

func TestDeploymentKeepsSourceGrammar(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, ".gitignore", "secret\n\\!secret\n\\#secret\n密钥.txt\n")
	for _, name := range []string{"!secret", "#secret", "secret", "密钥.txt"} {
		writeTestFile(t, root, name, "content")
	}
	files, err := Files(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, file := range files {
		names = append(names, file.Path)
	}
	if !slices.Equal(names, []string{"!secret", ".gitignore", "secret", "密钥.txt"}) {
		t.Fatalf("source revision membership changed: %v", names)
	}
	var archive bytes.Buffer
	state, err := WriteArchive(&archive, root)
	if err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	verified, err := ExtractArchiveState(&archive, dst)
	if err != nil || verified != state {
		t.Fatal(verified, state, err)
	}
	if digest, err := Digest(dst); err != nil || digest != state {
		t.Fatal(digest, state, err)
	}
}

func TestDeploymentPolicyLimits(t *testing.T) {
	for _, tc := range []struct {
		name, policy, reason string
	}{
		{"bytes", "#" + strings.Repeat("x", deploymentMaxPolicyBytes-1), "bytes"},
		{"rules", "[z-a]\n" + strings.Repeat("x\n", deploymentMaxRules-2), "rules"},
		{"encoding", "\xff", "UTF-8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, root, ".gitignore", "one\n")
			writeTestFile(t, root, ".airlockignore", "two\n")
			writeTestFile(t, root, "nested/.gitignore", tc.policy)
			if _, err := FreezeDeployment(root); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("expected %s rejection before compilation, got %v", tc.reason, err)
			}
		})
	}
}
