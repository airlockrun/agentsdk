package sourcebundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// DeploymentVersion identifies the projection used to create a deployment.
// Store it separately from the content digest. Historical archives represent
// their exact entries and do not inherit the caller's projection.
const DeploymentVersion = 1

const (
	deploymentMaxFiles       = 10000
	deploymentMaxBytes       = 100 << 20
	deploymentMaxPolicyBytes = 1 << 20
	deploymentMaxRules       = 4096
)

// ExclusionSummary counts pruned entries, counting a whole directory once.
// It contains no local paths, patterns, file sizes or contents.
type ExclusionSummary struct {
	System  int `json:"system"`
	Git     int `json:"git"`
	Airlock int `json:"airlock"`
}

// Deployment is a frozen whole-tree candidate for preview or production.
type Deployment struct {
	grammar     ignoreGrammar
	files       []File
	content     map[string][]byte
	archive     []byte
	digest      string
	exclusions  ExclusionSummary
	policyBytes int64
	git         []ignoreRule
	airlock     []ignoreRule
}

func (d *Deployment) Digest() string               { return d.digest }
func (d *Deployment) Archive() []byte              { return bytes.Clone(d.archive) }
func (d *Deployment) Files() []File                { return slices.Clone(d.files) }
func (d *Deployment) Exclusions() ExclusionSummary { return d.exclusions }

// ReadFile returns the captured bytes of one member. Excluded and absent
// paths are indistinguishable and never cause a live filesystem read.
func (d *Deployment) ReadFile(name string) ([]byte, error) {
	if !validDeploymentPath(name) {
		return nil, fs.ErrInvalid
	}
	data, ok := d.content[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return bytes.Clone(data), nil
}

// FreezeDeployment captures the selected bytes once, including the exact
// policies used for selection. It never writes to the development tree.
func FreezeDeployment(root string) (*Deployment, error) {
	d, err := snapshotDeployment(root)
	if err != nil {
		return nil, err
	}
	if err := d.encode(); err != nil {
		return nil, err
	}
	return d, nil
}

// DeploymentDigest computes the deployment projection without building a tarball.
func DeploymentDigest(root string) (string, error) {
	d, err := snapshotDeployment(root)
	if err != nil {
		return "", err
	}
	return d.Digest(), nil
}

func snapshotDeployment(root string) (*Deployment, error) {
	return scanDeployment(root, deploymentGrammar, nil)
}

// ReviewDeploymentExclusions returns owner-only .airlockignore evidence for the
// same snapshot as the digest. A pruned directory contributes only its own name.
// Unsafe or over-budget names make the list incomplete. Do not send these paths
// in deployment archives, telemetry or general-purpose diagnostics.
func ReviewDeploymentExclusions(root string) (digest string, paths []string, truncated bool, err error) {
	paths = []string{}
	remaining := 64 << 10
	d, err := scanDeployment(root, deploymentGrammar, func(rel string) {
		if !validDeploymentPath(rel) || strings.ContainsFunc(rel, func(r rune) bool {
			return unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029'
		}) || (len(rel) >= 2 && rel[1] == ':' && unicode.IsLetter(rune(rel[0]))) {
			return
		}
		if len(rel)+1 > remaining {
			return
		}
		remaining -= len(rel) + 1
		paths = append(paths, rel)
	})
	if err != nil {
		return "", nil, false, err
	}
	slices.Sort(paths)
	return d.Digest(), paths, len(paths) != d.exclusions.Airlock, nil
}

func scanDeployment(root string, grammar ignoreGrammar, onAirlockExcluded func(string)) (*Deployment, error) {
	if root == "" {
		return nil, errors.New("deployment root is required")
	}
	info, err := os.Lstat(filepath.Clean(root))
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("deployment root must be a directory, not a link")
	}
	dir, err := os.OpenRoot(filepath.Clean(root))
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	d := &Deployment{grammar: grammar, content: make(map[string][]byte)}
	remaining := int64(deploymentMaxBytes)
	if err := d.walk(dir, info, "", &remaining, onAirlockExcluded); err != nil {
		return nil, err
	}
	slices.SortFunc(d.files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	h := sha256.New()
	for _, file := range d.files {
		writeDigestHeader(h, file.Path, file.Mode&0o111 != 0, file.Size)
		h.Write(d.content[file.Path])
	}
	d.digest = StatePrefix + hex.EncodeToString(h.Sum(nil))
	return d, nil
}

func (d *Deployment) walk(dir *os.Root, expected fs.FileInfo, base string, remaining *int64, onAirlockExcluded func(string)) error {
	current, err := dir.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(expected, current) {
		return fmt.Errorf("deployment directory changed: %q", base)
	}
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return err
	}
	// Read policy before visiting any child. Rules are scoped by their base,
	// so rules retained for later comparisons cannot affect a sibling.
	for _, name := range []string{".gitignore", ".airlockignore"} {
		rel := path.Join(base, name)
		if !d.policy(rel) || !slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == name }) {
			continue
		}
		rules := &d.git
		if rel == ".airlockignore" {
			if ignored(rel, false, d.git) {
				return errors.New("deployment requires .airlockignore to be included by .gitignore")
			}
			rules = &d.airlock
		}
		if err := d.capture(dir, rel, remaining); err != nil {
			return err
		}
		if err := d.compilePolicy(base, rel, rules); err != nil {
			return err
		}
		// Historical source membership evaluates a nested Git policy against
		// its own directory. Keep that identity separate from deployment v1.
		if d.grammar == sourceGrammar && base != "" && ignored(base, true, d.git) {
			*remaining += int64(len(d.content[rel]))
			delete(d.content, rel)
			d.files = d.files[:len(d.files)-1]
			return nil
		}
	}
	for _, entry := range entries {
		rel := path.Join(base, entry.Name())
		switch {
		case d.policy(rel):
			continue
		case fixedExcluded(rel):
			d.exclusions.System++
			continue
		case ignored(rel, entry.IsDir(), d.git):
			d.exclusions.Git++
			continue
		case ignored(rel, entry.IsDir(), d.airlock):
			d.exclusions.Airlock++
			if onAirlockExcluded != nil {
				onAirlockExcluded(rel)
			}
			continue
		}
		if !entry.IsDir() {
			if err := d.capture(dir, rel, remaining); err != nil {
				return err
			}
			continue
		}
		info, err := dir.Lstat(entry.Name())
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("deployment directory changed: %q", rel)
		}
		sub, err := dir.OpenRoot(entry.Name())
		if err != nil {
			return err
		}
		if err := errors.Join(d.walk(sub, info, rel, remaining, onAirlockExcluded), sub.Close()); err != nil {
			return err
		}
	}
	return nil
}

