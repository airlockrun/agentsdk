// Package launcher implements advisory launcher compatibility, not authorization.
package launcher

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

const (
	Command               = "launcher-info"
	FirstVersion          = "v0.15.0"
	Protocol              = "airlock-launcher.v1"
	RecoveryProtocol      = "airlock-source-recovery.v1"
	Import                = "github.com/airlockrun/agentsdk/cmd/airlock"
	InvokingExecutableEnv = "AIRLOCK_INVOKING_LAUNCHER"
	MetadataPath          = "/.well-known/airlock-agent-sdk"
	VersionHeader         = "Airlock-Launcher-Version"
	InvokingVersionHeader = "Airlock-Invoking-Launcher-Version"
)

type Info struct {
	Protocol         string `json:"protocol"`
	Version          string `json:"version"`
	RecoveryProtocol string `json:"recoveryProtocol"`
}

func WriteInfo(w io.Writer, version string) error {
	return json.NewEncoder(w).Encode(Info{Protocol, version, RecoveryProtocol})
}

func UpdateGuidance(version string) string {
	if validVersion(version) && semver.Compare(version, FirstVersion) < 0 {
		version = FirstVersion
	}
	return fmt.Sprintf("install/update the global launcher (the required release must be published):\n  go install %s@%s\nEnsure the Go install bin directory is on PATH; check with airlock launcher-info. No automatic update was attempted.", Import, version)
}

func validVersion(version string) bool {
	return semver.IsValid(version) && semver.Canonical(version) == version
}

// CheckMinimum treats an absent requirement as no server-imposed version floor.
// A declared requirement must be a complete canonical semantic version.
func CheckMinimum(minimum *string, version string) error {
	if minimum == nil {
		return nil
	}
	if !validVersion(*minimum) {
		return errors.New("Airlock declared an invalid minimum launcher version; the server operator must correct SDK metadata")
	}
	if !validVersion(version) || semver.Compare(version, *minimum) < 0 {
		return fmt.Errorf("launcher version %q does not satisfy server minimum %s; %s", version, *minimum, UpdateGuidance(*minimum))
	}
	return nil
}

type Observation struct {
	Installed     Info
	InstalledPath string
	Invoking      *Info
	InvokingPath  string
}

func (o Observation) Headers(h http.Header) {
	if o.Installed.Version != "" {
		h.Set(VersionHeader, o.Installed.Version)
	}
	if o.Invoking != nil {
		h.Set(InvokingVersionHeader, o.Invoking.Version)
	}
}

// Probe executes only a validated Go launcher image with the reserved fixed
// argument. It does not depend on a working directory, module file or Go tool.
func Probe(ctx context.Context, path string) (Info, error) {
	var info Info
	if !filepath.IsAbs(path) {
		return info, errors.New("launcher executable path is not absolute")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return info, errors.New("cannot resolve launcher executable")
	}
	st, err := os.Stat(resolved)
	if err != nil || !st.Mode().IsRegular() {
		return info, errors.New("launcher executable is not a regular file")
	}
	build, err := buildinfo.ReadFile(resolved)
	if err != nil || build.Path != Import {
		return info, errors.New("resolved executable is not the Airlock Go launcher")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, resolved, Command)
	cmd.WaitDelay = time.Second
	cmd.Env = []string{"PATH="}
	// An empty directory prevents accidental module-dependent delegation by an
	// incompatible launcher. The reserved command carries no user arguments.
	cmd.Dir = filepath.Dir(resolved)
	var output boundedBuffer
	cmd.Stdout = &output
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return info, errors.New("launcher machine probe failed or timed out")
	}
	if output.overflow {
		return info, errors.New("launcher machine probe exceeded output limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(output.Bytes()))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&info) != nil || decoder.Decode(new(any)) != io.EOF || info.Protocol != Protocol || !validVersion(info.Version) {
		return Info{}, errors.New("launcher machine probe returned an unsupported or malformed response")
	}
	return info, nil
}

type boundedBuffer struct {
	bytes.Buffer
	overflow bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.Len()+n > 4096 {
		b.overflow = true
		return n, nil
	}
	_, _ = b.Buffer.Write(p)
	return n, nil
}

