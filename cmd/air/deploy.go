package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/airlockrun/agentsdk"
	"github.com/airlockrun/agentsdk/buildconfig"
	airlockv1 "github.com/airlockrun/agentsdk/internal/airlockv1"
	"github.com/airlockrun/agentsdk/sourcebundle"
	"github.com/airlockrun/agentsdk/wire"
	"golang.org/x/mod/semver"
)

var (
	deployUUIDRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	agentSlugRe  = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
)

const maxDeployMessageBytes = 200

type deployFlags struct {
	ensurePreview bool
	launch        bool
	create        bool
	generatedSlug bool
	force         bool
	dryRun        bool
	diff          bool
	replaceSource bool
	reviewDigest  string
	slug          string
	agent         string
	url           string
	remote        string
	name          string
	description   string
	message       string
	dir           string
	target        string
	wait          bool
	json          bool
	timeout       time.Duration
	binds         []string
	fixtures      []string
}

func cmdDeploy(args []string) error {
	return deployCommand(args, false)
}

func deployCommand(args []string, ensurePreview bool) error {
	if os.Getenv("AIRLOCK_INTEGRATION_TOKEN") != "" {
		return errors.New("deploy is unavailable with a codegen integration token")
	}
	if !ensurePreview && len(args) > 0 && (args[0] == "list" || args[0] == "status") {
		return cmdDeployBuilds(args[0], args[1:])
	}
	f, err := parseDeployFlags(args)
	if err != nil {
		return err
	}
	if (!ensurePreview && (f.dir == "list" || f.dir == "status")) || (ensurePreview && (f.dir == "select" || f.dir == "configuration")) {
		return fmt.Errorf("directory name %q is reserved; use ./%s for a directory or put the subcommand immediately after its parent", f.dir, f.dir)
	}
	f.ensurePreview = ensurePreview
	if ensurePreview && f.replaceSource {
		return errors.New("--replace-production-source requires air deploy against production")
	}
	if f.launch && !ensurePreview {
		return errors.New("--launch requires air preview")
	}
	if f.dryRun && ensurePreview {
		return errors.New("use air deploy --target preview --dry-run to review a saved preview")
	}
	f.target = defaultTarget(f.target)
	if err := requireTarget(f.target); err != nil {
		return err
	}
	return deployToTarget(f)
}

func freezeDeployment(dir string) (*sourcebundle.Deployment, error) {
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		return nil, fmt.Errorf("deploy requires an agent repo with go.mod in %s: %w", dir, err)
	}
	candidate, err := sourcebundle.FreezeDeployment(dir)
	if err != nil {
		return nil, err
	}
	if err := validateDeployment(candidate); err != nil {
		return nil, err
	}
	return candidate, nil
}

func validateDeployment(candidate *sourcebundle.Deployment) error {
	var module, manifest bool
	for _, file := range candidate.Files() {
		switch file.Path {
		case "go.mod":
			module = true
		case buildconfig.Filename:
			manifest = true
		}
	}
	if !module {
		return errors.New("deploy requires go.mod in the projected source bundle")
	}
	if !manifest {
		return nil
	}
	// Runtime files must resolve in the exact submitted tree, including
	// exclusions, even if the workspace changes during admission.
	dir, err := os.MkdirTemp("", "air-runtime-files-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := sourcebundle.ExtractArchive(bytes.NewReader(candidate.Archive()), dir); err != nil {
		return err
	}
	if _, err := buildconfig.Load(dir); err != nil {
		return fmt.Errorf("validate runtime files: %w", err)
	}
	return nil
}

func missingDeployValue(args []string, i int) bool {
	return i+1 >= len(args) || args[i+1] == "" || args[i+1] == "-m" || args[i+1] == "-h" || strings.HasPrefix(args[i+1], "--")
}

