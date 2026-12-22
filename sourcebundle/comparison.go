package sourcebundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DeploymentChange describes one path in a whole-deployment comparison.
// Kind is added, modified, mode (executable bit only), or deleted. Excluded
// marks a deletion covered by the candidate's policy, even for an absent path.
type DeploymentChange struct {
	Path          string `json:"path"`
	Kind          string `json:"kind"`
	OldExecutable bool   `json:"oldExecutable"`
	NewExecutable bool   `json:"newExecutable"`
	Excluded      bool   `json:"excluded,omitempty"`
	Diff          string `json:"diff,omitempty"`
	Omitted       string `json:"omitted,omitempty"`
}

const (
	diffFileBytes = 64 << 10
	diffBudget    = 256 << 10
)

// Compare compares the exact deployed archive with the frozen candidate, in
// path order. Only nil denotes a first deployment. No baseline ignore rules
// are applied. Diff limits never truncate the list of changes.
func (d *Deployment) Compare(baseArchive []byte, withDiff bool) ([]DeploymentChange, error) {
	changes := []DeploymentChange{}
	budget := diffBudget
	next := 0
	add := func(c DeploymentChange, old, current []byte) {
		if c.Excluded {
			c.Omitted = "excluded"
		} else if withDiff && c.Kind != "mode" {
			c.Diff, c.Omitted = deploymentDiff(c, old, current, budget)
			budget -= len(c.Diff)
		}
		changes = append(changes, c)
	}
	addBefore := func(limit string) {
		for next < len(d.files) && (limit == "" || d.files[next].Path < limit) {
			f := d.files[next]
			add(DeploymentChange{Path: f.Path, Kind: "added", NewExecutable: f.Mode&0o111 != 0}, nil, d.content[f.Path])
			next++
		}
	}
	if baseArchive != nil {
		err := readDeployed(baseArchive, func(h *tar.Header, r io.Reader) error {
			addBefore(h.Name)
			c := DeploymentChange{Path: h.Name, OldExecutable: h.Mode&0o111 != 0}
			current, exists := d.content[h.Name]
			if !exists && d.excluded(h.Name) {
				c.Kind, c.Excluded = "deleted", true
				add(c, nil, nil)
				return nil
			}
			old := make([]byte, h.Size)
			if _, err := io.ReadFull(r, old); err != nil {
				return err
			}
			if !exists {
				c.Kind = "deleted"
			} else {
				c.NewExecutable = d.files[next].Mode&0o111 != 0
				next++
				switch {
				case !bytes.Equal(old, current):
					c.Kind = "modified"
				case c.OldExecutable != c.NewExecutable:
					c.Kind = "mode"
				default:
					return nil
				}
			}
			add(c, old, current)
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("read deployed archive: %w", err)
		}
	}
	addBefore("")
	return changes, nil
}

func (d *Deployment) excluded(rel string) bool {
	// A negation cannot make a child of a pruned directory reachable.
	for i := range rel {
		if rel[i] == '/' && (ignored(rel[:i], true, d.git) || ignored(rel[:i], true, d.airlock)) {
			return true
		}
	}
	return !d.policy(rel) && (ignored(rel, false, d.git) || ignored(rel, false, d.airlock))
}

func readDeployed(data []byte, visit func(*tar.Header, io.Reader) error) error {
	input := bytes.NewReader(data)
	gz, err := gzip.NewReader(input)
	if err != nil {
		return err
	}
	defer gz.Close()
	gz.Multistream(false)
	// Bound tar metadata, padding and hidden PAX records as well as payloads.
	stream := &io.LimitedReader{R: gz, N: deploymentMaxBytes + 64<<20}
	tr := tar.NewReader(stream)
	remaining := int64(deploymentMaxBytes)
	previous := ""
	for count := 0; ; count++ {
		before := stream.N
		h, err := tr.Next()
		if err == io.EOF {
			// Canonical tar archives terminate in two zero blocks. tar.Reader
			// also returns EOF on a missing or partial terminator.
			if before-stream.N < 1024 {
				return errors.New("incomplete deployed archive")
			}
			break
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg || !validDeploymentPath(h.Name) || h.Name <= previous {
			return errors.New("invalid or unordered deployed file")
		}
		if count >= deploymentMaxFiles || h.Size < 0 || h.Size > remaining {
			return errors.New("deployed archive exceeds expanded file or byte limits")
		}
		remaining -= h.Size
		previous = h.Name
		if err := visit(h, tr); err != nil {
			return err
		}
		if _, err := io.Copy(io.Discard, tr); err != nil {
			return err
		}
	}
	// Force checksum verification and reject a second, unreviewed archive.
	n, err := io.Copy(io.Discard, stream)
	if err != nil {
		return err
	}
	if n != 0 || input.Len() != 0 || stream.N == 0 {
		return errors.New("invalid deployed archive trailer")
	}
	return nil
}

func deploymentDiff(c DeploymentChange, old, current []byte, budget int) (string, string) {
	if len(old) > diffFileBytes || len(current) > diffFileBytes {
		return "", "oversized"
	}
	if budget == 0 {
		return "", "overbudget"
	}
	if !safeDiffText(c.Path) || !safeDiffText(string(old)) || !safeDiffText(string(current)) {
		return "", "binary"
	}
	from, to := "a/"+c.Path, "b/"+c.Path
	switch c.Kind {
	case "added":
		from = "/dev/null"
	case "deleted":
		to = "/dev/null"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "--- %s\n+++ %s\n", from, to)
	// A single replacement hunk bounds computation linearly, including for
	// repetitive inputs. Keep three common lines on either side for context.
	a, z := diffLines(old), diffLines(current)
	start := 0
	for start < min(len(a), len(z)) && a[start] == z[start] {
		start++
	}
	end := 0
	for end < min(len(a), len(z))-start && a[len(a)-1-end] == z[len(z)-1-end] {
		end++
	}
	left, right := max(0, start-3), max(0, end-3)
	fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", min(left+1, len(a)), len(a)-left-right, min(left+1, len(z)), len(z)-left-right)
	write := func(prefix byte, lines []string) {
		for _, line := range lines {
			b.WriteByte(prefix)
			b.WriteString(line)
			if !strings.HasSuffix(line, "\n") {
				b.WriteString("\n\\ No newline at end of file\n")
			}
		}
	}
	write(' ', a[left:start])
	write('-', a[start:len(a)-end])
	write('+', z[start:len(z)-end])
	write(' ', a[len(a)-end:len(a)-right])
	if b.Len() > budget {
		return "", "overbudget"
	}
	return b.String(), ""
}

func safeDiffText(text string) bool {
	if !utf8.ValidString(text) {
		return false
	}
	for i, r := range text {
		switch r {
		case '\n', '\t':
		case '\r':
			if i+1 == len(text) || text[i+1] != '\n' {
				return false
			}
		default:
			if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
				return false
			}
		}
	}
	return true
}

func diffLines(data []byte) []string {
	lines := strings.SplitAfter(string(data), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
