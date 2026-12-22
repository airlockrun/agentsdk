package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/airlockrun/agentsdk/internal/launcher"
	"github.com/airlockrun/agentsdk/sourcebundle"
)

func lockSourceWriter(dir string) (*sourcebundle.SourceSync, error) {
	sync, err := sourcebundle.OpenSourceSync(dir)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"journal.json", "executable.json"} {
		if _, err := os.Lstat(filepath.Join(sync.Area, name)); !errors.Is(err, os.ErrNotExist) {
			sync.Close()
			if err != nil {
				return nil, err
			}
			return nil, errors.New("pending source synchronization requires explicit airlock recover; ordinary commands cannot change source or binding")
		}
	}
	return sync, nil
}

func cmdPullCLI(args []string) error {
	flags, positional, err := parseSourceFlags(args, true)
	if err != nil {
		return err
	}
	if !flags.merge {
		return cmdPull(args)
	}
	if err := requireTarget(flags.target); err != nil {
		return err
	}
	if len(positional) > 1 {
		return errors.New("pull takes at most one positional argument: the agent repo directory")
	}
	dir := "."
	if len(positional) == 1 {
		dir = positional[0]
	}
	if _, err := launcher.Observe(context.Background(), nil, true, os.Getenv(launcher.InvokingExecutableEnv)); err != nil {
		return err
	}
	selected, err := selectDeployment(targetFlags{dir: dir, url: flags.url, remote: flags.remote, agent: flags.agent, target: flags.target})
	if err != nil {
		return err
	}
	if _, err := checkLauncher(context.Background(), selected.baseURL); err != nil {
		return err
	}
	sync, err := lockSourceWriter(dir)
	if err != nil {
		return err
	}
	defer sync.Close()
	return cmdPullMergeLocked(context.Background(), dir, flags, sync)
}

// Command admission covers local generation and commands whose target
// observation/submission can save source provenance or preview selection.
// Pull/recovery admit a journal directly. Build shares source access with
// nested runtime staging and serializes generation under its build lock.
func lockWorkspaceCommand(args []string) (*sourcebundle.SourceSync, error) {
	command, consumed, ok := findPublicCommand(args)
	if !ok {
		return nil, nil
	}
	switch args[0] {
	case "version", "login", "logout", "init", "clone", "pull", "build":
		return nil, nil
	}
	dir := "."
	var positional []string
	for i := consumed; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if definition, ok := optionDefinitions[arg]; ok {
			if definition.Value != "" && i+1 < len(args) {
				i++
				if arg == "--dir" {
					dir = args[i]
				}
			}
			continue
		}
		if !strings.HasPrefix(arg, "-") {
			positional = append(positional, arg)
		}
	}
	switch command.Command {
	case "test", "update", "preview", "deploy", "deploy list", "deploy status", "status", "inspect", "start", "stop", "restart", "suspend":
		if len(positional) > 0 {
			dir = positional[0]
		}
	}
	switch args[0] {
	case "test", "update", "toolchain", "preview", "deploy", "status", "inspect", "start", "stop", "restart", "suspend", "remote":
		return lockSourceWriter(dir)
	default:
		return nil, checkSourceRecovery(dir)
	}
}

func checkSourceRecovery(dir string) error {
	for _, name := range []string{"journal.json", "executable.json"} {
		if _, err := os.Lstat(filepath.Join(dir, ".airlock/local/source-sync", name)); err == nil {
			return errors.New("pending source synchronization requires explicit airlock recover before ordinary commands")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