func Observe(ctx context.Context, minimum *string, recovery bool, invokingPath string) (Observation, error) {
	var o Observation
	if minimum != nil && !validVersion(*minimum) {
		return o, errors.New("Airlock declared an invalid minimum launcher version; the server operator must correct SDK metadata")
	}
	if minimum == nil && !recovery {
		return o, nil
	}
	guidanceVersion := FirstVersion
	if minimum != nil {
		guidanceVersion = *minimum
	}
	path, err := exec.LookPath("airlock")
	if err == nil {
		path, err = filepath.Abs(path)
	}
	if err != nil {
		return o, fmt.Errorf("no installed airlock launcher on PATH; %s", UpdateGuidance(guidanceVersion))
	}
	o.InstalledPath = path
	o.Installed, err = Probe(ctx, path)
	if err != nil {
		return o, fmt.Errorf("installed PATH launcher %q cannot be verified: %w; %s", path, err, UpdateGuidance(guidanceVersion))
	}
	if err := CheckMinimum(minimum, o.Installed.Version); err != nil {
		return o, fmt.Errorf("installed PATH launcher %q: %w", path, err)
	}
	if recovery && o.Installed.RecoveryProtocol != RecoveryProtocol {
		return o, fmt.Errorf("installed PATH launcher does not support retained source recovery; %s", UpdateGuidance(guidanceVersion))
	}
	if invoked := invokingPath; invoked != "" {
		i, err := Probe(ctx, invoked)
		if err != nil {
			return o, fmt.Errorf("invoking launcher %q cannot be verified: %w; %s", invoked, err, UpdateGuidance(guidanceVersion))
		}
		if err := CheckMinimum(minimum, i.Version); err != nil {
			return o, fmt.Errorf("invoking launcher %q (separate from PATH launcher %q): %w", invoked, path, err)
		}
		if recovery && i.RecoveryProtocol != RecoveryProtocol {
			return o, fmt.Errorf("invoking launcher lacks retained source recovery; %s", UpdateGuidance(guidanceVersion))
		}
		o.Invoking, o.InvokingPath = &i, invoked
	}
	return o, nil
}

// Requirement uses a pointer to distinguish absence from a declared empty value.
type Requirement struct {
	Minimum *string `json:"minimumLauncherVersion"`
}

func Fetch(ctx context.Context, baseURL string) (Requirement, error) {
	return fetch(ctx, baseURL, Observation{})
}

func Report(ctx context.Context, baseURL string, observation Observation) error {
	requirement, err := fetch(ctx, baseURL, observation)
	if err != nil {
		return err
	}
	if err := CheckMinimum(requirement.Minimum, observation.Installed.Version); err != nil {
		return err
	}
	if observation.Invoking != nil {
		return CheckMinimum(requirement.Minimum, observation.Invoking.Version)
	}
	return nil
}

func fetch(ctx context.Context, baseURL string, observation Observation) (Requirement, error) {
	var requirement Requirement
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+MetadataPath, nil)
	if err != nil || req.URL.User != nil || req.URL.RawQuery != "" || req.URL.Fragment != "" || req.URL.Host == "" || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return requirement, errors.New("invalid Airlock compatibility metadata origin")
	}
	observation.Headers(req.Header)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("compatibility metadata redirects are not permitted")
	}}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return requirement, fmt.Errorf("read Airlock launcher compatibility metadata: %w", ctx.Err())
		}
		return requirement, errors.New("cannot read Airlock launcher compatibility metadata")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return requirement, fmt.Errorf("Airlock launcher metadata returned HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil && ctx.Err() != nil {
		return requirement, fmt.Errorf("read Airlock launcher compatibility metadata: %w", ctx.Err())
	}
	if err != nil || len(b) > 65536 {
		return requirement, errors.New("cannot read bounded Airlock launcher metadata")
	}
	// Accept proto's camelCase JSON and its canonical snake_case spelling.
	return ParseRequirement(b)
}

func ParseRequirement(b []byte) (Requirement, error) {
	var requirement Requirement
	decoder := json.NewDecoder(bytes.NewReader(b))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return requirement, errors.New("malformed Airlock launcher metadata")
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return requirement, errors.New("malformed Airlock launcher metadata")
		}
		var raw json.RawMessage
		if decoder.Decode(&raw) != nil {
			return requirement, errors.New("malformed Airlock launcher metadata")
		}
		if key == "minimumLauncherVersion" || key == "minimum_launcher_version" {
			if requirement.Minimum != nil {
				return requirement, errors.New("duplicate minimum launcher version in Airlock metadata")
			}
			var value string
			if string(raw) == "null" || json.Unmarshal(raw, &value) != nil {
				return requirement, errors.New("invalid declared minimum launcher version in Airlock metadata")
			}
			requirement.Minimum = &value
		}
	}
	if closing, err := decoder.Token(); err != nil || closing != json.Delim('}') || decoder.Decode(new(any)) != io.EOF {
		return requirement, errors.New("malformed Airlock launcher metadata")
	}
	if requirement.Minimum != nil && !validVersion(*requirement.Minimum) {
		return requirement, errors.New("Airlock declared an invalid minimum launcher version; the server operator must correct SDK metadata")
	}
	return requirement, nil
}
