package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	airlockv1 "github.com/airlockrun/agentsdk/internal/airlockv1"
	"github.com/airlockrun/agentsdk/internal/bootstrap"
	"github.com/airlockrun/agentsdk/sourcebundle"
	"github.com/airlockrun/agentsdk/wire"
)

type sourceMetadata struct {
	ETag       string
	State      string
	Projection string
	Revision   string
	Generation string
}

type sourceFlags struct {
	url     string
	remote  string
	agent   string
	force   bool
	merge   bool
	resolve bool
	restart bool
	timeout time.Duration
	target  string
}

func cmdClone(args []string) (retErr error) {
	f, positional, err := parseSourceFlags(args, false)
	if err != nil {
		return err
	}
	if f.agent != "" {
		return errors.New("clone takes its agent slug-or-id as the first positional argument, not --agent")
	}
	if len(positional) != 2 {
		return errors.New("clone requires an agent slug-or-id and destination directory")
	}
	f.target = defaultTarget(f.target)
	if err := requireTarget(f.target); err != nil {
		return err
	}
	baseURL, remoteName, err := resolveSourceAirlock(".", f, false)
	if err != nil {
		return err
	}
	ctx := context.Background()
	token, err := accessTokenForURL(ctx, baseURL)
	if err != nil {
		return err
	}
	target, err := resolveAgentTarget(ctx, baseURL, token, positional[0], remoteName, agentRemoteBinding{})
	if err != nil {
		return err
	}
	selected := selectedDeployment{flags: targetFlags{target: f.target}, app: target, baseURL: baseURL, token: token, remoteName: remoteName}
	if f.target == "preview" {
		current, _, err := loadAgentBinding(".")
		if err != nil {
			return err
		}
		bound, _ := current.remote(remoteName)
		if normalizeBaseURL(bound.AirlockURL) != baseURL {
			return errors.New("clone preview requires the selected remote; use a concrete target name to clone another preview")
		}
		ref, ok := bound.Previews[target.AgentID]
		if !ok {
			return errors.New("this remote/app has no selected preview; run air preview first")
		}
		selected.app.Previews = bound.Previews
		selected.selector = ref.DeploymentID
	}
	if err := selected.refresh(ctx, http.MethodGet); err != nil {
		return err
	}
	dst := positional[1]
	_, statErr := os.Stat(dst)
	createdDst := os.IsNotExist(statErr)
	if statErr != nil && !createdDst {
		return statErr
	}
	isBootstrap, err := bootstrap.EnsureDir(dst)
	if err != nil {
		return err
	}
	writer, err := lockSourceWriter(dst)
	if err != nil {
		return err
	}
	defer writer.Close()
	// Revalidate after taking the shared lock; a cooperating initializer can
	// have completed between the initial destination check and lock admission.
	isBootstrap, err = bootstrap.EnsureDir(dst)
	if err != nil {
		return err
	}
	var bootstrapFiles map[string][]byte
	if isBootstrap {
		bootstrapFiles, err = snapshotBootstrapFiles(dst)
		if err != nil {
			return err
		}
	}
	cloneComplete := false
	defer func() {
		if cloneComplete || writer.Journal.ID != "" {
			return
		}
		var cleanupErr error
		switch {
		case isBootstrap:
			cleanupErr = restoreBootstrapFiles(dst, bootstrapFiles)
		case createdDst:
			cleanupErr = restoreBootstrapFiles(dst, nil)
		}
		if cleanupErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("restore clone destination: %w", cleanupErr))
		}
	}()
	tmp, metadata, err := downloadSource(ctx, baseURL, token, selected.path("/source"))
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	target.AirlockURL = baseURL
	target.Targets = map[string]targetSourceBinding{selected.info.Id: {Name: selected.info.Name, OwnerUserID: selected.info.OwnerUserId, SourceETag: metadata.ETag, SourceState: metadata.State, SourceProjection: metadata.Projection}}
	binding := agentBinding{}
	binding.SourceBase = workspaceSourceBase{Origin: baseURL, RuntimeID: selected.info.Id, RevisionID: metadata.Revision}
	binding.putRemote(remoteName, target)
	if metadata.Projection != "" {
		local, err := sourcebundle.DeploymentDigest(dst)
		if err != nil {
			return err
		}
		if err := applyDownloadedSource(writer, tmp, sourcebundle.SyncState{State: local, ProjectionVersion: sourcebundle.DeploymentVersion}, metadata, binding); err != nil {
			return fmt.Errorf("write cloned deployment: %w", err)
		}
	} else {
		if err := sourcebundle.Mirror(tmp, dst); err != nil {
			return fmt.Errorf("write cloned source: %w", err)
		}
		if err := writeAgentBinding(dst, binding); err != nil {
			return err
		}
	}
	cloneComplete = true
	selected.flags.dir = dst
	setSelectedContext(selected)
	setResult(map[string]string{"appId": target.AgentID, "app": target.Slug, "directory": dst, "origin": baseURL}, "completed")
	selected.printHeading()
	fmt.Printf("Source cloned into %s\n", safeTableCell(dst))
	return nil
}