func (d *Deployment) compilePolicy(base, rel string, rules *[]ignoreRule) error {
	data := d.content[rel]
	if !utf8.Valid(data) {
		return fmt.Errorf("deployment policy %q requires UTF-8", rel)
	}
	// Check the entire policy against the shared budget before compiling
	// any expressions. SplitSeq avoids allocating an entry per blank line.
	text := string(data)
	count := len(d.git) + len(d.airlock)
	for line := range strings.SplitSeq(text, "\n") {
		if pattern, _ := d.grammar.parse(line); pattern != "" {
			count++
			if count > deploymentMaxRules {
				return fmt.Errorf("deployment policies exceed %d rules", deploymentMaxRules)
			}
		}
	}
	number := 0
	for line := range strings.SplitSeq(text, "\n") {
		number++
		pattern, negated := d.grammar.parse(line)
		if pattern == "" {
			continue
		}
		rule, err := d.grammar.compile(base, pattern, negated)
		if err != nil {
			// Regex errors can contain the policy text.
			return fmt.Errorf("invalid ignore rule in %q at line %d", rel, number)
		}
		*rules = append(*rules, rule)
	}
	return nil
}

func deploymentPolicy(rel string) bool {
	return rel == ".airlockignore" || path.Base(rel) == ".gitignore"
}

func (d *Deployment) policy(rel string) bool {
	return path.Base(rel) == ".gitignore" || d.grammar == deploymentGrammar && rel == ".airlockignore"
}

func validDeploymentPath(rel string) bool {
	return fs.ValidPath(rel) && rel != "." && utf8.ValidString(rel) &&
		!strings.Contains(rel, `\`) && !strings.ContainsFunc(rel, unicode.IsControl) &&
		filepath.IsLocal(filepath.FromSlash(rel)) && !fixedExcluded(rel)
}

func (d *Deployment) capture(dir *os.Root, rel string, remaining *int64) error {
	if !validDeploymentPath(rel) {
		return fmt.Errorf("invalid deployment path %q", rel)
	}
	name := path.Base(rel)
	info, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("deployment requires a regular file: %q", rel)
	}
	if d.policy(rel) {
		if info.Size() > deploymentMaxPolicyBytes-d.policyBytes {
			return fmt.Errorf("deployment policies exceed %d bytes", deploymentMaxPolicyBytes)
		}
		d.policyBytes += info.Size()
	}
	if len(d.files) >= deploymentMaxFiles || info.Size() > *remaining {
		return errors.New("deployment exceeds expanded file or byte limits")
	}
	f, err := dir.OpenFile(name, os.O_RDONLY|deploymentOpenFlags, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		return fmt.Errorf("deployment file changed: %q", rel)
	}
	data := make([]byte, info.Size())
	if _, err := io.ReadFull(f, data); err != nil {
		return err
	}
	after, err := f.Stat()
	if err != nil {
		return err
	}
	if after.Size() != info.Size() || info.Mode() != after.Mode() || !info.ModTime().Equal(after.ModTime()) {
		return fmt.Errorf("deployment file changed: %q", rel)
	}
	*remaining -= info.Size()
	mode := fs.FileMode(0o644)
	if info.Mode()&0o111 != 0 {
		mode = 0o755
	}
	d.files = append(d.files, File{Path: rel, Mode: mode, Size: info.Size()})
	d.content[rel] = data
	return nil
}

func (d *Deployment) encode() error {
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	for _, file := range d.files {
		hdr := tar.Header{Name: file.Path, Mode: int64(file.Mode), Size: file.Size, ModTime: time.Unix(0, 0)}
		if err := tw.WriteHeader(&hdr); err != nil {
			return err
		}
		if _, err := tw.Write(d.content[file.Path]); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	d.archive = out.Bytes()
	return nil
}