func parseDeployFlags(args []string) (deployFlags, error) {
	f := deployFlags{dir: ".", timeout: 10 * time.Minute, json: invocationOutput != nil}
	var positional []string
	messageSet := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if a == "-m" {
			if missingDeployValue(args, i) {
				return deployFlags{}, errors.New("flag -m needs a value")
			}
			i++
			f.message = args[i]
			messageSet = true
			continue
		}
		if len(a) < 2 || a[:2] != "--" {
			positional = append(positional, a)
			continue
		}
		key := a[2:]
		if key == "replace-production-source" {
			if f.replaceSource {
				return deployFlags{}, errors.New("duplicate --replace-production-source")
			}
			f.replaceSource = true
			continue
		}
		if key == "dry-run" {
			f.dryRun = true
			continue
		}
		if key == "diff" {
			f.diff = true
			continue
		}
		if key == "json" {
			f.json = true
			continue
		}
		if key == "launch" {
			f.launch = true
			continue
		}
		if key == "create" {
			f.create = true
			continue
		}
		if key == "force" {
			f.force = true
			continue
		}
		if key == "wait" {
			f.wait = true
			continue
		}
		if missingDeployValue(args, i) {
			return deployFlags{}, fmt.Errorf("flag --%s needs a value", key)
		}
		i++
		value := args[i]
		switch key {
		case "review-digest":
			if f.reviewDigest != "" || !wire.ValidSourceReviewDigest(value) {
				return deployFlags{}, errors.New("--review-digest requires one exact production source review digest")
			}
			f.reviewDigest = value
		case "slug":
			f.slug = value
		case "agent":
			f.agent = value
		case "url":
			f.url = value
		case "remote":
			f.remote = value
		case "name":
			f.name = value
		case "description":
			f.description = value
		case "message":
			f.message = value
			messageSet = true
		case "target":
			if f.target != "" {
				return deployFlags{}, errors.New("duplicate --target")
			}
			f.target = value
		case "timeout":
			duration, parseErr := time.ParseDuration(value)
			if parseErr != nil || duration <= 0 {
				return deployFlags{}, errors.New("--timeout requires a positive duration")
			}
			f.timeout = duration
		case "bind":
			f.binds = append(f.binds, value)
		case "fixture":
			f.fixtures = append(f.fixtures, value)
		default:
			return deployFlags{}, fmt.Errorf("unknown flag --%s", key)
		}
	}
	switch len(positional) {
	case 0:
	case 1:
		f.dir = positional[0]
	default:
		return deployFlags{}, errors.New("deploy takes at most one positional argument: the agent repo directory")
	}
	if f.create && f.agent != "" {
		return deployFlags{}, errors.New("deploy cannot combine --create and --agent")
	}
	if !f.create && (f.slug != "" || f.name != "" || f.description != "") {
		return deployFlags{}, errors.New("deploy flags --slug, --name, and --description require --create")
	}
	if f.remote != "" && !validRemoteName(f.remote) {
		return deployFlags{}, fmt.Errorf("invalid remote %q: use letters, digits, dashes, and underscores", f.remote)
	}
	if f.diff && !f.dryRun {
		return deployFlags{}, errors.New("--diff requires --dry-run")
	}
	if f.reviewDigest != "" && (!f.replaceSource || f.dryRun) {
		return deployFlags{}, errors.New("--review-digest requires --replace-production-source without --dry-run")
	}
	if f.replaceSource {
		if f.create || f.force || f.launch || defaultTarget(f.target) != "production" || os.Getenv("AIRLOCK_DEVELOPMENT_SESSION") != "" || os.Getenv("AIRLOCK_DEVELOPER_RUN_ID") != "" {
			return deployFlags{}, errors.New("--replace-production-source requires local production without --create, --launch or --force")
		}
		if !f.dryRun && f.reviewDigest == "" {
			return deployFlags{}, errors.New("--replace-production-source requires --review-digest from a matching --replace-production-source --dry-run")
		}
	}
	if f.dryRun && (f.wait || f.launch) {
		return deployFlags{}, errors.New("--dry-run cannot launch or wait for a deployment")
	}
	if !messageSet && !f.dryRun {
		return deployFlags{}, errors.New("deploy requires -m or --message")
	}
	f.message = strings.TrimSpace(f.message)
	if messageSet && f.message == "" {
		return deployFlags{}, errors.New("deploy message must not be blank")
	}
	if strings.ContainsAny(f.message, "\r\n") {
		return deployFlags{}, errors.New("deploy message must be a single line")
	}
	if len(f.message) > maxDeployMessageBytes {
		return deployFlags{}, fmt.Errorf("deploy message is %d bytes; maximum is %d", len(f.message), maxDeployMessageBytes)
	}
	if f.create {
		if f.name == "" {
			if f.slug != "" {
				f.name = f.slug
			} else {
				f.name = filepath.Base(filepath.Clean(f.dir))
			}
		}
		if f.slug == "" {
			f.generatedSlug = true
		}
		if !f.generatedSlug && (!validAgentSlug(f.slug) || len(f.slug) > 27) {
			return deployFlags{}, fmt.Errorf("invalid slug %q: use 2-27 lowercase letters, digits, and single dashes", f.slug)
		}
	}
	return f, nil
}

