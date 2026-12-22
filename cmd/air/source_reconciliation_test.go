package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	airlockv1 "github.com/airlockrun/agentsdk/internal/airlockv1"
	"github.com/airlockrun/agentsdk/sourcebundle"
	"github.com/airlockrun/agentsdk/wire"
	"github.com/google/uuid"
)

func TestHostedResolutionRequiresConfirmedParentAdoption(t *testing.T) {
	for _, test := range []struct {
		name, adoption string
		retainedChild  bool
	}{
		{name: "unconfirmed parent"},
		{name: "wrong parent adoption", adoption: "different-result"},
		{name: "unconfirmed parent with retained child", retainedChild: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", uuid.NewString())
			root, result := t.TempDir(), t.TempDir()
			mustWrite(t, filepath.Join(root, "value"), "original\n")
			mustWrite(t, filepath.Join(result, "value"), "proposal\n")
			s, err := sourcebundle.OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			for _, step := range []func() error{
				func() error { return s.Begin(uuid.NewString(), []byte(`{}`)) },
				func() error { return s.SaveResponse([]byte(`{}`)) },
				func() error {
					state, err := sourcebundle.Digest(result)
					if err != nil {
						return err
					}
					return s.StageResult(result, state)
				},
				s.Apply,
			} {
				if err := step(); err != nil {
					t.Fatal(err)
				}
			}
			if test.adoption != "" {
				if err := s.RecordNativeAdoption(test.adoption); err != nil {
					t.Fatal(err)
				}
			}
			if test.retainedChild {
				if err := s.BeginResolution(uuid.NewString(), []byte(`{}`)); err != nil {
					t.Fatal(err)
				}
			}
			resolutionID := s.Journal.ResolutionID
			before, err := os.ReadFile(filepath.Join(s.Area, "journal.json"))
			if err != nil {
				t.Fatal(err)
			}
			requests := 0
			server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				t.Error("unconfirmed adoption made a resolution request")
				http.Error(w, "unexpected", 500)
			}))
			defer server.Close()
			parent := &airlockv1.SourceReconciliationInfo{ResultOid: "parent-result", Conflicts: []*airlockv1.SourceReconciliationConflict{{Path: "value"}}}
			_, err = resolveSourceReconciliation(context.Background(), selectedDeployment{baseURL: server.URL}, s, parent)
			if err == nil || !strings.Contains(err.Error(), "adoption is not confirmed") {
				t.Fatalf("unconfirmed adoption not rejected: %v", err)
			}
			after, err := os.ReadFile(filepath.Join(s.Area, "journal.json"))
			if err != nil || !bytes.Equal(before, after) || s.Journal.ResolutionID != resolutionID || requests != 0 {
				t.Fatal("blocked resolution changed retained state or uploaded", err)
			}
			if _, err := os.Stat(filepath.Join(s.Area, "resolution-input")); !test.retainedChild && !os.IsNotExist(err) {
				t.Fatal("blocked resolution froze input", err)
			}
			if data, err := os.ReadFile(filepath.Join(root, "value")); err != nil || string(data) != "proposal\n" {
				t.Fatal("blocked resolution changed workspace", err)
			}
		})
	}
}

