package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"time"

	airlockv1 "github.com/airlockrun/agentsdk/internal/airlockv1"
)

func cmdLogs(args []string) error {
	if len(args) == 0 {
		return errors.New("logs requires run RUN_ID, build BUILD_ID or runtime --target TARGET --build BUILD_ID")
	}
	switch args[0] {
	case "run":
		return cmdOperation("logs", args[1:])
	case "build":
		if len(args) < 2 || !deployUUIDRe.MatchString(args[1]) {
			return errors.New("logs build requires one build UUID")
		}
		f, positional, err := parseTargetFlags(args[2:])
		if err != nil {
			return err
		}
		if len(positional) != 0 || f.wait || f.revision != "" {
			return errors.New("logs build is a snapshot; use deploy status --build UUID --logs --wait to wait")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		ctx, cancel := context.WithTimeout(ctx, f.timeout)
		defer cancel()
		return runDeployBuilds(ctx, "status", deployBuildFlags{dir: f.dir, remote: f.remote, url: f.url, agent: f.agent, target: f.target, build: strings.ToLower(args[1]), logs: true, json: f.json, timeout: f.timeout}, time.Second)
	case "runtime":
		return cmdRuntimeLogs(args[1:])
	default:
		// A run UUID selects the established run-log command, never a build or
		// the deployment's current process. The shorthand is an explicit CLI contract.
		return cmdOperation("logs", args)
	}
}

func cmdRuntimeLogs(args []string) error {
	build, attempt := "", ""
	var selection []string
	for i := 0; i < len(args); i++ {
		if args[i] != "--build" && args[i] != "--attempt" {
			selection = append(selection, args[i])
			continue
		}
		key := args[i]
		i++
		if i >= len(args) || !deployUUIDRe.MatchString(args[i]) {
			return fmt.Errorf("%s requires a UUID", key)
		}
		if key == "--build" {
			if build != "" {
				return errors.New("duplicate --build")
			}
			build = strings.ToLower(args[i])
		} else {
			if attempt != "" {
				return errors.New("duplicate --attempt")
			}
			attempt = strings.ToLower(args[i])
		}
	}
	f, positional, err := parseTargetFlags(selection)
	if err != nil {
		return err
	}
	if len(positional) > 0 || f.wait || f.revision != "" || f.target == "" || build == "" {
		return errors.New("logs runtime requires explicit --target and --build; --attempt selects payload, no --wait or positional IDs")
	}
	if os.Getenv("AIRLOCK_INTEGRATION_TOKEN") != "" {
		return errors.New("runtime logs are unavailable with a codegen integration token")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()
	s, err := resolveDeployment(ctx, f, false)
	if err != nil {
		return err
	}
	setSelectedContext(s)
	path := s.path("/builds/" + url.PathEscape(build) + "/runtime-logs")
	if attempt != "" {
		path += "?attempt=" + url.QueryEscape(attempt)
	}
	var response airlockv1.GetRuntimeLogsResponse
	if err := doProto(ctx, s.baseURL, http.MethodGet, path, s.token, nil, &response); err != nil {
		return fmt.Errorf("read runtime logs: %w", err)
	}
	if len(response.Attempts) > 100 {
		return errors.New("runtime log response exceeds attempt bound")
	}
	selected := false
	for _, item := range response.Attempts {
		if item.BuildId != build || item.AppId != s.app.AgentID || !deployUUIDRe.MatchString(item.AttemptId) {
			return errors.New("runtime log response does not match the requested build")
		}
		if item.AttemptId == attempt {
			selected = true
		}
	}
	if response.Payload != nil && (attempt == "" || !selected) {
		return errors.New("runtime log payload requires an explicit attempt")
	}
	if f.json {
		return writeProtoData(&response)
	}
	s.printHeading()
	if response.Classification != "" {
		fmt.Printf("Runtime logs: %s\n", safeTableCell(response.Classification))
	}
	for _, item := range response.Attempts {
		if attempt != "" && item.AttemptId != attempt {
			continue
		}
		fmt.Printf("Attempt: %s\nBuild: %s\nRuntime: %s\nRole: %s\nStatus: %s\nImage: %s\nIncarnation: %s / %s\nExpires: %s\nBytes: %d\nTruncated: %t\n", item.AttemptId, item.BuildId, safeTableCell(item.RuntimeId), safeTableCell(item.Role), safeTableCell(item.Status), safeTableCell(item.ImageRef), safeTableCell(item.Backend), safeTableCell(item.IncarnationId), buildTime(item.ExpiresAt), item.SizeBytes, item.Truncated)
		fmt.Printf("App: %s\nActivation: %s\nRuntime generation: %d\nSource ref: %s\n", item.AppId, safeTableCell(item.ActivationId), item.RuntimeGeneration, safeTableCell(item.SourceRef))
		if item.Host != "" {
			fmt.Printf("Backend location: %s / %s\n", safeTableCell(item.Host), safeTableCell(item.Namespace))
		}
		if item.PodUid != "" {
			fmt.Printf("Pod: %s / %s / %s / %s (restart %d)\n", safeTableCell(item.Host), safeTableCell(item.Namespace), safeTableCell(item.PodUid), safeTableCell(item.ContainerName), item.RestartCount)
		}
	}
	if p := response.Payload; p != nil {
		if p.ExitCode != nil {
			fmt.Printf("Exit code: %d\n", *p.ExitCode)
		}
		if p.OomKilled != nil {
			fmt.Printf("OOM killed: %t\n", *p.OomKilled)
		}
		fmt.Printf("[Runtime stdout]\n%s\n[Runtime stderr]\n%s\n", p.Stdout, p.Stderr)
	} else if len(response.Attempts) == 0 {
		fmt.Println("No retained runtime-log attempts for this build.")
	}
	return nil
}