func snapshotBootstrapFiles(dir string) (map[string][]byte, error) {
	files := make(map[string][]byte)
	for _, name := range []string{"go.mod", "go.sum"} {
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			if os.IsNotExist(err) && name == "go.sum" {
				continue
			}
			return nil, fmt.Errorf("read bootstrap %s: %w", name, err)
		}
		files[name] = body
	}
	return files, nil
}

func restoreBootstrapFiles(dir string, files map[string][]byte) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		// Keep the stable lock inode and any unexpected metadata. Removing a
		// held lock permits a successor to create a different unlocked inode.
		if entry.Name() == ".airlock" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func cmdPull(args []string) error {
	f, positional, err := parseSourceFlags(args, true)
	if err != nil {
		return err
	}
	if err := requireTarget(f.target); err != nil {
		return err
	}
	dir := "."
	if len(positional) > 1 {
		return errors.New("pull takes at most one positional argument: the agent repo directory")
	}
	if len(positional) == 1 {
		dir = positional[0]
	}
	if f.merge {
		return cmdPullMerge(dir, f)
	}
	selected, err := selectDeployment(targetFlags{dir: dir, url: f.url, remote: f.remote, agent: f.agent, target: f.target})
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
	ctx := context.Background()
	selected, err = resolveDeployment(ctx, targetFlags{dir: dir, url: f.url, remote: f.remote, agent: f.agent, target: f.target}, false)
	if err != nil {
		return err
	}
	setSelectedContext(selected)
	if invocationOutput == nil {
		selected.printHeading()
	}
	f.target = selected.info.Name
	tmp, metadata, err := downloadSource(ctx, selected.baseURL, selected.token, selected.path("/source"))
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	remoteState := metadata.State
	state := selected.app.Targets[selected.info.Id]
	state.Name, state.OwnerUserID = selected.info.Name, selected.info.OwnerUserId
	if state.PendingTask != "" {
		task, err := getDeploymentTask(ctx, selected.baseURL, selected.token, state.PendingTask)
		if err != nil {
			return err
		}
		switch task.Info.Status {
		case "queued", "running":
			return errors.New("accepted target deployment is still running; observe deploy status before pulling")
		case "succeeded", "failed", "cancelled":
			state.clearPending()
		default:
			return errors.New("accepted deployment task has an unknown status")
		}
	}
	localVersion := workspacePullProjection(selected.binding, state)
	local := sourcebundle.SyncState{}
	if localVersion != "" {
		if !validSourceProjection(localVersion) {
			return errors.New("unsupported local source projection")
		}
		local.ProjectionVersion = sourcebundle.DeploymentVersion
	}
	local.State, err = sourcebundle.SyncDigest(dir, local.ProjectionVersion)
	if err != nil {
		return fmt.Errorf("hash local source: %w", err)
	}
	if localVersion == metadata.Projection && local.State == remoteState {
		state.SourceState, state.SourceETag, state.SourceProjection = remoteState, metadata.ETag, metadata.Projection
		if err := selected.saveSource(state); err != nil {
			return err
		}
		if err := selected.saveSourceBase(metadata.Revision); err != nil {
			return err
		}
		fmt.Println("Local source already matches Airlock")
		setResult(map[string]string{"directory": dir, "source": "matches"}, "completed")
		return nil
	}
	baseState := state.SourceState
	if localVersion == metadata.Projection && remoteState == baseState && !f.force {
		fmt.Println("Airlock source is unchanged; local source has unpushed changes")
		setResult(map[string]string{"directory": dir, "source": "local_changes"}, "completed")
		return nil
	}
	if !f.force && (baseState == "" || local.State != baseState) {
		return fmt.Errorf("local and remote source both changed for target %s; use pull --merge --target %s to preserve both histories, or explicitly pull --force to discard synchronized local edits", f.target, f.target)
	}
	binding, remote, err := selected.sourceBinding()
	if err != nil {
		return err
	}
	if binding.SourceBase != selected.binding.SourceBase || remote.Targets[selected.info.Id] != selected.app.Targets[selected.info.Id] {
		return errors.New("saved deployment changed during pull")
	}
	state.SourceState, state.SourceETag, state.SourceProjection = remoteState, metadata.ETag, metadata.Projection
	if remote.Targets == nil {
		remote.Targets = make(map[string]targetSourceBinding)
	}
	remote.Targets[selected.info.Id] = state
	binding.putRemote(selected.remoteName, remote)
	binding.SourceBase = workspaceSourceBase{Origin: selected.baseURL, RuntimeID: selected.info.Id, RevisionID: metadata.Revision}
	if err := applyDownloadedSource(sync, tmp, local, metadata, binding); err != nil {
		return fmt.Errorf("update local source: %w", err)
	}
	selected.binding, selected.app.Targets = binding, remote.Targets
	setSelectedContext(selected)
	setResult(map[string]string{"directory": dir, "source": "updated"}, "completed")
	fmt.Println("Source updated.")
	return nil
}