func TestHostedResolutionInterruptedObservationAndAdoptionContinuation(t *testing.T) {
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", uuid.NewString())
	root, proposal := t.TempDir(), t.TempDir()
	mustWrite(t, filepath.Join(root, "value"), "original\n")
	mustWrite(t, filepath.Join(proposal, "value"), "conflict proposal\n")
	s, err := sourcebundle.OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	parent := &airlockv1.SourceReconciliationInfo{OperationId: uuid.NewString(), RuntimeId: uuid.NewString(), ResultRevisionId: uuid.NewString(), ResultOid: strings.Repeat("a", 40), Conflicts: []*airlockv1.SourceReconciliationConflict{{Path: "value"}}}
	parent.TargetRevisionId = uuid.NewString()
	parent.TargetEtag = (wire.SourceVersion{Revision: parent.TargetRevisionId, Generation: 1}).ETag()
	state, err := sourcebundle.Digest(proposal)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []func() error{
		func() error { return s.Begin(parent.OperationId, []byte(`{}`)) },
		func() error { return s.SaveResponse([]byte(`{}`)) },
		func() error { return s.StageResult(proposal, state) },
		s.Apply,
		func() error { return s.RecordNativeAdoption(parent.ResultOid) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(root, "value"), "explicit resolution\n")
	observations := 0
	var childID string
	childRevision := uuid.NewString()
	receiptMode := ""
	server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("continuation must observe the exact retained child, not resubmit it")
			http.Error(w, "unexpected", 500)
			return
		}
		id := filepath.Base(r.URL.Path)
		if childID != "" && childID != id {
			t.Error("continuation changed the child UUID")
		}
		childID = id
		observations++
		if receiptMode == "missing" {
			http.NotFound(w, r)
			return
		}
		if observations == 1 {
			http.Error(w, "interrupted observation", http.StatusServiceUnavailable)
			return
		}
		receipt := &airlockv1.SourceReconciliationInfo{
			OperationId: id, RuntimeId: parent.RuntimeId, ParentOperationId: parent.OperationId,
			InputSourceState: s.Journal.ResolutionState, TaskStatus: "succeeded", Outcome: "clean",
			TargetRevisionId: parent.TargetRevisionId, TargetGeneration: 1, TargetEtag: parent.TargetEtag,
			ResultRevisionId: childRevision, ResultSourceState: s.Journal.ResolutionState, ResultOid: strings.Repeat("b", 40),
		}
		if receiptMode == "changed" {
			receipt.ResultOid = strings.Repeat("c", 40)
		}
		data, err := protoMarshal.Marshal(receipt)
		if err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(data)
	}))
	defer server.Close()
	selected := selectedDeployment{baseURL: server.URL, token: testAccessToken, flags: targetFlags{dir: root}, app: agentRemoteBinding{AgentID: parent.RuntimeId}, info: &airlockv1.DeploymentInfo{Id: parent.RuntimeId, Name: "preview"}}
	if _, err := resolveSourceReconciliation(t.Context(), selected, s, parent); err == nil {
		t.Fatal("interruption not surfaced")
	}
	frozenID := s.Journal.ResolutionID
	if frozenID == "" || len(s.Journal.ResolutionResponse) != 0 {
		t.Fatal("interrupted child was not retained")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = sourcebundle.OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	child, err := resolveSourceReconciliation(t.Context(), selected, s, parent)
	if err != nil || child.OperationId != frozenID {
		t.Fatal("partial child observation recovery failed", err)
	}
	if err := s.RecordNativeAdoption(child.ResultOid); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = sourcebundle.OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolveSourceReconciliation(t.Context(), selected, s, parent); err != nil {
		t.Fatal("completed child adoption continuation rejected", err)
	}
	if s.Journal.ResolutionID != frozenID || observations != 3 {
		t.Fatal("resolution continuation changed identity", observations)
	}
	for _, renamed := range []bool{false, true} {
		t.Run(fmt.Sprintf("hosted binding renamed=%v", renamed), func(t *testing.T) {
			s.Journal.NewBinding = []byte("schema_version = 1\n")
			raw, err := json.Marshal(s.Journal)
			if err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(s.Area, "journal.json"), string(raw))
			if renamed {
				mustWrite(t, filepath.Join(root, agentBindingPath), string(s.Journal.NewBinding))
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = sourcebundle.OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			receipt := append([]byte(nil), s.Journal.ResolutionResponse...)
			if _, err := resolveSourceReconciliation(t.Context(), selected, s, parent); err != nil {
				t.Fatal("hosted binding continuation rejected", err)
			}
			if s.Journal.NativeAdopted != strings.Repeat("b", 40) || !bytes.Equal(receipt, s.Journal.ResolutionResponse) {
				t.Fatal("hosted continuation changed child identity or adoption")
			}
		})
	}
	for _, mode := range []string{"missing", "changed"} {
		t.Run(mode+" successful child receipt", func(t *testing.T) {
			receiptMode = mode
			before, err := os.ReadFile(filepath.Join(s.Area, "journal.json"))
			if err != nil {
				t.Fatal(err)
			}
			_, err = resolveSourceReconciliation(t.Context(), selected, s, parent)
			if err == nil {
				t.Fatal("missing or changed completed child was accepted")
			}
			after, readErr := os.ReadFile(filepath.Join(s.Area, "journal.json"))
			if readErr != nil || !bytes.Equal(before, after) {
				t.Fatal("failed observation changed retained receipt", readErr)
			}
		})
	}
}

