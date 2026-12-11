package launcher

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWriteInfo(t *testing.T) {
	var output bytes.Buffer
	if err := WriteInfo(&output, "v0.15.0"); err != nil {
		t.Fatal(err)
	}
	want := "{\"protocol\":\"airlock-launcher.v1\",\"version\":\"v0.15.0\",\"recoveryProtocol\":\"airlock-source-recovery.v1\"}\n"
	if output.String() != want {
		t.Fatalf("machine output %q", output.String())
	}
}

func TestCheckMinimum(t *testing.T) {
	for _, tc := range []struct {
		minimum, version string
		want             bool
	}{
		{"v0.15.0", "v0.14.0", false}, {"v0.15.0", "v0.15.0", true}, {"v0.14.0", "v0.15.0", true}, {"v0.15.0", "v0.16.0", true}, {"v0.16.0", "v0.15.0", false},
		{"v0.15.0", "v0.15.0-rc.1", false}, {"v0.15.0-rc.1", "v0.15.0", true}, {"", "v0.15.0", false}, {"0.15.0", "v0.15.0", false}, {"bad", "v0.15.0", false},
	} {
		t.Run(tc.minimum+"/"+tc.version, func(t *testing.T) {
			if err := CheckMinimum(&tc.minimum, tc.version); (err == nil) != tc.want {
				t.Fatal(err)
			}
		})
	}
	if err := CheckMinimum(nil, ""); err != nil {
		t.Fatal(err)
	}
}

func TestMetadataPresence(t *testing.T) {
	for _, body := range []string{`{"minimumLauncherVersion":"v0.15.0","minimumLauncherVersion":"v0.15.0"}`, `{"minimumLauncherVersion":"v0.15.0","minimum_launcher_version":"v0.15.0"}`, `{} {}`} {
		if _, err := ParseRequirement([]byte(body)); err == nil {
			t.Fatalf("accepted ambiguous metadata %s", body)
		}
	}
	for _, tc := range []struct {
		body           string
		valid, present bool
	}{
		{`{}`, true, false}, {`{"minimumLauncherVersion":"v0.15.0"}`, true, true}, {`{"minimum_launcher_version":"v0.14.0"}`, true, true},
		{`{"minimumLauncherVersion":""}`, false, true}, {`{"minimumLauncherVersion":null}`, false, true}, {`{"minimumLauncherVersion":42}`, false, true}, {`[]`, false, false}, {`{"minimumLauncherVersion":"v0.15"}`, false, true},
	} {
		t.Run(tc.body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" {
					t.Error("metadata sent credentials")
				}
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			req, err := Fetch(t.Context(), server.URL)
			if (err == nil) != tc.valid {
				t.Fatalf("%v", err)
			}
			if tc.valid && (req.Minimum != nil) != tc.present {
				t.Fatal("presence lost")
			}
		})
	}
}

func buildProbeFixture(t *testing.T, body string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module "+Import+"\n\ngo 1.26.0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	source := `package main
import("fmt";"os";"time")
func main(){_ = time.Second; if len(os.Args)!=2||os.Args[1]!="launcher-info"||os.Getenv("PATH")!=""{os.Exit(9)};` + body + `}`
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(root, "airlock")
	if runtime.GOOS == "windows" {
		image += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", image, ".")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
	return image
}

func TestProbeAndInvokingIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"current", `fmt.Println("{\"protocol\":\"airlock-launcher.v1\",\"version\":\"v0.15.0\",\"recoveryProtocol\":\"airlock-source-recovery.v1\"}")`, true},
		{"old without probe", `fmt.Println("airlock v0.14.0")`, false},
		{"malformed", `fmt.Println("secret payload not JSON")`, false},
		{"extra output", `fmt.Println("{}\n{}")`, false},
		{"oversized", `for i:=0;i<5000;i++{fmt.Print("x")}`, false},
		{"timeout", `fmt.Print("");time.Sleep(10*time.Second)`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := buildProbeFixture(t, tc.body)
			_, err := Probe(t.Context(), image)
			if (err == nil) != tc.valid {
				t.Fatal(err)
			}
			if err != nil && strings.Contains(err.Error(), "secret payload") {
				t.Fatal("probe payload echoed")
			}
			if tc.name == "old without probe" {
				t.Setenv("PATH", filepath.Dir(image))
				if _, err := Observe(t.Context(), nil, false, image); err != nil {
					t.Fatalf("absent floor probed old launcher: %v", err)
				}
				if _, err := Observe(t.Context(), nil, true, image); err == nil {
					t.Fatal("recovery admitted old launcher without a machine protocol")
				}
			}
		})
	}
	newImage := buildProbeFixture(t, `fmt.Println("{\"protocol\":\"airlock-launcher.v1\",\"version\":\"v0.16.0\",\"recoveryProtocol\":\"airlock-source-recovery.v1\"}")`)
	oldImage := buildProbeFixture(t, `fmt.Println("{\"protocol\":\"airlock-launcher.v1\",\"version\":\"v0.14.0\",\"recoveryProtocol\":\"\"}")`)
	t.Setenv("PATH", filepath.Dir(newImage))
	minimum := "v0.15.0"
	if _, err := Observe(t.Context(), &minimum, false, oldImage); err == nil || !strings.Contains(err.Error(), "separate from PATH") {
		t.Fatalf("invoking/PATH distinction: %v", err)
	}
	// An ordinary direct invocation against a server without a requirement does
	// not inspect either launcher, including one without a machine protocol.
	if _, err := Observe(t.Context(), nil, false, oldImage); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(oldImage))
	if _, err := Observe(t.Context(), nil, true, ""); err == nil {
		t.Fatal("merge accepted launcher without recovery")
	}
	if _, err := Probe(t.Context(), "airlock --ordinary-command"); err == nil {
		t.Fatal("probe accepted ordinary arguments")
	}
	script := filepath.Join(t.TempDir(), "airlock")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Probe(t.Context(), script); err == nil {
		t.Fatal("probe executed non-Go launcher")
	}
}