// Target observations can advance independently of the files on disk. Only
// an exact workspace revision can establish historical membership. Bindings
// without a workspace base can establish historical membership only when
// the saved target has source state and no other observation indicates v1.
func workspacePullProjection(binding agentBinding, selected targetSourceBinding) string {
	base := binding.SourceBase
	protected := strconv.Itoa(sourcebundle.DeploymentVersion)
	if base == (workspaceSourceBase{}) && selected.SourceState != "" {
		for _, remote := range binding.Remotes {
			for _, target := range remote.Targets {
				if target.SourceProjection != "" {
					return target.SourceProjection
				}
			}
		}
		return selected.SourceProjection
	}
	found := false
	for _, remote := range binding.Remotes {
		if remote.AirlockURL != base.Origin {
			continue
		}
		state := remote.Targets[base.RuntimeID]
		version, err := wire.ParseSourceETag(state.SourceETag)
		if err != nil || version.Revision != base.RevisionID || state.SourceState == "" {
			continue
		}
		if state.SourceProjection != "" {
			return state.SourceProjection
		}
		found = true
	}
	if found {
		return ""
	}
	return protected
}

func applyDownloadedSource(sync *sourcebundle.SourceSync, source string, local sourcebundle.SyncState, metadata sourceMetadata, binding agentBinding) error {
	incoming := sourcebundle.SyncState{State: metadata.State}
	if metadata.Projection != "" {
		if !validSourceProjection(metadata.Projection) {
			return errors.New("unsupported incoming source projection")
		}
		incoming.ProjectionVersion = sourcebundle.DeploymentVersion
	}
	data, err := encodeSourceBinding(binding)
	if err != nil {
		return err
	}
	if err := sync.StagePull(source, local, incoming, data); err != nil {
		return err
	}
	if err := sync.FinishPull(); err != nil {
		return fmt.Errorf("pull interrupted; use airlock recover to resume the retained local operation: %w", err)
	}
	return nil
}

func parseSourceFlags(args []string, allowForce bool) (sourceFlags, []string, error) {
	f := sourceFlags{timeout: 10 * time.Minute}
	timeoutSet := false
	var positional []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--merge" || args[i] == "--resolve" || args[i] == "--restart" {
			if !allowForce {
				return sourceFlags{}, nil, errors.New("clone does not support source reconciliation flags")
			}
			if args[i] == "--merge" {
				f.merge = true
			} else if args[i] == "--resolve" {
				f.resolve = true
			} else {
				f.restart = true
			}
			continue
		}
		if args[i] == "--force" {
			if !allowForce {
				return sourceFlags{}, nil, errors.New("clone does not support --force")
			}
			f.force = true
			continue
		}
		if !strings.HasPrefix(args[i], "--") {
			positional = append(positional, args[i])
			continue
		}
		if i+1 >= len(args) {
			return sourceFlags{}, nil, fmt.Errorf("flag %s needs a value", args[i])
		}
		key, value := strings.TrimPrefix(args[i], "--"), args[i+1]
		i++
		switch key {
		case "timeout":
			if !allowForce {
				return sourceFlags{}, nil, errors.New("clone does not support --timeout")
			}
			parsed, err := time.ParseDuration(value)
			if err != nil || parsed <= 0 || parsed > 10*time.Minute {
				return sourceFlags{}, nil, errors.New("source reconciliation timeout must be greater than zero and at most 10m")
			}
			f.timeout, timeoutSet = parsed, true
		case "url":
			f.url = value
		case "remote":
			f.remote = value
		case "agent":
			f.agent = value
		case "target":
			if f.target != "" {
				return sourceFlags{}, nil, errors.New("duplicate --target")
			}
			f.target = value
		default:
			return sourceFlags{}, nil, fmt.Errorf("unknown flag --%s", key)
		}
	}
	if f.remote != "" && !validRemoteName(f.remote) {
		return sourceFlags{}, nil, fmt.Errorf("invalid remote %q: use letters, digits, dashes, and underscores", f.remote)
	}
	if f.merge && f.force || f.resolve && !f.merge {
		return sourceFlags{}, nil, errors.New("use pull --merge [--resolve] without --force; force is replacement, not reconciliation")
	}
	if f.restart && !f.merge {
		return sourceFlags{}, nil, errors.New("pull --restart requires --merge; partial applies cannot be reset")
	}
	if timeoutSet && !f.merge {
		return sourceFlags{}, nil, errors.New("pull --timeout requires explicit --merge")
	}
	return f, positional, nil
}

