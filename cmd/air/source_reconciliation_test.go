package main

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	airlockv1 "github.com/airlockrun/agentsdk/internal/airlockv1"
	"github.com/airlockrun/agentsdk/sourcebundle"
	"github.com/airlockrun/agentsdk/wire"
	"github.com/google/uuid"
)

func TestPullMergeFileOnlyIdentityRecoveryAndResolution(t *testing.T) {
	for _, scenario := range []string{"clean", "json", "lost response", "failed receipt", "expired receipt", "local changed", "conflict", "expired parent", "failed resolution", "expired resolution"} {
		t.Run(scenario, func(t *testing.T) {
			conflicted := scenario == "conflict" || scenario == "expired parent" || scenario == "failed resolution" || scenario == "expired resolution"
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
			resultState, err := sourcebundle.Digest(result)
			if err != nil {
				t.Fatal(err)
			}
			remoteState, err := sourcebundle.Digest(remote)
			if err != nil {
				t.Fatal(err)
			}
			initialState, err := sourcebundle.Digest(root)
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
			server := newProductionTargetServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mutex.Lock()
				defer mutex.Unlock()
				prefix := "/api/v1/agents/" + app
				switch {
				case r.URL.Path == prefix:
					fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"source-sync"}}`, app)
				case r.URL.Path == prefix+"/source":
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
					info := infos[id]
					if info == nil {
						http.NotFound(w, r)
						return
					}
					if len(parts) == 1 {
						data, _ := protoMarshal.Marshal(info)
						w.Header().Set("Content-Type", "application/json")
						w.Write(data)
						return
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
				if scenario == "failed resolution" || scenario == "expired resolution" {
					if err == nil {
						t.Fatal("failed resolution not surfaced", err)
					}
					mustWrite(t, filepath.Join(root, "shared.txt"), "revised explicit resolution\n")
					err = cmdPull(append(args, "--resolve", "--restart"))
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
			if scenario == "conflict" || scenario == "expired parent" || scenario == "failed receipt" || scenario == "expired receipt" {
				wantPosts = 2
			}
			if scenario == "failed resolution" || scenario == "expired resolution" {
				wantPosts = 3
			}
			if count != wantPosts || published != 0 {
				t.Fatal("unexpected duplicate operation or publication", count, published)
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
