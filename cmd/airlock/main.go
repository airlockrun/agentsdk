// Command airlock bootstraps and dispatches the repository-pinned Air CLI.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/airlockrun/agentsdk"
	airlockv1 "github.com/airlockrun/agentsdk/internal/airlockv1"
	"github.com/airlockrun/agentsdk/internal/bootstrap"
	"github.com/airlockrun/agentsdk/internal/launcher"
	"github.com/airlockrun/agentsdk/sourcebundle"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
	"google.golang.org/protobuf/encoding/protojson"
)

const sdkInfoPath = "/.well-known/airlock-agent-sdk"

var (
	httpClient    = &http.Client{Timeout: 30 * time.Second}
	execute       = executeCommand
	executeOutput = executeCommandOutput
	loadInfo      = fetchSDKInfo
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "airlock: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 && args[0] == launcher.Command {
		if len(args) != 1 {
			return errors.New("launcher-info takes no arguments")
		}
		return launcher.WriteInfo(os.Stdout, "v"+agentsdk.Version)
	}
	if len(args) > 0 && args[0] == "-C" {
		if len(args) < 3 {
			return errors.New("-C requires a directory and command")
		}
		previous, err := os.Getwd()
		if err != nil {
			return err
		}
		if err := os.Chdir(args[1]); err != nil {
			return err
		}
		defer os.Chdir(previous)
		return run(args[2:])
	}
	if len(args) == 0 {
		usage(os.Stderr)
		return errors.New("no subcommand given")
	}
	switch args[0] {
	case "-h", "--help", "help":
		if args[0] == "help" && len(args) > 1 && args[1] != "recover" {
			return delegate(args)
		}
		usage(os.Stdout)
		return nil
	case "--version", "version":
		fmt.Printf("airlock v%s\n", agentsdk.Version)
		return nil
	case "init":
		return cmdInit(args[1:])
	case "clone":
		return cmdClone(args[1:])
	case "recover":
		return recoverSource(args[1:])
	default:
		return delegate(args)
	}
}

func usage(w io.Writer) {
	fmt.Fprintf(w, `airlock v%s - bootstrap the repository-pinned Air CLI

Usage:
  airlock launcher-info       local machine-readable launcher/recovery protocol
  airlock init <dir> --url <url>
  airlock clone <agent> --url <url> <dir> --target <name> [--remote <name>]
  airlock recover [DIR] [--resolve] [--restart] [--timeout DURATION]
  airlock <command> [args...]   use the repository-pinned CLI

Recovery is explicit and independent of go.mod. One exact CLI executable and
original backups are retained in .airlock/local/source-sync until safe completion.
Unresolved or retired user data never auto-expires. Run recover --status to inspect.
`, agentsdk.Version)
}

func cmdInit(args []string) error {
	positional, flags, err := parseArgs(args, map[string]bool{"url": true})
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return errors.New("init requires exactly one argument: the target directory")
	}
	baseURL, err := validateBaseURL(flags["url"])
	if err != nil {
		return err
	}
	dir := positional[0]
	if err := prepareTool(dir, baseURL); err != nil {
		return err
	}
	output, runErr := executeOutput(dir, "go", "tool", "air", "init", ".", "--url", baseURL)
	_, outputErr := io.WriteString(os.Stdout, rewriteInitOutput(output, dir))
	return errors.Join(runErr, outputErr)
}

func rewriteInitOutput(output, dir string) string {
	output = strings.Replace(output, " in .\n", " in "+dir+"\n", 1)
	return strings.Replace(output, "\n  cd .\n", "\n  cd "+dir+"\n", 1)
}

