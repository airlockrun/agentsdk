package main

import (
	"context"
	"os"
	"strings"

	"github.com/airlockrun/agentsdk/internal/launcher"
)

// Only verified retained recovery creates this context. Its exact CLI protocol
// remains usable independently of the server's ordinary launcher minimum.
type retainedRecoveryContextKey struct{}

func checkLauncher(ctx context.Context, baseURL string) (launcher.Observation, error) {
	if ctx.Value(retainedRecoveryContextKey{}) == true {
		return launcher.Observation{}, nil
	}
	requirement, err := launcher.Fetch(ctx, baseURL)
	if err != nil {
		return launcher.Observation{}, err
	}
	observation, err := launcher.Observe(ctx, requirement.Minimum, false, os.Getenv(launcher.InvokingExecutableEnv))
	if err != nil {
		return observation, err
	}
	if requirement.Minimum != nil {
		err = launcher.Report(ctx, baseURL, observation)
	}
	return observation, err
}

// Command preflight runs before workspace writer admission. The request helpers
// also check the actual selected origin, including internal/direct entrypoints.
func preflightLauncher(args []string) error {
	command, consumed, ok := findPublicCommand(args)
	if !ok {
		return nil
	}
	switch args[0] {
	case "preview", "deploy", "status", "inspect", "start", "stop", "restart", "suspend", "pull":
	case "test":
		remoteTest := len(args) > 1 && (args[1] == "status" || args[1] == "cancel")
		for _, arg := range args[1:] {
			if arg == "--" {
				break
			}
			if strings.HasPrefix(arg, "--") {
				remoteTest = true
			}
		}
		if !remoteTest {
			return nil
		}
	default:
		// Other commands admit through their owning origin/auth/request paths
		// before effects; they do not acquire a workspace writer here.
		return nil
	}
	f := targetFlags{dir: "."}
	var positional []string
	recovery := false
	for i := consumed; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if arg == "--merge" {
			recovery = true
		}
		if definition, ok := optionDefinitions[arg]; ok {
			if definition.Value != "" && i+1 < len(args) {
				i++
				switch arg {
				case "--dir":
					f.dir = args[i]
				case "--url":
					f.url = args[i]
				case "--remote":
					f.remote = args[i]
				case "--agent":
					f.agent = args[i]
				case "--target":
					f.target = args[i]
				}
			}
			continue
		}
		if !strings.HasPrefix(arg, "-") {
			positional = append(positional, arg)
		}
	}
	switch command.Command {
	case "preview", "deploy", "deploy list", "deploy status", "status", "inspect", "start", "stop", "restart", "suspend", "pull", "test":
		if len(positional) > 0 {
			f.dir = positional[0]
		}
	}
	if args[0] == "preview" {
		f.target = "preview"
	}
	if recovery {
		if _, err := launcher.Observe(context.Background(), nil, true, os.Getenv(launcher.InvokingExecutableEnv)); err != nil {
			return err
		}
	}
	selected, err := selectDeployment(f)
	if err != nil {
		return err
	}
	_, err = checkLauncher(context.Background(), selected.baseURL)
	return err
}