func TestTerminalSourceResolutionGuidanceStopsInsteadOfRetrying(t *testing.T) {
	request := &airlockv1.SourceReconciliationRequest{OperationId: uuid.NewString(), ParentOperationId: uuid.NewString(), InputSourceState: "frozen"}
	runtime := uuid.NewString()
	server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := protoMarshal.Marshal(&airlockv1.SourceReconciliationInfo{OperationId: request.OperationId, RuntimeId: runtime, InputSourceState: request.InputSourceState, TaskStatus: "failed", Diagnostic: "resolved local snapshot omits the retained original local history"})
		if err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(data)
	}))
	defer server.Close()
	selected := selectedDeployment{baseURL: server.URL, token: testAccessToken, app: agentRemoteBinding{AgentID: runtime}, info: &airlockv1.DeploymentInfo{Id: runtime, Name: "preview"}}
	encoded, err := sourceSyncRequestBytes(selected, request)
	if err != nil {
		t.Fatal(err)
	}
	var saved sourceSyncRequest
	if err := json.Unmarshal(encoded, &saved); err != nil {
		t.Fatal(err)
	}
	previous := invocationOutput
	invocationOutput = &cliResult{Operation: &cliOperation{}, Guidance: []cliAction{sourceRecoveryAction("workspace", "Resume")}}
	defer func() { invocationOutput = previous }()
	_, err = observeSourceReconciliation(t.Context(), selected, saved, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "omits the retained original local history") {
		t.Fatal("terminal child diagnostic missing", err)
	}
	if len(invocationOutput.Guidance) != 1 || invocationOutput.Guidance[0].Executable != "" || !strings.Contains(invocationOutput.Guidance[0].Message, "Do not deploy, automatically retry or restart") {
		t.Fatalf("terminal child has retry guidance: %+v", invocationOutput.Guidance)
	}
}