func resolveSourceAirlock(dir string, f sourceFlags, requireRemoteMatch bool) (string, string, error) {
	remoteName := f.remote
	if !requireRemoteMatch && f.url != "" {
		if remoteName == "" {
			remoteName = defaultRemoteName
		}
		return normalizeBaseURL(f.url), remoteName, nil
	}
	binding, _, err := loadAgentBinding(dir)
	if err != nil {
		return "", "", err
	}
	if remoteName == "" {
		remoteName = binding.DefaultRemote
	}
	if remoteName == "" {
		remoteName = defaultRemoteName
	}
	baseURL := normalizeBaseURL(f.url)
	if baseURL != "" && requireRemoteMatch {
		if remote, ok := binding.remote(remoteName); ok && remote.AirlockURL != "" && baseURL != normalizeBaseURL(remote.AirlockURL) {
			return "", "", fmt.Errorf("remote %q is bound to %s, not %s; choose a different --remote name", remoteName, remote.AirlockURL, baseURL)
		}
	}
	if baseURL == "" {
		if remote, ok := binding.remote(remoteName); ok {
			baseURL = remote.AirlockURL
		}
	}
	if baseURL == "" {
		creds, err := readCredentialsForSelection()
		if err != nil {
			return "", "", err
		}
		if len(creds.Sessions) == 1 {
			for url := range creds.Sessions {
				baseURL = url
			}
		} else if len(creds.Sessions) == 0 {
			return "", "", errors.New("source command needs an Airlock URL: pass --url after running airlock login")
		} else {
			var urls []string
			for url := range creds.Sessions {
				urls = append(urls, url)
			}
			sort.Strings(urls)
			return "", "", fmt.Errorf("multiple Airlock logins found; pass --url with one of: %s", strings.Join(urls, ", "))
		}
	}
	return baseURL, remoteName, nil
}

func downloadSource(ctx context.Context, baseURL, token, sourcePath string) (string, sourceMetadata, error) {
	resp, err := doAuthenticatedHTTP(ctx, baseURL, token, func(token string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, normalizeBaseURL(baseURL)+sourcePath, nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return req, err
	})
	if err != nil {
		return "", sourceMetadata{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		var er airlockv1.ErrorResponse
		if err := protoUnmarshal.Unmarshal(body, &er); err == nil && er.Error != "" {
			return "", sourceMetadata{}, fmt.Errorf("download source: %s: %s", resp.Status, er.Error)
		}
		return "", sourceMetadata{}, fmt.Errorf("download source: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	metadata, err := targetSourceMetadata(resp.Header)
	if err != nil {
		return "", sourceMetadata{}, fmt.Errorf("download source: %w", err)
	}
	tmp, err := os.MkdirTemp("", "air-source-*")
	if err != nil {
		return "", sourceMetadata{}, err
	}
	got, err := sourcebundle.ExtractArchiveStateBounded(resp.Body, tmp, 10000, 100<<20)
	if err != nil {
		os.RemoveAll(tmp)
		return "", sourceMetadata{}, err
	}
	if got != metadata.State {
		os.RemoveAll(tmp)
		return "", sourceMetadata{}, fmt.Errorf("downloaded source state %s, response declared %s", got, metadata.State)
	}
	if metadata.Projection != "" {
		if projected, err := sourcebundle.DeploymentDigest(tmp); err != nil || projected != got {
			os.RemoveAll(tmp)
			return "", sourceMetadata{}, errors.New("downloaded archive differs from its declared deployment projection")
		}
	}
	return tmp, metadata, nil
}

func quoteETag(state string) string {
	return strconv.Quote(strings.TrimSpace(state))
}

func unquoteETag(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if unquoted, err := strconv.Unquote(value); err == nil {
		return unquoted
	}
	return value
}