func ensureDeploySDKVersion(ctx context.Context, baseURL, token string) (*airlockv1.GetAgentSDKInfoResponse, error) {
	var resp airlockv1.GetAgentSDKInfoResponse
	if err := doProto(ctx, baseURL, http.MethodGet, "/api/v1/agent-sdk", token, nil, &resp); err != nil {
		return nil, fmt.Errorf("check Airlock SDK version: %w", err)
	}
	serverVersion := strings.TrimPrefix(resp.GetVersion(), "v")
	localVersion := strings.TrimPrefix(agentsdk.Version, "v")
	if serverVersion == "" {
		return nil, errors.New("check Airlock SDK version: server response did not include a version")
	}
	if compatibleSDKVersions(serverVersion, localVersion) {
		return &resp, nil
	}
	commandImport := resp.GetCommandImport()
	if commandImport == "" {
		commandImport = "github.com/airlockrun/agentsdk/cmd/air"
	}
	return nil, fmt.Errorf("Airlock uses agentsdk v%s, but this air CLI is v%s; update this repo, validate the build, then rerun deploy:\n  go get -tool %s@v%s\n  airlock update\n  airlock build", serverVersion, localVersion, commandImport, serverVersion)
}

func deployAgentBaseImage(dir, serverImage string) (string, error) {
	if image := strings.TrimSpace(serverImage); image != "" {
		return image, nil
	}
	image, err := finalDockerfileFromImage(filepath.Join(dir, "Dockerfile"))
	if err != nil {
		return "", fmt.Errorf("choose agent base image: Airlock SDK metadata did not include agent_base_image and the workspace Dockerfile has no usable runtime FROM image: %w", err)
	}
	return image, nil
}

func finalDockerfileFromImage(path string) (string, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	var image string
	for lineNumber, line := range strings.Split(string(body), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || !strings.EqualFold(fields[0], "FROM") {
			continue
		}
		fields = fields[1:]
		for len(fields) > 0 && strings.HasPrefix(fields[0], "--") {
			fields = fields[1:]
		}
		if len(fields) != 1 && (len(fields) != 3 || !strings.EqualFold(fields[1], "AS")) {
			return "", fmt.Errorf("parse %s:%d: expected FROM [--flag=value] image [AS name]", path, lineNumber+1)
		}
		image = fields[0]
	}
	if image == "" {
		return "", fmt.Errorf("parse %s: no FROM instruction", path)
	}
	return image, nil
}

// compatibleSDKVersions accepts a local CLI from the same major/minor series
// when it is at least as new as the SDK pinned by Airlock. This lets one current
// workspace deploy to multiple slightly older remotes without allowing an old
// CLI to drive a newer Airlock deployment protocol.
func compatibleSDKVersions(server, local string) bool {
	server = "v" + strings.TrimPrefix(server, "v")
	local = "v" + strings.TrimPrefix(local, "v")
	if !semver.IsValid(server) || !semver.IsValid(local) {
		return false
	}
	if semver.MajorMinor(server) != semver.MajorMinor(local) {
		return false
	}
	return semver.Compare(local, server) >= 0
}

func validAgentSlug(s string) bool {
	if len(s) < 2 || len(s) > 63 {
		return false
	}
	return agentSlugRe.MatchString(s)
}

func createDraftAgent(ctx context.Context, baseURL, token string, f deployFlags) (agentRemoteBinding, error) {
	name := f.name
	if name == "" {
		name = f.slug
	}
	var resp airlockv1.CreateAgentResponse
	slugIntent := airlockv1.AppSlugIntent_APP_SLUG_INTENT_EXPLICIT
	if f.generatedSlug {
		slugIntent = airlockv1.AppSlugIntent_APP_SLUG_INTENT_GENERATED
	}
	if invocationOutput != nil {
		invocationOutput.Operation = &cliOperation{Kind: "app_create", Admission: "unknown", RequestedSlug: f.slug, RequestedName: name}
	}
	err := doProto(ctx, baseURL, http.MethodPost, "/api/v1/agents", token, &airlockv1.CreateAgentRequest{
		Name:             name,
		Slug:             f.slug,
		SlugIntent:       slugIntent,
		Description:      f.description,
		SkipInitialBuild: true,
	}, &resp)
	if err != nil {
		return agentRemoteBinding{}, fmt.Errorf("create agent: %w", admissionFailure(err))
	}
	if resp.Agent == nil || resp.Agent.Id == "" {
		return agentRemoteBinding{}, errors.New("create agent response did not include an agent id")
	}
	if invocationOutput != nil {
		invocationOutput.Operation.Admission = "accepted"
		invocationOutput.Operation.AppID = resp.Agent.Id
	}
	return agentRemoteBinding{AirlockURL: baseURL, AgentID: resp.Agent.Id, Slug: resp.Agent.Slug, displayName: resp.Agent.Name}, nil
}