func cmdClone(args []string) error {
	positional, flags, err := parseArgs(args, map[string]bool{"url": true, "remote": true, "target": true})
	if err != nil {
		return err
	}
	if len(positional) != 2 {
		return errors.New("clone requires an agent slug-or-id and destination directory")
	}
	if flags["target"] == "" {
		flags["target"] = "production"
	}
	if strings.ContainsAny(flags["target"], "/\\?# \t\r\n") {
		return errors.New("clone requires a valid deployment target")
	}
	baseURL, err := validateBaseURL(flags["url"])
	if err != nil {
		return err
	}
	dir := positional[1]
	if err := prepareTool(dir, baseURL); err != nil {
		return err
	}
	if err := execute(dir, "go", "tool", "air", "login", baseURL, "--wait"); err != nil {
		return err
	}
	toolArgs := []string{"tool", "air", "clone", positional[0], ".", "--url", baseURL, "--target", flags["target"]}
	if flags["remote"] != "" {
		toolArgs = append(toolArgs, "--remote", flags["remote"])
	}
	return execute(dir, "go", toolArgs...)
}

func parseArgs(args []string, allowed map[string]bool) ([]string, map[string]string, error) {
	flags := make(map[string]string)
	var positional []string
	for i := 0; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "--") {
			positional = append(positional, args[i])
			continue
		}
		key := strings.TrimPrefix(args[i], "--")
		if !allowed[key] {
			return nil, nil, fmt.Errorf("unknown flag --%s", key)
		}
		if _, exists := flags[key]; exists {
			return nil, nil, fmt.Errorf("duplicate flag --%s", key)
		}
		if i+1 >= len(args) {
			return nil, nil, fmt.Errorf("flag --%s needs a value", key)
		}
		i++
		flags[key] = args[i]
	}
	return positional, flags, nil
}

func validateBaseURL(value string) (string, error) {
	if value == "" {
		return "", errors.New("--url is required")
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("invalid Airlock URL %q: use an http or https base URL", value)
	}
	return strings.TrimRight(value, "/"), nil
}

func prepareTool(dir, baseURL string) error {
	if pending, err := sourceRecoveryPending(dir); err != nil {
		return err
	} else if pending {
		return errors.New("destination has pending source recovery; run airlock recover there explicitly before initialization or clone")
	}
	info, err := loadInfo(context.Background(), baseURL)
	if err != nil {
		return err
	}
	if err := launcher.CheckMinimum(info.MinimumLauncherVersion, "v"+agentsdk.Version); err != nil {
		return fmt.Errorf("invoking launcher: %w", err)
	}
	if info.MinimumLauncherVersion != nil {
		observation, err := launcher.Observe(context.Background(), info.MinimumLauncherVersion, false, "")
		if err != nil {
			return err
		}
		self := launcher.Info{Protocol: launcher.Protocol, Version: "v" + agentsdk.Version, RecoveryProtocol: launcher.RecoveryProtocol}
		observation.Invoking = &self
		if err := launcher.Report(context.Background(), baseURL, observation); err != nil {
			return err
		}
	}
	version := "v" + strings.TrimPrefix(info.GetVersion(), "v")
	if !semver.IsValid(version) {
		return fmt.Errorf("Airlock returned invalid Agent SDK version %q", info.GetVersion())
	}
	if info.GetCommandImport() != bootstrap.ToolImport {
		return fmt.Errorf("Airlock returned unsupported Air CLI import %q; update the global launcher:\n  go install github.com/airlockrun/agentsdk/cmd/airlock@%s", info.GetCommandImport(), version)
	}
	if _, err := bootstrap.EnsureDir(dir); err != nil {
		return err
	}
	writer, err := sourcebundle.OpenSourceSync(dir)
	if err != nil {
		return err
	}
	defer writer.Close()
	if pending, err := sourceRecoveryPending(dir); err != nil {
		return err
	} else if pending {
		return errors.New("destination requires explicit airlock recover before tool selection")
	}
	if err := bootstrap.InitializeDir(dir, version); err != nil {
		return err
	}
	if err := execute(dir, "go", "get", "-tool", bootstrap.ToolImport+"@"+version); err != nil {
		return fmt.Errorf("select Air CLI %s: %w", version, err)
	}
	isBootstrap, err := bootstrap.EnsureDir(dir)
	if err != nil {
		return err
	}
	if !isBootstrap {
		return errors.New("go get did not produce an Airlock bootstrap module")
	}
	return nil
}

