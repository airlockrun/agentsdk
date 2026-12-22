package main

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	airlockv1 "github.com/airlockrun/agentsdk/internal/airlockv1"
	"github.com/airlockrun/agentsdk/internal/launcher"
	"github.com/airlockrun/agentsdk/sourcebundle"
	"github.com/airlockrun/agentsdk/wire"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

type sourceSyncRequest struct {
	RemoteName string `json:"remoteName"`
	AppID      string `json:"appId"`
	Target     string `json:"target"`
	Origin     string `json:"origin"`
	RuntimeID  string `json:"runtimeId"`
	Path       string `json:"path"`
	Metadata   []byte `json:"metadata"`
}

var errSourceConflicted = errors.New("source reconciliation requires explicit conflict resolution; no deployment was submitted")
var errSourceTargetAdvanced = errors.New("target advanced while source was reconciled; retained merged history and files are preserved. Run pull --merge again before testing and separate publication")

func cmdPullMerge(dir string, flags sourceFlags) error {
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
	sync, err := sourcebundle.OpenSourceSync(dir)
	if err != nil {
		return err
	}
	defer sync.Close()
	return cmdPullMergeLocked(context.Background(), dir, flags, sync)
}

func cmdPullMergeLocked(parent context.Context, dir string, flags sourceFlags, sync *sourcebundle.SourceSync) error {
	if sync.Journal.ID != "" && sync.Journal.ProjectionVersion != sourcebundle.DeploymentVersion {
		return errors.New("retained reconciliation requires its matching projection and recovery executable")
	}
	if flags.timeout <= 0 {
		return errors.New("source reconciliation requires a positive caller observation timeout")
	}
	ctx, cancel := context.WithTimeout(parent, flags.timeout)
	defer cancel()
	selected, err := resolveDeployment(ctx, targetFlags{dir: dir, url: flags.url, remote: flags.remote, agent: flags.agent, target: flags.target}, false)
	if err != nil {
		return err
	}
	setSelectedContext(selected)
	if os.Getenv("AIRLOCK_DEVELOPMENT_SESSION") != "" {
		protocol, err := exec.CommandContext(ctx, "/usr/local/bin/airlock-workspace-init", "--source-protocol").Output()
		if err != nil || strings.TrimSpace(string(protocol)) != "airlock-workspace-source.v1" {
			return errors.New("hosted source reconciliation requires the compatible workspace source protocol; files were not changed")
		}
		workspace, err := exec.CommandContext(ctx, "/usr/local/bin/airlock-workspace-init", "--source-workspace").Output()
		if err != nil {
			return errors.New("hosted source workspace coordinates are unavailable; files were not changed")
		}
		owned, ownedErr := os.Stat(strings.TrimSpace(string(workspace)))
		requested, requestedErr := os.Stat(dir)
		if ownedErr != nil || requestedErr != nil || !os.SameFile(owned, requested) {
			return errors.New("hosted reconciliation must use this resource's exact admitted workspace directory")
		}
	}
	if sync.Journal.State == "executable_cleanup" {
		return errors.New("source sync is complete but executable cleanup is pending; run airlock recover in this workspace")
	}
	if flags.restart && len(sync.Journal.ResolutionResponse) != 0 {
		return errors.New("a completed source resolution cannot be restarted; continue with airlock recover --resolve without --restart; preserve all workspace and recovery data")
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if err := sync.RetainExecutable(executable); err != nil {
		return err
	}
	if flags.restart && !flags.resolve || sync.Journal.State == "restarting" {
		if !flags.restart {
			return errors.New("source receipt retirement was interrupted; repeat pull --merge --restart to retain it and start fresh")
		}
		if err := requireTerminalSourceReceipt(ctx, selected, sync.Journal.Request, sync.Journal.ID, sync.Journal.InputState); err != nil {
			return err
		}
		if sync.Journal.State == "files_applied" {
			var parent airlockv1.SourceReconciliationInfo
			if err := protoUnmarshal.Unmarshal(sync.Journal.Response, &parent); err != nil {
				return err
			}
			if parent.OperationId != sync.Journal.ID || parent.RuntimeId != selected.info.Id || parent.InputSourceState != sync.Journal.InputState || parent.Outcome != "conflicted" {
				return errors.New("fully applied restart requires the exact retained conflict receipt; partial application cannot be reset")
			}
			if sync.Journal.ResolutionID != "" {
				if err := requireTerminalSourceReceipt(ctx, selected, sync.Journal.ResolutionRequest, sync.Journal.ResolutionID, sync.Journal.ResolutionState); err != nil {
					return err
				}
				if err := sync.RetainResolutionForRestart(); err != nil {
					return err
				}
			}
		}
		if err := sync.RetainForRestart(); err != nil {
			return err
		}
	}
	if sync.Journal.ResolutionRetiring && !(flags.restart && flags.resolve) {
		return errors.New("resolution retirement was interrupted; repeat pull --merge --resolve --restart without deleting its recovery data")
	}
	if sync.Journal.State == "complete" || sync.Journal.State == "cleaning" {
		if err := sync.Cleanup(); err != nil {
			return err
		}
	}
	if sync.Journal.ID == "" {
		if flags.resolve {
			return errors.New("there is no retained conflicted reconciliation to resolve")
		}
		state := selected.app.Targets[selected.info.Id]
		if state.PendingTask != "" {
			if err := selected.reconcileTask(ctx, &state, false, 2*time.Second); err != nil {
				return err
			}
		}
		metadata, err := selected.sourceMetadata(ctx)
		if err != nil {
			return err
		}
		binding, _, err := loadAgentBinding(dir)
		if err != nil {
			return err
		}
		base := binding.SourceBase
		if base.Origin != "" && normalizeBaseURL(base.Origin) != selected.baseURL {
			return errors.New("source provenance belongs to another origin; reconciliation will not rebind it")
		}
		stateDigest, err := sourcebundle.DeploymentDigest(dir)
		if err != nil {
			return err
		}
		executableBits, err := sync.SupportsExecutableBits()
		if err != nil {
			return err
		}
		request := &airlockv1.SourceReconciliationRequest{OperationId: uuid.NewString(), InputSourceState: stateDigest, BaseRuntimeId: base.RuntimeID, BaseRevisionId: base.RevisionID, ExpectedTargetEtag: metadata.ETag, FilesystemExecutableBits: &executableBits}
		raw, err := sourceSyncRequestBytes(selected, request)
		if err != nil {
			return err
		}
		if err := sync.Begin(request.OperationId, raw); err != nil {
			return err
		}
		if sync.Journal.InputState != stateDigest {
			return sourcebundle.ErrSyncLocalChanged
		}
	}
	if sync.Journal.State == "preparing" {
		if err := sync.Begin(sync.Journal.ID, sync.Journal.Request); err != nil {
			return err
		}
	}
	var saved sourceSyncRequest
	if err := json.Unmarshal(sync.Journal.Request, &saved); err != nil {
		return err
	}
	if saved.Origin != selected.baseURL || saved.RuntimeID != selected.info.Id || saved.Path != selected.path("/source/reconciliations/")+sync.Journal.ID {
		return errors.New("retained source operation belongs to another exact origin/target; local files were not changed")
	}
	if invocationOutput != nil {
		invocationOutput.Operation = &cliOperation{Kind: "source_reconciliation", Admission: "unknown", TaskID: sync.Journal.ID, RuntimeID: selected.info.Id, Target: selected.info.Name, UploadedSourceState: sync.Journal.InputState}
		action := sourceRecoveryAction(sync.Root, "Resume the exact retained source operation without submitting a new publication")
		if sync.Journal.ResolutionID != "" {
			action = sourceRecoveryAction(sync.Root, "Continue the exact retained resolution with --resolve; do not recover or readopt its parent, restart or deploy", "--resolve")
		}
		invocationOutput.Guidance = []cliAction{action}
	}
	var info *airlockv1.SourceReconciliationInfo
	if len(sync.Journal.Response) != 0 {
		info = new(airlockv1.SourceReconciliationInfo)
		if err := protoUnmarshal.Unmarshal(sync.Journal.Response, info); err != nil {
			return err
		}
	} else {
		info, err = observeSourceReconciliation(ctx, selected, saved, filepath.Join(sync.Area, "input"))
		if err != nil {
			return err
		}
		raw, err := protoMarshal.Marshal(info)
		if err != nil {
			return err
		}
		if err := sync.SaveResponse(raw); err != nil {
			return err
		}
	}
	if info.OperationId != sync.Journal.ID || info.RuntimeId != selected.info.Id || info.InputSourceState != sync.Journal.InputState {
		return errors.New("source reconciliation response does not match the retained request")
	}
	if info.Expired {
		return errors.New("source reconciliation retention expired; local files are retained; explicitly use airlock recover --restart before application, or airlock recover --resolve --restart for a terminal resolution child")
	}
	if len(sync.Journal.ResolutionResponse) != 0 && !flags.resolve {
		return errors.New("a completed source resolution requires airlock recover --resolve to continue its adoption and binding; parent recovery is refused; do not restart or deploy")
	}
	if invocationOutput != nil {
		invocationOutput.Operation.Admission = "accepted"
	}
	if sync.Journal.State == "prepared" {
		download, err := downloadReconciliationArtifact(ctx, selected, info, "source")
		if err != nil {
			return err
		}
		defer os.Remove(download)
		stage, err := os.MkdirTemp("", "air-source-merge-result-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(stage)
		f, err := os.Open(download)
		if err != nil {
			return err
		}
		state, extractErr := sourcebundle.ExtractArchiveStateBounded(f, stage, 20000, 200<<20)
		closeErr := f.Close()
		if err := errors.Join(extractErr, closeErr); err != nil {
			return err
		}
		if state != info.ResultSourceState {
			return errors.New("reconciliation source archive differs from its retained result")
		}
		if err := sync.StageResult(stage, state); err != nil {
			return err
		}
	}
	if len(info.Conflicts) != 0 {
		if err := stageReconciliationConflicts(ctx, selected, sync, info); err != nil {
			return err
		}
	}
	if sync.Journal.State == "staged" || sync.Journal.State == "applying" {
		if err := sync.Apply(); err != nil {
			return err
		}
	}
	if len(info.Conflicts) != 0 && !flags.resolve {
		if err := adoptHostedReconciliation(ctx, selected, sync, info); err != nil {
			return err
		}
		if err := setSourceReconciliationResult(info, "conflicted"); err != nil {
			return err
		}
		if invocationOutput != nil {
			action := sourceRecoveryAction(sync.Root, "In hosted workspaces, first allow the checkpoint callback to complete. Edit only the listed ordinary workspace paths, then explicitly finalize all conflicts; recovery artifacts are read-only and no deployment is submitted", "--resolve")
			invocationOutput.Guidance = []cliAction{action}
		}
		fmt.Println("Source reconciliation has conflicts. In hosted workspaces, stop this command and allow the checkpoint callback to complete. Inspect airlock recover --status, edit only the listed ordinary workspace paths, then run airlock recover --resolve. Never edit, copy over or delete .airlock/local/source-sync contents or manipulate Git history. Do not deploy unresolved source.")
		for _, conflict := range info.Conflicts {
			fmt.Println("  " + safeTableCell(conflict.Path))
		}
		return errSourceConflicted
	}
	if flags.resolve {
		if invocationOutput != nil {
			invocationOutput.Guidance = []cliAction{sourceRecoveryAction(sync.Root, "Continue the exact retained resolution with --resolve; do not recover or readopt its parent, restart or deploy", "--resolve")}
		}
		if len(info.Conflicts) == 0 {
			return errors.New("the retained source operation has no conflicts to resolve")
		}
		if flags.restart {
			if err := requireTerminalSourceReceipt(ctx, selected, sync.Journal.ResolutionRequest, sync.Journal.ResolutionID, sync.Journal.ResolutionState); err != nil {
				return err
			}
			if err := sync.RetainResolutionForRestart(); err != nil {
				return err
			}
		}
		info, err = resolveSourceReconciliation(ctx, selected, sync, info)
		if err != nil {
			return err
		}
	}
	if err := adoptHostedReconciliation(ctx, selected, sync, info); err != nil {
		return err
	}
	binding := sync.Journal.NewBinding
	if len(binding) == 0 {
		binding, err = reconciliationBinding(ctx, selected, info)
		if err != nil {
			return err
		}
	}
	if err := sync.CommitBinding(binding); err != nil {
		return err
	}
	cleanupErr := sync.Cleanup()
	if cleanupErr != nil && !errors.Is(cleanupErr, sourcebundle.ErrRecoveryExecutableBusy) {
		return cleanupErr
	}
	if err := setSourceReconciliationResult(info, "completed"); err != nil {
		return err
	}
	if invocationOutput != nil {
		invocationOutput.Operation.RevisionID = info.ResultRevisionId
		invocationOutput.Guidance = []cliAction{{Kind: "verify", Message: "Source is reconciled, not deployed. Run tests; publish only in a separately authorized later command."}}
	}
	if info.Outcome == "stale_target" {
		return errors.Join(errSourceTargetAdvanced, cleanupErr)
	}
	fmt.Println("Source reconciled. Run tests before a separate preview/deploy command; no deployment was submitted.")
	return cleanupErr
}

func sourceRecoveryAction(root, message string, options ...string) cliAction {
	return cliAction{Kind: "reconcile", Message: message, Executable: "airlock", Args: append([]string{"recover", root}, options...)}
}

func requireTerminalSourceReceipt(ctx context.Context, selected selectedDeployment, request json.RawMessage, id, state string) error {
	var saved sourceSyncRequest
	if id == "" || json.Unmarshal(request, &saved) != nil || saved.Origin != selected.baseURL || saved.RuntimeID != selected.info.Id || saved.Path != selected.path("/source/reconciliations/")+id {
		return errors.New("source restart requires an existing receipt's exact origin and target")
	}
	var info airlockv1.SourceReconciliationInfo
	err := doProto(ctx, saved.Origin, http.MethodGet, saved.Path, selected.token, nil, &info)
	if hasHTTPStatus(err, http.StatusNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.OperationId != id || info.RuntimeId != saved.RuntimeID || info.InputSourceState != state {
		return errors.New("source restart lookup identity differs")
	}
	switch info.TaskStatus {
	case "succeeded", "failed", "cancelled":
		return nil
	default:
		return errors.New("source operation is not terminal; observe its exact receipt before explicit restart")
	}
}

func setSourceReconciliationResult(info *airlockv1.SourceReconciliationInfo, status string) error {
	raw, err := protoMarshal.Marshal(info)
	if err != nil {
		return err
	}
	setResult(json.RawMessage(raw), status)
	return nil
}

func sourceSyncRequestBytes(selected selectedDeployment, request *airlockv1.SourceReconciliationRequest) ([]byte, error) {
	metadata, err := protoMarshal.Marshal(request)
	if err != nil {
		return nil, err
	}
	return json.Marshal(sourceSyncRequest{RemoteName: selected.remoteName, AppID: selected.app.AgentID, Target: selected.info.Name, Origin: selected.baseURL, RuntimeID: selected.info.Id, Path: selected.path("/source/reconciliations/") + request.OperationId, Metadata: metadata})
}

func observeSourceReconciliation(ctx context.Context, selected selectedDeployment, saved sourceSyncRequest, input string) (*airlockv1.SourceReconciliationInfo, error) {
	var request airlockv1.SourceReconciliationRequest
	if err := protoUnmarshal.Unmarshal(saved.Metadata, &request); err != nil {
		return nil, err
	}
	if invocationOutput != nil && invocationOutput.Operation != nil {
		invocationOutput.Operation.TaskID = request.OperationId
		invocationOutput.Operation.UploadedSourceState = request.InputSourceState
		invocationOutput.Operation.Admission = "unknown"
	}
	var info airlockv1.SourceReconciliationInfo
	lookupErr := doProto(ctx, selected.baseURL, http.MethodGet, saved.Path, selected.token, nil, &info)
	if hasHTTPStatus(lookupErr, http.StatusNotFound) {
		// Only an authenticated exact-ID lookup proving absence permits this
		// immutable prepare request. Unknown admission never retries publication.
		body, err := os.CreateTemp("", "air-source-reconcile-request-*")
		if err != nil {
			return nil, err
		}
		defer os.Remove(body.Name())
		defer body.Close()
		writer := multipart.NewWriter(body)
		part, err := writer.CreateFormField("metadata")
		if err != nil {
			return nil, err
		}
		if _, err := part.Write(saved.Metadata); err != nil {
			return nil, err
		}
		part, err = writer.CreateFormFile("source", "source.tar.gz")
		if err != nil {
			return nil, err
		}
		candidate, err := sourcebundle.FreezeDeployment(input)
		if err != nil {
			return nil, err
		}
		if candidate.Digest() != request.InputSourceState {
			return nil, errors.New("frozen reconciliation input changed")
		}
		if _, err := part.Write(candidate.Archive()); err != nil {
			return nil, err
		}
		if err := writer.Close(); err != nil {
			return nil, err
		}
		response, err := doAuthenticatedHTTP(ctx, selected.baseURL, selected.token, func(token string) (*http.Request, error) {
			if _, err := body.Seek(0, io.SeekStart); err != nil {
				return nil, err
			}
			r, err := http.NewRequestWithContext(ctx, http.MethodPost, saved.Origin+saved.Path, io.NopCloser(body))
			if err != nil {
				return nil, err
			}
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("Content-Type", writer.FormDataContentType())
			r.Header.Set(wire.SourceProjectionHeader, strconv.Itoa(sourcebundle.DeploymentVersion))
			if err := setDeveloperDeploymentHeaders(r); err != nil {
				return nil, err
			}
			return r, nil
		})
		if err != nil {
			return nil, fmt.Errorf("source operation admission is unknown; resume its retained UUID: %w", err)
		}
		data, readErr := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
		closeErr := response.Body.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			return nil, err
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			err := newHTTPStatusError(response.StatusCode, response.Status, data)
			if invocationOutput != nil && invocationOutput.Operation != nil {
				switch response.StatusCode {
				case 400, 404, 409, 412, 413, 415, 428:
					invocationOutput.Operation.Admission = "rejected"
				}
			}
			return nil, admissionFailure(err)
		}
		if len(data) > 1<<20 {
			return nil, errors.New("source reconciliation response exceeds its bound")
		}
		err = protoUnmarshal.Unmarshal(data, &info)
		if err != nil {
			return nil, err
		}
		lookupErr = nil
	}
	if lookupErr != nil {
		return nil, lookupErr
	}
	if info.OperationId != request.OperationId || info.RuntimeId != saved.RuntimeID || info.InputSourceState != request.InputSourceState {
		return nil, errors.New("source operation lookup returned another input identity")
	}
	if invocationOutput != nil && invocationOutput.Operation != nil {
		invocationOutput.Operation.Admission = "accepted"
	}
	for !info.Expired && (info.TaskStatus == "queued" || info.TaskStatus == "running") {
		if info.OperationId != request.OperationId || info.RuntimeId != saved.RuntimeID || info.InputSourceState != request.InputSourceState {
			return nil, errors.New("source operation identity differs")
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("source reconciliation remains retained; resume the same operation: %w", ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
		if err := doProto(ctx, saved.Origin, http.MethodGet, saved.Path, selected.token, nil, &info); err != nil {
			return nil, err
		}
	}
	if info.Expired {
		if info.OperationId != request.OperationId || info.RuntimeId != saved.RuntimeID || info.InputSourceState != request.InputSourceState {
			return nil, errors.New("expired source receipt identity differs")
		}
		return &info, nil
	}
	if info.TaskStatus != "succeeded" {
		if invocationOutput != nil {
			invocationOutput.Guidance = []cliAction{{Kind: "inspect", Message: "Stop: the source operation is terminal. Inspect airlock recover --status and report the diagnostic; preserve workspace and recovery artifacts. Do not deploy, automatically retry or restart."}}
		}
		return nil, fmt.Errorf("source reconciliation %s: %s; stop and inspect airlock recover --status without deploying, automatically retrying or restarting; preserve all recovery artifacts", info.TaskStatus, safeTableCell(info.Diagnostic))
	}
	if info.OperationId != request.OperationId || info.RuntimeId != saved.RuntimeID || info.InputSourceState != request.InputSourceState || info.TargetEtag != request.ExpectedTargetEtag {
		return nil, errors.New("completed source operation identity differs from its retained input")
	}
	if info.Outcome != "clean" && info.Outcome != "conflicted" && info.Outcome != "stale_target" {
		return nil, errors.New("source reconciliation returned an unknown outcome")
	}
	if info.Outcome == "clean" && len(info.Conflicts) != 0 || info.Outcome == "conflicted" && len(info.Conflicts) == 0 {
		return nil, errors.New("source reconciliation conflict state is inconsistent")
	}
	version, err := wire.ParseSourceETag(info.TargetEtag)
	if err != nil || version.Revision != info.TargetRevisionId || version.Generation != info.TargetGeneration {
		return nil, errors.New("source reconciliation target coordinate is inconsistent")
	}
	if !deployUUIDRe.MatchString(info.ResultRevisionId) || info.ResultSourceState == "" || info.ResultOid == "" {
		return nil, errors.New("completed source operation omitted immutable result identity")
	}
	return &info, nil
}

func resolveSourceReconciliation(ctx context.Context, selected selectedDeployment, sync *sourcebundle.SourceSync, parent *airlockv1.SourceReconciliationInfo) (*airlockv1.SourceReconciliationInfo, error) {
	// A completed resolution can be recovering its own native adoption. Its
	// receipt, not the parent's adoption OID, identifies that continuation.
	if os.Getenv("AIRLOCK_DEVELOPMENT_SESSION") != "" && sync.Journal.NativeAdopted != parent.ResultOid && len(sync.Journal.ResolutionResponse) == 0 {
		if invocationOutput != nil {
			invocationOutput.Guidance = []cliAction{sourceRecoveryAction(sync.Root, "Inspect airlock recover --status, then resume the retained parent without --resolve before editing conflicts. Stop for the hosted checkpoint callback after confirmed adoption; never modify recovery artifacts or deploy.")}
		}
		return nil, errors.New("hosted conflict source adoption is not confirmed; inspect airlock recover --status and resume airlock recover without --resolve before editing ordinary workspace conflicts; stop for the checkpoint callback before resolution; do not modify recovery artifacts or deploy")
	}
	if sync.Journal.ResolutionID == "" {
		candidate, err := sourcebundle.FreezeDeployment(selected.flags.dir)
		if err != nil {
			return nil, err
		}
		for _, conflict := range parent.Conflicts {
			if conflict.Binary {
				continue
			}
			data, err := candidate.ReadFile(conflict.Path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			for _, line := range strings.Split(string(data), "\n") {
				left, right := strings.TrimLeft(line, "<"), strings.TrimLeft(line, ">")
				if len(line)-len(left) >= 7 && strings.HasPrefix(left, " ") || len(line)-len(right) >= 7 && strings.HasPrefix(right, " ") {
					return nil, errors.New("listed source conflicts still contain text markers; edit or explicitly delete those files before --resolve")
				}
			}
		}
		state := candidate.Digest()
		executableBits, err := sync.SupportsExecutableBits()
		if err != nil {
			return nil, err
		}
		request := &airlockv1.SourceReconciliationRequest{OperationId: uuid.NewString(), InputSourceState: state, BaseRuntimeId: parent.RuntimeId, BaseRevisionId: parent.ResultRevisionId, ExpectedTargetEtag: parent.TargetEtag, ParentOperationId: parent.OperationId, FilesystemExecutableBits: &executableBits}
		for _, conflict := range parent.Conflicts {
			request.ResolvedPaths = append(request.ResolvedPaths, conflict.Path)
		}
		raw, err := sourceSyncRequestBytes(selected, request)
		if err != nil {
			return nil, err
		}
		if err := sync.BeginResolution(request.OperationId, raw); err != nil {
			return nil, err
		}
		if sync.Journal.ResolutionState != state {
			return nil, sourcebundle.ErrSyncLocalChanged
		}
	}
	if err := sync.BeginResolution(sync.Journal.ResolutionID, sync.Journal.ResolutionRequest); err != nil {
		return nil, err
	}
	var saved sourceSyncRequest
	if err := json.Unmarshal(sync.Journal.ResolutionRequest, &saved); err != nil {
		return nil, err
	}
	raw := sync.Journal.ResolutionResponse
	var info *airlockv1.SourceReconciliationInfo
	if len(raw) != 0 {
		// A retained successful child permits observation only. Its absence
		// cannot authorize another upload, even under the same UUID.
		if invocationOutput != nil {
			invocationOutput.Operation = &cliOperation{Kind: "source_reconciliation", Admission: "accepted", TaskID: sync.Journal.ResolutionID, RuntimeID: selected.info.Id, Target: selected.info.Name, UploadedSourceState: sync.Journal.ResolutionState}
			invocationOutput.Guidance = []cliAction{{Kind: "inspect", Message: "Inspect the exact retained resolution receipt; if it is missing or changed, stop and preserve all workspace and recovery data without retrying, restarting or deploying."}}
		}
		info = new(airlockv1.SourceReconciliationInfo)
		if err := doProto(ctx, selected.baseURL, http.MethodGet, saved.Path, selected.token, nil, info); err != nil {
			return nil, fmt.Errorf("observe retained successful resolution without resubmitting: %w", err)
		}
		var retained airlockv1.SourceReconciliationInfo
		if err := protoUnmarshal.Unmarshal(raw, &retained); err != nil {
			return nil, err
		}
		if !proto.Equal(&retained, info) {
			return nil, errors.New("source resolution response changed")
		}
	} else {
		var err error
		info, err = observeSourceReconciliation(ctx, selected, saved, filepath.Join(sync.Area, "resolution-input"))
		if err != nil {
			return nil, err
		}
		if info.Expired {
			return nil, errors.New("resolution receipt expired; local edits are retained; explicitly use airlock recover --resolve --restart for a terminal child")
		}
		raw, err = protoMarshal.Marshal(info)
		if err != nil {
			return nil, err
		}
	}
	if info.ParentOperationId != parent.OperationId || len(info.Conflicts) != 0 || info.OperationId != sync.Journal.ResolutionID || info.RuntimeId != parent.RuntimeId || info.InputSourceState != sync.Journal.ResolutionState || info.ResultSourceState != sync.Journal.ResolutionState {
		return nil, errors.New("source resolution response differs from the retained conflict operation")
	}
	if err := sync.FinishResolution(raw, info.ResultSourceState); err != nil {
		return nil, err
	}
	if invocationOutput != nil {
		invocationOutput.Operation = &cliOperation{Kind: "source_reconciliation", Admission: "accepted", TaskID: info.OperationId, RuntimeID: info.RuntimeId, Target: selected.info.Name, UploadedSourceState: info.InputSourceState}
		invocationOutput.Guidance = []cliAction{sourceRecoveryAction(sync.Root, "Continue the exact retained resolution with --resolve; do not recover or readopt its parent, restart or deploy", "--resolve")}
	}
	return info, nil
}

func downloadReconciliationArtifact(ctx context.Context, selected selectedDeployment, info *airlockv1.SourceReconciliationInfo, artifact string) (string, error) {
	path := selected.path("/source/reconciliations/") + info.OperationId + "/" + artifact
	response, err := doAuthenticatedHTTP(ctx, selected.baseURL, selected.token, func(token string) (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, selected.baseURL+path, nil)
		if err == nil {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		return r, err
	})
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		return "", newHTTPStatusError(response.StatusCode, response.Status, data)
	}
	artifactRevision := info.ResultRevisionId
	if artifact == "source" {
		if _, err := sourceProjection(response.Header); err != nil {
			return "", err
		}
	}
	if artifact == "conflicts" {
		artifactRevision = info.ConflictArtifactRevisionId
	}
	if response.Header.Get("X-Airlock-Reconciliation-Operation") != info.OperationId || response.Header.Get("X-Airlock-Source-Revision") != artifactRevision {
		return "", errors.New("source artifact belongs to another operation/result")
	}
	f, err := os.CreateTemp("", "air-source-reconciliation-artifact-*")
	if err != nil {
		return "", err
	}
	complete := false
	defer func() {
		_ = f.Close()
		if !complete {
			_ = os.Remove(f.Name())
		}
	}()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(response.Body, (512<<20)+1))
	if err != nil {
		return "", err
	}
	if n > 512<<20 || hex.EncodeToString(hash.Sum(nil)) != response.Header.Get("X-Airlock-Reconciliation-Artifact-SHA256") {
		return "", errors.New("source artifact size/digest verification failed")
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	complete = true
	return f.Name(), nil
}

func adoptHostedReconciliation(ctx context.Context, selected selectedDeployment, sync *sourcebundle.SourceSync, info *airlockv1.SourceReconciliationInfo) error {
	if os.Getenv("AIRLOCK_DEVELOPMENT_SESSION") == "" {
		return nil
	}
	if sync.Journal.NativeAdopted == info.ResultOid {
		return nil
	}
	if state, err := sourcebundle.DeploymentDigest(sync.Root); err != nil || state != info.ResultSourceState {
		return sourcebundle.ErrSyncLocalChanged
	}
	path, err := downloadReconciliationArtifact(ctx, selected, info, "history")
	if err != nil {
		return err
	}
	defer os.Remove(path)
	command := exec.CommandContext(ctx, "/usr/local/bin/airlock-workspace-init", "--adopt-source", selected.flags.dir, path, info.BaseOid, info.ResultOid, info.ResultSourceState)
	if err := command.Run(); err != nil {
		if info.OperationId == sync.Journal.ResolutionID {
			return errors.New("hosted resolution source adoption was not confirmed; inspect airlock recover --status and continue only with airlock recover --resolve; preserve all recovery data and do not recover or readopt the parent, restart or deploy")
		}
		return errors.New("hosted native source adoption was not confirmed; stop and inspect airlock recover --status; preserve workspace and .airlock/local/source-sync contents without editing, copying over or deleting them; do not resolve or deploy before confirmed adoption and its checkpoint callback")
	}
	return sync.RecordNativeAdoption(info.ResultOid)
}

func stageReconciliationConflicts(ctx context.Context, selected selectedDeployment, sync *sourcebundle.SourceSync, info *airlockv1.SourceReconciliationInfo) error {
	if !deployUUIDRe.MatchString(info.ConflictArtifactRevisionId) || info.ConflictArtifactSourceState == "" {
		return errors.New("conflicted result omitted its retained side artifacts")
	}
	destination := filepath.Join(sync.Area, "conflicts")
	if _, err := os.Stat(destination); err == nil {
		state, err := sourcebundle.Digest(destination)
		if err != nil || state != info.ConflictArtifactSourceState {
			return errors.New("retained conflict side artifacts changed; inspect without overwriting them")
		}
		if err := sourcebundle.FlushTree(destination); err != nil {
			return err
		}
		return sync.RecordConflictArtifacts(info.ConflictArtifactSourceState)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	archive, err := downloadReconciliationArtifact(ctx, selected, info, "conflicts")
	if err != nil {
		return err
	}
	defer os.Remove(archive)
	stage, err := os.MkdirTemp(sync.Area, ".conflict-staging-*")
	if err != nil {
		return err
	}
	// An interrupted or unexplained staging tree is retained for inspection,
	// never swept by a retry or by successful cleanup of another operation.
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	state, extractErr := sourcebundle.ExtractArchiveStateBounded(f, stage, 30000, 300<<20)
	closeErr := f.Close()
	if err := errors.Join(extractErr, closeErr); err != nil {
		return err
	}
	if state != info.ConflictArtifactSourceState {
		return errors.New("conflict side artifact digest differs")
	}
	for index, conflict := range info.Conflicts {
		for _, version := range conflict.Stages {
			data, err := os.ReadFile(filepath.Join(stage, fmt.Sprint(index), fmt.Sprint(version.Stage)))
			if err != nil {
				return err
			}
			header := []byte(fmt.Sprintf("blob %d\x00", len(data)))
			var oid string
			if len(version.Oid) == 40 {
				hash := sha1.New()
				hash.Write(header)
				hash.Write(data)
				oid = hex.EncodeToString(hash.Sum(nil))
			} else if len(version.Oid) == 64 {
				hash := sha256.New()
				hash.Write(header)
				hash.Write(data)
				oid = hex.EncodeToString(hash.Sum(nil))
			} else {
				return errors.New("conflict side artifact has unsupported Git object identity")
			}
			if oid != version.Oid {
				return errors.New("conflict side bytes differ from their native Git identity")
			}
		}
	}
	return sync.PublishConflictArtifacts(stage, info.ConflictArtifactSourceState)
}

func reconciliationBinding(ctx context.Context, selected selectedDeployment, info *airlockv1.SourceReconciliationInfo) ([]byte, error) {
	binding, _, err := loadAgentBinding(selected.flags.dir)
	if err != nil {
		return nil, err
	}
	metadata, err := selected.sourceMetadata(ctx)
	if err != nil {
		return nil, err
	}
	info.ObservedTargetRevisionId, info.ObservedTargetEtag, info.ObservedTargetSourceState = metadata.Revision, metadata.ETag, metadata.State
	info.ObservedTargetGeneration, err = strconv.ParseInt(metadata.Generation, 10, 64)
	if err != nil {
		return nil, err
	}
	if metadata.ETag != info.TargetEtag {
		info.Outcome = "stale_target"
	}
	remote, exists := binding.remote(selected.remoteName)
	if !exists {
		remote = selected.app
	}
	if remote.Targets == nil {
		remote.Targets = make(map[string]targetSourceBinding)
	}
	state := remote.Targets[selected.info.Id]
	state.Name, state.OwnerUserID, state.SourceState, state.SourceETag = selected.info.Name, selected.info.OwnerUserId, metadata.State, metadata.ETag
	state.SourceProjection = metadata.Projection
	state.clearPending()
	remote.Targets[selected.info.Id] = state
	binding.putRemote(selected.remoteName, remote)
	binding.SourceBase = workspaceSourceBase{Origin: selected.baseURL, RuntimeID: selected.info.Id, RevisionID: info.ResultRevisionId}
	return encodeSourceBinding(binding)
}

func encodeSourceBinding(binding agentBinding) ([]byte, error) {
	// Reuse the canonical binding encoder without touching the live binding
	// before the file-application journal commits it as the final step.
	staging, err := os.MkdirTemp("", "air-source-sync-binding-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staging)
	if err := writeAgentBinding(staging, binding); err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.Join(staging, agentBindingPath))
}