func resolveAgentTarget(ctx context.Context, baseURL, token, flagAgent, remoteName string, binding agentRemoteBinding) (agentRemoteBinding, error) {
	target := flagAgent
	if target == "" {
		target = binding.AgentID
	}
	if target == "" {
		return agentRemoteBinding{}, fmt.Errorf("remote %q needs an agent target: pass --agent or configure %s", remoteName, agentBindingPath)
	}
	var resolved agentRemoteBinding
	if deployUUIDRe.MatchString(target) {
		agent, err := getAgentDetail(ctx, baseURL, token, target)
		if err != nil {
			return agentRemoteBinding{}, err
		}
		if agent.GetId() != target {
			return agentRemoteBinding{}, fmt.Errorf("resolve agent %q: Airlock returned agent %q", target, agent.GetId())
		}
		resolved = agentRemoteBinding{AirlockURL: baseURL, AgentID: agent.GetId(), Slug: agent.GetSlug(), displayName: agent.GetName()}
	} else {
		var resp airlockv1.ListAgentsResponse
		if err := doProto(ctx, baseURL, http.MethodGet, "/api/v1/agents", token, nil, &resp); err != nil {
			return agentRemoteBinding{}, fmt.Errorf("resolve agent %q: %w", target, err)
		}
		for _, a := range resp.Agents {
			if a.GetSlug() == target || a.GetId() == target {
				resolved = agentRemoteBinding{AirlockURL: baseURL, AgentID: a.GetId(), Slug: a.GetSlug(), displayName: a.GetName()}
				break
			}
		}
	}
	if resolved.AgentID == "" {
		return agentRemoteBinding{}, fmt.Errorf("agent %q not found in %s", target, baseURL)
	}
	if binding.AgentID != "" && resolved.AgentID != binding.AgentID {
		return agentRemoteBinding{}, &agentBindingMismatchError{
			remoteName:   remoteName,
			boundID:      binding.AgentID,
			boundSlug:    binding.Slug,
			resolvedID:   resolved.AgentID,
			resolvedSlug: resolved.Slug,
		}
	}
	if normalizeBaseURL(binding.AirlockURL) == normalizeBaseURL(baseURL) && binding.AgentID == resolved.AgentID {
		resolved.SourceState = binding.SourceState
		resolved.SourceETag = binding.SourceETag
		resolved.DeveloperSession = binding.DeveloperSession
		resolved.PendingTask = binding.PendingTask
		resolved.PendingSourceState = binding.PendingSourceState
	}
	return resolved, nil
}

type agentBindingMismatchError struct {
	remoteName   string
	boundID      string
	boundSlug    string
	resolvedID   string
	resolvedSlug string
}

func (e *agentBindingMismatchError) Error() string {
	return fmt.Sprintf("remote %q is bound to agent %s, not %s; choose a different --remote name", e.remoteName, e.boundID, e.resolvedID)
}