func fetchSDKInfo(ctx context.Context, baseURL string) (*airlockv1.GetAgentSDKInfoResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+sdkInfoPath, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("read Airlock SDK metadata: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read Airlock SDK metadata: %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil {
		return nil, fmt.Errorf("read Airlock SDK metadata: %w", err)
	}
	if len(body) > 65536 {
		return nil, errors.New("Airlock SDK metadata exceeds byte limit")
	}
	if _, err := launcher.ParseRequirement(body); err != nil {
		return nil, err
	}
	var info airlockv1.GetAgentSDKInfoResponse
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, &info); err != nil {
		return nil, errors.New("decode Airlock SDK metadata: invalid response")
	}
	return &info, nil
}

func delegate(args []string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	for i, arg := range args {
		var dir string
		if arg == "--dir" && i+1 < len(args) {
			dir = args[i+1]
		}
		if strings.HasPrefix(arg, "--dir=") {
			dir = strings.TrimPrefix(arg, "--dir=")
		}
		if args[0] == "pull" && i == 1 && !strings.HasPrefix(arg, "-") {
			dir = arg
		}
		if dir != "" {
			if pending, err := sourceRecoveryPending(dir); err != nil {
				return err
			} else if pending {
				return fmt.Errorf("source recovery is pending in %s; use airlock recover %q explicitly", dir, dir)
			}
		}
	}
	modPath, err := findGoMod(cwd)
	if err != nil {
		return err
	}
	body, err := os.ReadFile(modPath)
	if err != nil {
		return err
	}
	mf, err := modfile.Parse(modPath, body, nil)
	if err != nil {
		return fmt.Errorf("invalid %s; fix this file before running ordinary airlock commands (no automatic repair): %w", modPath, err)
	}
	for _, tool := range mf.Tool {
		if tool.Path == bootstrap.ToolImport {
			return execute(cwd, "go", append([]string{"tool", "air"}, args...)...)
		}
	}
	return fmt.Errorf("%s does not declare tool %s; outside an agent repo, airlock supports only init and clone", modPath, bootstrap.ToolImport)
}

func findGoMod(dir string) (string, error) {
	for {
		if pending, err := sourceRecoveryPending(dir); err != nil {
			return "", err
		} else if pending {
			return "", fmt.Errorf("source synchronization recovery is pending in %s; run airlock recover %q explicitly before ordinary commands; do not remove originals", dir, dir)
		}
		path := filepath.Join(dir, "go.mod")
		if _, err := os.Stat(path); err == nil {
			return path, nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
		if _, err := os.Lstat(filepath.Join(dir, ".airlock")); err == nil {
			return "", fmt.Errorf("%s has no go.mod; an agent repository with a valid go.mod is required; refusing to use an enclosing repository", dir)
		} else if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("not in an agent repository; airlock supports only init and clone here")
		}
		dir = parent
	}
}

func executeCommand(dir, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	if err := setInvokingLauncher(cmd); err != nil {
		return err
	}
	cmd.Dir = dir
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func executeCommandOutput(dir, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	if err := setInvokingLauncher(cmd); err != nil {
		return "", err
	}
	cmd.Dir = dir
	cmd.Stdin = os.Stdin
	cmd.Stderr = os.Stderr
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	return stdout.String(), err
}

func setInvokingLauncher(cmd *exec.Cmd) error {
	image, err := os.Executable()
	if err != nil {
		return err
	}
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, launcher.InvokingExecutableEnv+"=") {
			cmd.Env = append(cmd.Env, value)
		}
	}
	cmd.Env = append(cmd.Env, launcher.InvokingExecutableEnv+"="+image)
	return nil
}