func sourceRecoveryTreeState(t *testing.T, root string) map[string]string {
	t.Helper()
	state := make(map[string]string)
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			state[relative] = "directory"
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		state[relative] = fmt.Sprintf("%x", sha256.Sum256(data))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestPullMergeFileOnlyIdentityRecoveryAndResolution(t *testing.T) {
	for _, scenario := range []string{"clean", "json", "lost response", "failed receipt", "expired receipt", "local changed", "conflict", "expired parent", "failed resolution", "expired resolution", "completed child recovery", "completed child recovery after binding rename"} {
		t.Run(scenario, func(t *testing.T) {
			completedChild := strings.HasPrefix(scenario, "completed child recovery")
			conflicted := scenario == "conflict" || scenario == "expired parent" || scenario == "failed resolution" || scenario == "expired resolution" || completedChild
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
			// These are file-only workspaces, not Git repositories. Any accidental
			// local Git invocation fails instead of passing through a developer Git.
			installTestLauncher(t, false)
			root, remote, result, conflictSides := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
			for _, dir := range []string{root, remote, result} {
				mustWrite(t, filepath.Join(dir, "go.mod"), "module fixture\n")
			}
			mustWrite(t, filepath.Join(root, "shared.txt"), "base\n")
			mustWrite(t, filepath.Join(root, "local.txt"), "local\n")
			mustWrite(t, filepath.Join(remote, "shared.txt"), "remote\n")
			mustWrite(t, filepath.Join(remote, "remote.txt"), "remote-only\n")
			if err := sourcebundle.Mirror(remote, result); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(result, "local.txt"), "local\n")
			mustWrite(t, filepath.Join(result, "shared.txt"), "merged\n")
			if conflicted {
				mustWrite(t, filepath.Join(result, "shared.txt"), "<<<<<<< HEAD\nremote\n=======\nlocal\n>>>>>>> incoming\n")
			}
			if scenario == "conflict" {
				mustWrite(t, filepath.Join(root, ".airlockignore"), "private/\n")
				mustWrite(t, filepath.Join(result, ".airlockignore"), "private/\n")
				mustWrite(t, filepath.Join(root, "private/key"), "private bytes")
			}
			resultState, err := sourcebundle.Digest(result)
			if err != nil {
				t.Fatal(err)
			}
			remoteState, err := sourcebundle.Digest(remote)
			if err != nil {
				t.Fatal(err)
			}
			initialState, err := sourcebundle.DeploymentDigest(root)
			if err != nil {
				t.Fatal(err)
			}
			const app = "11111111-1111-4111-8111-111111111111"
			base, target, resultRevision, artifactRevision := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
			etag := (wire.SourceVersion{Revision: target, Generation: 2}).ETag()
			infos := map[string]*airlockv1.SourceReconciliationInfo{}
			artifacts := map[string]string{}
			var mutex sync.Mutex
			posts, publications := 0, 0
			lost := false
			bindingInterrupted := false
			bindingGenerationClosed := false
			receiptMode := ""
			historyDownloads := 0
			var finalBinding []byte
			server := newProductionTargetServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mutex.Lock()
				defer mutex.Unlock()
				prefix := "/api/v1/agents/" + app
				switch {
				case r.URL.Path == prefix:
					fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"source-sync"}}`, app)
				case r.URL.Path == prefix+"/source":
					if bindingGenerationClosed {
						t.Error("recovery attempted to regenerate its journaled final binding")
						http.Error(w, "unexpected final binding regeneration", http.StatusServiceUnavailable)
						return
					}
					if completedChild && posts == 2 && !bindingInterrupted {
						bindingInterrupted = true
						http.Error(w, "binding observation interrupted after child completion", http.StatusServiceUnavailable)
						return
					}
					if r.Method == http.MethodPut {
						publications++
						http.Error(w, "unexpected publish", 500)
						return
					}
					w.Header().Set("ETag", quoteETag(etag))
					w.Header().Set(wire.SourceStateHeader, remoteState)
					w.Header().Set(wire.SourceRevisionHeader, target)
					w.Header().Set(wire.SourceGenerationHeader, "2")
				case strings.HasPrefix(r.URL.Path, prefix+"/source/reconciliations/"):
					parts := strings.Split(strings.TrimPrefix(r.URL.Path, prefix+"/source/reconciliations/"), "/")
					id := parts[0]
					if r.Method == http.MethodPost {
						reader, err := r.MultipartReader()
						if err != nil {
							t.Error(err)
							http.Error(w, "multipart", 400)
							return
						}
						part, err := reader.NextPart()
						if err != nil {
							t.Error(err)
							http.Error(w, "metadata", 400)
							return
						}
						metadata, err := io.ReadAll(part)
						if err != nil {
							t.Error(err)
							return
						}
						var request airlockv1.SourceReconciliationRequest
						if err := protoUnmarshal.Unmarshal(metadata, &request); err != nil {
							t.Error(err)
							http.Error(w, "request", 400)
							return
						}
						part, err = reader.NextPart()
						if err != nil {
							t.Error(err)
							return
						}
						input := t.TempDir()
						state, err := sourcebundle.ExtractArchiveState(part, input)
						if scenario == "conflict" {
							if _, statErr := os.Stat(filepath.Join(input, "private/key")); !os.IsNotExist(statErr) {
								t.Error("private input sent to reconciliation")
							}
							if r.Header.Get(wire.SourceProjectionHeader) != "1" {
								t.Error("missing reconciliation projection")
							}
						}
						if err != nil || state != request.InputSourceState || request.OperationId != id {
							t.Error("input identity", err)
							http.Error(w, "identity", 400)
							return
						}
						posts++
						info := &airlockv1.SourceReconciliationInfo{OperationId: id, RuntimeId: app, TaskStatus: "succeeded", Outcome: "clean", InputSourceState: state, BaseRuntimeId: app, BaseRevisionId: base, TargetRevisionId: target, TargetGeneration: 2, TargetEtag: etag, ResultRevisionId: resultRevision, ResultSourceState: resultState, ResultOid: strings.Repeat("a", 40)}
						artifacts[id] = result
						if scenario == "expired parent" && posts > 1 {
							info.ResultSourceState, artifacts[id] = state, input
						}
						if scenario == "failed receipt" && posts == 1 {
							info.TaskStatus = "failed"
							info.Diagnostic = "interrupted private preparation"
						}
						if request.ParentOperationId != "" {
							if len(request.ResolvedPaths) != 1 || request.ResolvedPaths[0] != "shared.txt" {
								t.Error("resolution acknowledgements missing")
							}
							info.ParentOperationId = request.ParentOperationId
							info.ResultRevisionId = uuid.NewString()
							info.ResultOid = strings.Repeat("b", 40)
							info.ResultSourceState = state
							artifacts[id] = input
							if scenario == "failed resolution" && posts == 2 {
								info.TaskStatus = "failed"
								info.Diagnostic = "private resolution interrupted"
							}
						} else if conflicted && !(scenario == "expired parent" && posts > 1) {
							info.Outcome = "conflicted"
							info.ConflictArtifactRevisionId = artifactRevision
							conflict := &airlockv1.SourceReconciliationConflict{Path: "shared.txt"}
							for index, value := range []string{"base\n", "remote\n", "local\n"} {
								stage := uint32(index + 1)
								path := filepath.Join(conflictSides, "0", fmt.Sprint(stage))
								if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
									t.Error(err)
									return
								}
								if err := os.WriteFile(path, []byte(value), 0600); err != nil {
									t.Error(err)
									return
								}
								hash := sha1.Sum(append([]byte(fmt.Sprintf("blob %d\x00", len(value))), []byte(value)...))
								conflict.Stages = append(conflict.Stages, &airlockv1.SourceReconciliationStage{Stage: stage, Oid: hex.EncodeToString(hash[:]), Mode: "100644"})
							}
							info.Conflicts = []*airlockv1.SourceReconciliationConflict{conflict}
							info.ConflictArtifactSourceState, err = sourcebundle.Digest(conflictSides)
							if err != nil {
								t.Error(err)
								return
							}
						}
						if scenario == "expired receipt" && posts == 1 || scenario == "expired resolution" && posts == 2 {
							info.Expired = true
						}
						infos[id] = info
						if scenario == "lost response" && !lost {
							lost = true
							connection, _, err := w.(http.Hijacker).Hijack()
							if err != nil {
								t.Error(err)
								return
							}
							connection.Close()
							return
						}
						data, _ := protoMarshal.Marshal(info)
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusAccepted)
						w.Write(data)
						return
					}
					if receiptMode == "missing all" {
						http.NotFound(w, r)
						return
					}
					info := infos[id]
					if info == nil {
						http.NotFound(w, r)
						return
					}
					if len(parts) == 1 {
						if info.ParentOperationId != "" && receiptMode == "missing" {
							http.NotFound(w, r)
							return
						}
						data, _ := protoMarshal.Marshal(info)
						if info.ParentOperationId != "" && receiptMode == "changed" {
							data = []byte(strings.ReplaceAll(string(data), info.ResultOid, strings.Repeat("c", 40)))
						}
						w.Header().Set("Content-Type", "application/json")
						w.Write(data)
						return
					}
					if parts[1] == "history" {
						historyDownloads++
					}
					var archive bytes.Buffer
					artifactDir, revision := artifacts[id], info.ResultRevisionId
					if parts[1] == "conflicts" {
						artifactDir, revision = conflictSides, info.ConflictArtifactRevisionId
					}
					if _, err := sourcebundle.WriteArchive(&archive, artifactDir); err != nil {
						t.Error(err)
						return
					}
					if scenario == "local changed" && parts[1] == "source" {
						if err := os.WriteFile(filepath.Join(root, "local.txt"), []byte("new local edit\n"), 0600); err != nil {
							t.Error(err)
							return
						}
					}
					hash := sha256.Sum256(archive.Bytes())
					w.Header().Set("X-Airlock-Reconciliation-Artifact-SHA256", hex.EncodeToString(hash[:]))
					w.Header().Set("X-Airlock-Reconciliation-Operation", id)
					w.Header().Set("X-Airlock-Source-Revision", revision)
					w.Write(archive.Bytes())
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			if err := saveLoginCredentials(server.URL, "sync@example.com", testAccessToken, ""); err != nil {
				t.Fatal(err)
			}
			binding := agentBinding{SourceBase: workspaceSourceBase{Origin: server.URL, RuntimeID: app, RevisionID: base}}
			binding.putRemote(defaultRemoteName, agentRemoteBinding{AirlockURL: server.URL, AgentID: app, Slug: "source-sync", Targets: map[string]targetSourceBinding{app: {Name: "production", SourceState: initialState}}})
			if err := writeAgentBinding(root, binding); err != nil {
				t.Fatal(err)
			}
			args := []string{root, "--target", "production", "--merge"}
			if scenario == "json" {
				output, createErr := os.CreateTemp(t.TempDir(), "output-*.json")
				if createErr != nil {
					t.Fatal(createErr)
				}
				defer output.Close()
				arguments := append([]string{"pull"}, args...)
				arguments = append(arguments, "--json")
				err = invokeCLI(arguments, output)
				if _, seekErr := output.Seek(0, io.SeekStart); seekErr != nil {
					t.Fatal(seekErr)
				}
				encoded, readErr := io.ReadAll(output)
				if readErr != nil {
					t.Fatal(readErr)
				}
				var envelope struct {
					Status    string         `json:"status"`
					Data      map[string]any `json:"data"`
					Operation *cliOperation  `json:"operation"`
				}
				if decodeErr := json.Unmarshal(encoded, &envelope); decodeErr != nil || envelope.Status != "completed" || envelope.Data["operationId"] == nil || envelope.Operation == nil || envelope.Operation.Kind != "source_reconciliation" || envelope.Operation.Admission != "accepted" {
					t.Fatalf("source JSON contract: %s (%v)", encoded, decodeErr)
				}
			} else {
				err = cmdPull(args)
			}
			if scenario == "lost response" {
				if err == nil || !strings.Contains(err.Error(), "unknown") {
					t.Fatal("lost response not retained", err)
				}
				if actual, readErr := sourcebundle.Digest(root); readErr != nil || actual != initialState {
					t.Fatal("unknown admission changed files", readErr)
				}
				err = cmdPull(args)
			}
			if scenario == "failed receipt" || scenario == "expired receipt" {
				if err == nil {
					t.Fatal("failed receipt not surfaced", err)
				}
				if actual, readErr := sourcebundle.Digest(root); readErr != nil || actual != initialState {
					t.Fatal("failed operation changed source", readErr)
				}
				err = cmdPull(append(args, "--restart"))
				retained, readErr := os.ReadDir(filepath.Join(root, ".airlock/local/source-sync/retained"))
				if readErr != nil || len(retained) != 1 {
					t.Fatal("failed receipt originals not retained", readErr)
				}
			}
			if scenario == "local changed" {
				if !errors.Is(err, sourcebundle.ErrSyncLocalChanged) {
					t.Fatal("late local edit not detected", err)
				}
				if data, readErr := os.ReadFile(filepath.Join(root, "local.txt")); readErr != nil || string(data) != "new local edit\n" {
					t.Fatal("late edit overwritten", readErr)
				}
			} else if conflicted {
				if err == nil || !strings.Contains(err.Error(), "explicit conflict resolution") {
					t.Fatal("conflict not surfaced", err)
				}
				after, _, readErr := loadAgentBinding(root)
				if readErr != nil || after.SourceBase.RevisionID != base {
					t.Fatal("conflict proposal advertised as a resolved base", readErr)
				}
				if data, readErr := os.ReadFile(filepath.Join(root, ".airlock/local/source-sync/conflicts/0/1")); readErr != nil || string(data) != "base\n" {
					t.Fatal("actual base-side artifact missing", readErr)
				}
				mustWrite(t, filepath.Join(root, "shared.txt"), "explicitly resolved\n")
				if scenario == "expired parent" {
					mutex.Lock()
					for _, info := range infos {
						info.Expired = true
					}
					mutex.Unlock()
					err = cmdPull(append(args, "--restart"))
				} else {
					err = cmdPull(append(args, "--resolve"))
				}
				if completedChild {
					// Observe the interrupted completion's actual recovery CLI
					// envelope before acknowledging native adoption.
					s, openErr := sourcebundle.OpenSourceSync(root)
					if openErr != nil {
						t.Fatal(openErr)
					}
					descriptor, validateErr := s.ValidateRecoveryExecutable()
					if validateErr != nil {
						t.Fatal(validateErr)
					}
					recoveryArgs := []string{"_recover-source", root, s.Journal.ID, descriptor.SHA256, "--resolve", "--json"}
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					// Keep binding interrupted for this explicit continuation.
					mutex.Lock()
					bindingInterrupted = false
					mutex.Unlock()
					output, createErr := os.CreateTemp(t.TempDir(), "interrupted-resolution-*.json")
					if createErr != nil {
						t.Fatal(createErr)
					}
					defer output.Close()
					err = invokeCLI(recoveryArgs, output)
					data, readErr := os.ReadFile(output.Name())
					if readErr != nil {
						t.Fatal(readErr)
					}
					var envelope cliResult
					if decodeErr := json.Unmarshal(data, &envelope); decodeErr != nil || len(envelope.Guidance) != 1 || !slices.Contains(envelope.Guidance[0].Args, "--resolve") {
						t.Fatalf("interrupted child CLI guidance: %s (%v)", data, decodeErr)
					}
				}
				if scenario == "failed resolution" || scenario == "expired resolution" {
					if err == nil {
						t.Fatal("failed resolution not surfaced", err)
					}
					mustWrite(t, filepath.Join(root, "shared.txt"), "revised explicit resolution\n")
					err = cmdPull(append(args, "--resolve", "--restart"))
				}
				if completedChild {
					if err == nil {
						t.Fatal("child completion interruption was not surfaced")
					}
					s, openErr := sourcebundle.OpenSourceSync(root)
					if openErr != nil {
						t.Fatal(openErr)
					}
					if len(s.Journal.ResolutionResponse) == 0 {
						t.Fatal("completed child receipt missing")
					}
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					for _, missing := range []string{"", "missing", "missing all"} {
						for _, resolve := range []bool{false, true} {
							t.Run(fmt.Sprintf("completed child restart receipt=%q resolve=%v", missing, resolve), func(t *testing.T) {
								mutex.Lock()
								receiptMode = missing
								beforePosts := posts
								mutex.Unlock()
								before := sourceRecoveryTreeState(t, root)
								restartArgs := append(slices.Clone(args), "--restart")
								if resolve {
									restartArgs = append(restartArgs, "--resolve")
								}
								if err := cmdPull(restartArgs); err == nil || !strings.Contains(err.Error(), "completed source resolution cannot be restarted") {
									t.Fatal("completed child restart was not refused", err)
								}
								if after := sourceRecoveryTreeState(t, root); !maps.Equal(before, after) {
									t.Fatal("rejected restart changed source, binding or recovery data")
								}
								mutex.Lock()
								if posts != beforePosts {
									t.Error("rejected restart submitted source", posts, beforePosts)
								}
								receiptMode = ""
								mutex.Unlock()
							})
						}
					}
					s, openErr = sourcebundle.OpenSourceSync(root)
					if openErr != nil {
						t.Fatal(openErr)
					}
					// Model a confirmed hosted child adoption followed by an
					// interruption before binding. Ordinary parent recovery must
					// refuse this journal through the CLI dispatch path.
					if err := s.RecordNativeAdoption(strings.Repeat("b", 40)); err != nil {
						t.Fatal(err)
					}
					var child airlockv1.SourceReconciliationInfo
					if err := protoUnmarshal.Unmarshal(s.Journal.ResolutionResponse, &child); err != nil {
						t.Fatal(err)
					}
					currentBinding, _, loadErr := loadAgentBinding(root)
					if loadErr != nil {
						t.Fatal(loadErr)
					}
					remoteBinding, ok := currentBinding.remote(defaultRemoteName)
					if !ok {
						t.Fatal("fixture remote missing")
					}
					selected := selectedDeployment{baseURL: server.URL, token: testAccessToken, flags: targetFlags{dir: root, target: "production"}, remoteName: defaultRemoteName, app: remoteBinding, info: &airlockv1.DeploymentInfo{Id: app, Name: "production"}}
					finalBinding, err = reconciliationBinding(t.Context(), selected, &child)
					if err != nil {
						t.Fatal(err)
					}
					// Persist the intended binding before simulating either side
					// of its atomic replacement, with files_applied still durable.
					s.Journal.NewBinding = finalBinding
					journalBytes, marshalErr := json.Marshal(s.Journal)
					if marshalErr != nil {
						t.Fatal(marshalErr)
					}
					mustWrite(t, filepath.Join(s.Area, "journal.json"), string(journalBytes))
					if strings.HasSuffix(scenario, "after binding rename") {
						replacement := filepath.Join(root, ".airlock/local/binding-replacement")
						mustWrite(t, replacement, string(finalBinding))
						if err := os.Rename(replacement, filepath.Join(root, agentBindingPath)); err != nil {
							t.Fatal(err)
						}
					}
					mutex.Lock()
					bindingGenerationClosed = true
					mutex.Unlock()
					before, readErr := os.ReadFile(filepath.Join(s.Area, "journal.json"))
					if readErr != nil {
						t.Fatal(readErr)
					}
					descriptor, validateErr := s.ValidateRecoveryExecutable()
					if validateErr != nil {
						t.Fatal(validateErr)
					}
					recoveryArgs := []string{"_recover-source", root, s.Journal.ID, descriptor.SHA256}
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					output, createErr := os.CreateTemp(t.TempDir(), "recovery-guidance-*.json")
					if createErr != nil {
						t.Fatal(createErr)
					}
					defer output.Close()
					err = invokeCLI(append(recoveryArgs, "--json"), output)
					if err == nil || !strings.Contains(err.Error(), "parent recovery is refused") {
						t.Fatal("ordinary recovery accepted completed child", err)
					}
					data, readErr := os.ReadFile(output.Name())
					if readErr != nil {
						t.Fatal(readErr)
					}
					var envelope cliResult
					if err := json.Unmarshal(data, &envelope); err != nil || len(envelope.Guidance) != 1 || !slices.Contains(envelope.Guidance[0].Args, "--resolve") {
						t.Fatalf("completed child CLI guidance: %s (%v)", data, err)
					}
					after, readErr := os.ReadFile(filepath.Join(root, ".airlock/local/source-sync/journal.json"))
					if readErr != nil || !bytes.Equal(before, after) {
						t.Fatal("ordinary recovery modified completed child", readErr)
					}
					if strings.HasSuffix(scenario, "after binding rename") {
						for _, failure := range []string{"unrelated binding", "no completed receipt", "wrong result", "changed workspace", "missing receipt", "changed receipt"} {
							t.Run(failure, func(t *testing.T) {
								damaged := s.Journal
								switch failure {
								case "unrelated binding":
									mustWrite(t, filepath.Join(root, agentBindingPath), string(finalBinding)+"\n# unrelated bytes\n")
								case "no completed receipt":
									damaged.ResolutionResponse = nil
								case "wrong result":
									damaged.Result = damaged.InputState
								case "changed workspace":
									mustWrite(t, filepath.Join(root, "shared.txt"), "late edit\n")
								case "missing receipt", "changed receipt":
									mutex.Lock()
									receiptMode = strings.TrimSuffix(failure, " receipt")
									mutex.Unlock()
								}
								raw, marshalErr := json.Marshal(damaged)
								if marshalErr != nil {
									t.Fatal(marshalErr)
								}
								mustWrite(t, filepath.Join(root, ".airlock/local/source-sync/journal.json"), string(raw))
								before := sourceRecoveryTreeState(t, root)
								if err := invokeCLI(append(recoveryArgs, "--resolve"), output); err == nil {
									t.Fatal("invalid binding continuation accepted")
								}
								if after := sourceRecoveryTreeState(t, root); !maps.Equal(before, after) {
									t.Fatal("rejected continuation changed workspace or recovery data")
								}
								mustWrite(t, filepath.Join(root, ".airlock/local/source-sync/journal.json"), string(journalBytes))
								mustWrite(t, filepath.Join(root, agentBindingPath), string(finalBinding))
								mustWrite(t, filepath.Join(root, "shared.txt"), "explicitly resolved\n")
								mutex.Lock()
								receiptMode = ""
								if posts != 2 || historyDownloads != 0 {
									t.Error("recovery resubmitted source or downloaded parent history", posts, historyDownloads)
								}
								mutex.Unlock()
							})
						}
					}
					err = invokeCLI(append(recoveryArgs, "--resolve"), output)
					if data, readErr := os.ReadFile(filepath.Join(root, agentBindingPath)); readErr != nil || !bytes.Equal(data, finalBinding) {
						t.Fatal("recovery changed the exact journaled binding", readErr)
					}
				}
				if err != nil {
					t.Fatal("resolution", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			mutex.Lock()
			count, published := posts, publications
			mutex.Unlock()
			wantPosts := 1
			if scenario == "conflict" || scenario == "expired parent" || scenario == "failed receipt" || scenario == "expired receipt" || completedChild {
				wantPosts = 2
			}
			if scenario == "failed resolution" || scenario == "expired resolution" {
				wantPosts = 3
			}
			if count != wantPosts || published != 0 {
				t.Fatal("unexpected duplicate operation or publication", count, published)
			}
			if scenario == "conflict" {
				if data, err := os.ReadFile(filepath.Join(root, "private/key")); err != nil || string(data) != "private bytes" {
					t.Fatal("private file lost after resolution", err)
				}
			}
			if scenario != "local changed" {
				if _, err := os.Stat(filepath.Join(root, ".airlock/local/source-sync/journal.json")); !os.IsNotExist(err) {
					t.Fatal("completed journal retained", err)
				}
				if data, err := os.ReadFile(filepath.Join(root, "local.txt")); err != nil || string(data) != "local\n" {
					t.Fatal("local input lost", err)
				}
			}
		})
	}
}

func TestSourceReceiptRetirementRequiresAuthenticatedTerminalIdentity(t *testing.T) {
	for _, scenario := range []struct {
		name                  string
		status                int
		task                  string
		expired, wrong, allow bool
	}{
		{"expired terminal", 200, "succeeded", true, false, true},
		{"expired running", 200, "running", true, false, false},
		{"expired wrong identity", 200, "succeeded", true, true, false},
		{"generic conflict", 409, "", false, false, false},
		{"unauthorized", 401, "", false, false, false},
		{"forbidden", 403, "", false, false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			const runtime = "11111111-1111-4111-8111-111111111111"
			id := uuid.NewString()
			server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+testAccessToken {
					t.Error("receipt lookup is not authenticated")
				}
				if scenario.status != 200 {
					http.Error(w, "not an expiry receipt", scenario.status)
					return
				}
				operation := id
				if scenario.wrong {
					operation = uuid.NewString()
				}
				data, err := protoMarshal.Marshal(&airlockv1.SourceReconciliationInfo{OperationId: operation, RuntimeId: runtime, InputSourceState: "frozen", TaskStatus: scenario.task, Expired: scenario.expired})
				if err != nil {
					t.Error(err)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Write(data)
			}))
			defer server.Close()
			if err := saveLoginCredentials(server.URL, "sync@example.com", testAccessToken, ""); err != nil {
				t.Fatal(err)
			}
			selected := selectedDeployment{baseURL: server.URL, token: testAccessToken, app: agentRemoteBinding{AgentID: runtime}, info: &airlockv1.DeploymentInfo{Id: runtime, Name: "production"}}
			raw, err := json.Marshal(sourceSyncRequest{Origin: server.URL, RuntimeID: runtime, Path: selected.path("/source/reconciliations/") + id})
			if err != nil {
				t.Fatal(err)
			}
			err = requireTerminalSourceReceipt(t.Context(), selected, raw, id, "frozen")
			if (err == nil) != scenario.allow {
				t.Fatalf("retirement decision: %v", err)
			}
		})
	}
}