func explainDeployTargetError(ctx context.Context, baseURL, token, remoteName, dir, requested string, binding agentRemoteBinding, err error) error {
	var mismatch *agentBindingMismatchError
	if errors.As(err, &mismatch) {
		return fmt.Errorf("remote %q is bound to %s (%s), but --agent resolved to %s (%s).\n\nNo source was uploaded, and this workspace was not rebound. To target the different agent intentionally, run from %s:\n  airlock remote unbind %s\n  airlock deploy --remote %s --agent %s -m \"Describe this deployment\"\n\nOr keep this binding and choose a different --remote name", remoteName, mismatch.boundSlug, mismatch.boundID, mismatch.resolvedSlug, mismatch.resolvedID, dir, remoteName, remoteName, mismatch.resolvedID)
	}

	usesBoundID := binding.AgentID != "" && (requested == "" || requested == binding.AgentID)
	if hasHTTPStatus(err, http.StatusNotFound) {
		if usesBoundID {
			return missingBoundAgentError(ctx, baseURL, token, remoteName, dir, binding, false)
		}
		return fmt.Errorf("agent %q does not exist in %s; no source was uploaded", requested, baseURL)
	}
	if hasHTTPStatus(err, http.StatusForbidden) {
		if usesBoundID {
			return fmt.Errorf("the agent bound to remote %q still exists, but the current login cannot access it.\n\n  Agent: %s (%s)\n  Airlock: %s\n\nNo source was uploaded, and this workspace was not rebound. Log in with the correct account or ask an agent administrator to restore access", remoteName, binding.Slug, binding.AgentID, baseURL)
		}
		return fmt.Errorf("the current login cannot access agent %q in %s; no source was uploaded", requested, baseURL)
	}
	if binding.AgentID != "" && requested == binding.Slug && strings.Contains(err.Error(), "not found") {
		return fmt.Errorf("agent slug %q was not found, but remote %q remains bound to stable agent ID %s.\n\nOmit --agent to deploy to the bound agent; Airlock will refresh its current slug", requested, remoteName, binding.AgentID)
	}
	return err
}

func explainCreateAgentError(ctx context.Context, baseURL, token, remoteName, dir, slug string, err error) error {
	if !hasHTTPStatus(err, http.StatusConflict) {
		return err
	}
	agent, lookupErr := visibleAgentBySlug(ctx, baseURL, token, slug)
	if lookupErr != nil {
		return fmt.Errorf("Airlock reports that agent slug %q is already in use. No agent was created.\n\nAirlock could not determine whether the existing agent is visible to this account: %v\nChoose a different --slug or ask an Airlock administrator to identify the existing agent", slug, lookupErr)
	}
	if agent == nil {
		return fmt.Errorf("Airlock reports that agent slug %q is already in use, but no accessible agent with that slug is visible to this account.\n\nNo agent was created. Choose a different --slug or ask an Airlock administrator for access", slug)
	}
	return fmt.Errorf("Airlock already has an accessible agent using slug %q (%s). No agent was created.\n\nTo deploy this workspace to that agent intentionally, run from %s:\n  airlock deploy --remote %s --url %s --agent %s -m \"Describe this deployment\"\n\nOtherwise choose a different --slug", slug, agent.GetId(), dir, remoteName, baseURL, agent.GetId())
}

func missingBoundAgentError(ctx context.Context, baseURL, token, remoteName, dir string, binding agentRemoteBinding, newlyBound bool) error {
	replacement, lookupErr := visibleAgentBySlug(ctx, baseURL, token, binding.Slug)
	var detail string
	var nextDeploy string
	switch {
	case lookupErr != nil:
		detail = fmt.Sprintf("\n\nAirlock could not check whether another agent uses the saved slug %q: %v", binding.Slug, lookupErr)
	case replacement != nil && replacement.GetId() != binding.AgentID:
		detail = fmt.Sprintf("\n\nA different accessible agent now uses slug %q:\n  Bound agent ID: %s\n  Current agent ID: %s\n\nThe CLI will not deploy to the different agent automatically", binding.Slug, binding.AgentID, replacement.GetId())
		nextDeploy = fmt.Sprintf("\n\nThen deploy to the different agent intentionally:\n  airlock deploy --remote %s --agent %s -m \"Describe this deployment\"\n\nOr create a new agent with a different slug:\n  airlock deploy --remote %s --create --slug <new-slug> -m \"Describe this deployment\"", remoteName, replacement.GetId(), remoteName)
	case binding.Slug != "":
		detail = fmt.Sprintf("\n\nNo different accessible agent using the saved slug %q was found. The slug may still be unavailable to this account", binding.Slug)
	}
	createSlug := binding.Slug
	if createSlug == "" {
		createSlug = "<slug>"
	}
	if nextDeploy == "" {
		nextDeploy = fmt.Sprintf("\n\nThen create a new agent:\n  airlock deploy --remote %s --create --slug %s -m \"Describe this deployment\"\n\nOr bind to an existing agent:\n  airlock deploy --remote %s --agent <slug-or-id> -m \"Describe this deployment\"", remoteName, createSlug, remoteName)
	}
	bindingState := "this workspace was not rebound"
	if newlyBound {
		bindingState = "this workspace remains locally bound to the missing agent"
	}

	return fmt.Errorf("the agent bound to remote %q no longer exists in Airlock.\n\n  Agent: %s (%s)\n  Airlock: %s%s\n\nNo source was uploaded, and %s. If the deletion was intentional, run from %s:\n  airlock remote unbind %s%s", remoteName, binding.Slug, binding.AgentID, baseURL, detail, bindingState, dir, remoteName, nextDeploy)
}

func visibleAgentBySlug(ctx context.Context, baseURL, token, slug string) (*airlockv1.AgentInfo, error) {
	if slug == "" {
		return nil, nil
	}
	var resp airlockv1.ListAgentsResponse
	if err := doProto(ctx, baseURL, http.MethodGet, "/api/v1/agents", token, nil, &resp); err != nil {
		return nil, err
	}
	for _, agent := range resp.Agents {
		if agent.GetSlug() == slug {
			return agent, nil
		}
	}
	return nil, nil
}

func getAgentDetail(ctx context.Context, baseURL, token, agentID string) (*airlockv1.AgentInfo, error) {
	var resp airlockv1.GetAgentDetailResponse
	if err := doProto(ctx, baseURL, http.MethodGet, "/api/v1/agents/"+agentID, token, nil, &resp); err != nil {
		return nil, fmt.Errorf("resolve agent %q: %w", agentID, err)
	}
	if resp.Agent == nil || resp.Agent.Id == "" {
		return nil, fmt.Errorf("resolve agent %q: response did not include agent detail", agentID)
	}
	return resp.Agent, nil
}

type staleSourceError struct {
	statusCode int
}

func (e *staleSourceError) Error() string { return "source state is stale" }

type acceptedSource struct {
	State       string
	Projection  string
	Revision    string
	Generation  string
	TaskID      string
	Publication wire.SourceVersion
}

func uploadSource(ctx context.Context, baseURL, token, sourcePath string, candidate *sourcebundle.Deployment, sourceETag, commitMessage, candidateConfig string, sourceBase workspaceSourceBase, reviewDigest string) (acceptedSource, error) {
	archive, state := candidate.Archive(), candidate.Digest()
	if invocationOutput != nil {
		if invocationOutput.Operation == nil || invocationOutput.Operation.Kind != "source_upload" {
			panic("source upload requires CLI operation coordinates")
		}
		invocationOutput.Operation.Admission = "unknown"
		invocationOutput.Operation.UploadedSourceState = state
	}
	resp, err := doAuthenticatedHTTP(ctx, baseURL, token, func(token string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, normalizeBaseURL(baseURL)+sourcePath, io.NopCloser(bytes.NewReader(archive)))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/gzip")
		req.Header.Set(wire.SourceProjectionHeader, strconv.Itoa(sourcebundle.DeploymentVersion))
		if reviewDigest != "" {
			req.Header.Set(wire.SourceIntentHeader, wire.ReplaceProductionSourceIntent)
			req.Header.Set(wire.SourceReviewDigestHeader, reviewDigest)
		}
		if sourceBase.RuntimeID != "" || sourceBase.RevisionID != "" {
			if !deployUUIDRe.MatchString(sourceBase.RuntimeID) || !deployUUIDRe.MatchString(sourceBase.RevisionID) {
				return nil, errors.New("invalid saved workspace source base; clone/pull the target and reconcile local changes")
			}
			req.Header.Set(wire.SourceBaseRuntimeHeader, sourceBase.RuntimeID)
			req.Header.Set(wire.SourceBaseRevisionHeader, sourceBase.RevisionID)
		}
		if sourceETag != "" {
			req.Header.Set("If-Match", quoteETag(sourceETag))
		}
		req.Header.Set("X-Airlock-Commit-Message", commitMessage)
		if candidateConfig != "" {
			req.Header.Set(wire.CandidateConfigHeader, candidateConfig)
		}
		if err := setDeveloperDeploymentHeaders(req); err != nil {
			return nil, err
		}
		return req, nil
	})
	if err != nil {
		return acceptedSource{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusPreconditionRequired {
		_, _ = io.Copy(io.Discard, resp.Body)
		return acceptedSource{}, &staleSourceError{
			statusCode: resp.StatusCode,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return acceptedSource{}, fmt.Errorf("upload source: %w", newHTTPStatusError(resp.StatusCode, resp.Status, b))
	}
	accepted := acceptedSource{
		State: strings.TrimSpace(resp.Header.Get(wire.SourceStateHeader)), Revision: strings.TrimSpace(resp.Header.Get(wire.SourceRevisionHeader)),
		Generation: strings.TrimSpace(resp.Header.Get(wire.SourceGenerationHeader)), TaskID: strings.TrimSpace(resp.Header.Get(wire.SourceTaskHeader)),
	}
	accepted.Projection, err = sourceProjection(resp.Header)
	if err != nil {
		return acceptedSource{}, err
	}
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK ||
		resp.StatusCode == http.StatusOK && (accepted.TaskID != "" || reviewDigest != "") {
		return acceptedSource{}, errors.New("upload source: unexpected publication response")
	}
	for _, name := range []string{wire.SourceStateHeader, wire.SourceRevisionHeader, wire.SourceGenerationHeader, wire.SourceTaskHeader, "ETag"} {
		if len(resp.Header.Values(name)) > 1 {
			return acceptedSource{}, errors.New("upload source: ambiguous candidate metadata")
		}
	}
	if accepted.State == "" || accepted.Revision == "" || accepted.Generation == "" || resp.StatusCode == http.StatusAccepted && accepted.TaskID == "" {
		return acceptedSource{}, errors.New("upload source: Airlock response omitted candidate metadata")
	}
	generation, err := strconv.ParseInt(accepted.Generation, 10, 64)
	if err != nil || generation < 0 || strconv.FormatInt(generation, 10) != accepted.Generation || !deployUUIDRe.MatchString(accepted.Revision) {
		return acceptedSource{}, errors.New("upload source: invalid candidate revision/generation")
	}
	version := wire.SourceVersion{Revision: accepted.Revision, Generation: generation}
	if reviewDigest != "" {
		reviewed, err := wire.ParseSourceETag(sourceETag)
		if err != nil || reviewed.Generation != generation || reviewed.Revision == accepted.Revision {
			return acceptedSource{}, errors.New("upload source: replacement response does not match the reviewed target")
		}
	}
	if tag := resp.Header.Get("ETag"); tag != "" && unquoteETag(tag) != version.ETag() {
		return acceptedSource{}, errors.New("upload source: inconsistent candidate ETag")
	}
	if accepted.State != state {
		return acceptedSource{}, fmt.Errorf("upload source: server state %s does not match uploaded archive %s", accepted.State, state)
	}
	if accepted.TaskID != "" {
		if !deployUUIDRe.MatchString(accepted.TaskID) || generation == math.MaxInt64 {
			return acceptedSource{}, errors.New("upload source: invalid task identity or generation")
		}
		// Admission reports the target generation before the candidate's CAS.
		version.Generation++
	}
	accepted.Publication = version
	return accepted, nil
}

func setDeveloperDeploymentHeaders(req *http.Request) error {
	sessionID := strings.TrimSpace(os.Getenv("AIRLOCK_DEVELOPMENT_SESSION"))
	runID := strings.TrimSpace(os.Getenv("AIRLOCK_DEVELOPER_RUN_ID"))
	if sessionID == "" && runID == "" {
		return nil
	}
	if !deployUUIDRe.MatchString(sessionID) || !deployUUIDRe.MatchString(runID) {
		return errors.New("hosted developer deployment requires valid session and run IDs")
	}
	req.Header.Set("X-Airlock-Developer-Session", sessionID)
	req.Header.Set("X-Airlock-Developer-Run", runID)
	commandID, owner := os.Getenv("AIRLOCK_WORKSPACE_COMMAND_TASK"), os.Getenv("AIRLOCK_WORKSPACE_COMMAND_OWNER")
	if commandID != "" || owner != "" {
		if !deployUUIDRe.MatchString(commandID) || !deployUUIDRe.MatchString(owner) {
			return errors.New("workspace command requires exact task and owner IDs")
		}
		req.Header.Set("X-Airlock-Workspace-Command", commandID)
		req.Header.Set("X-Airlock-Workspace-Owner", owner)
	}
	return nil
}

func writeSourceArchive(w io.Writer, dir string) error {
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		return fmt.Errorf("source archive requires go.mod at repo root: %w", err)
	}
	_, err := sourcebundle.WriteArchive(w, dir)
	return err
}
