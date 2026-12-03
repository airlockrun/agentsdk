package agentsdk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airlockrun/agentsdk/connector"
	"github.com/airlockrun/agentsdk/connector/protocol"
	"github.com/airlockrun/agentsdk/wire"
)

func TestConnectorExportDurableAdmissionAndFinalizedObservation(t *testing.T) {
	contract := connector.DefineContract("io.airlockrun.transfer_test")
	directory := connector.DefineDirectory(contract, "files", connector.DirectoryOptions{Revision: 1, Read: true})
	admissionCtx, cancelAdmission := context.WithCancel(t.Context())
	defer cancelAdmission()
	identity, err := connector.NewRequest(admissionCtx)
	if err != nil {
		t.Fatal(err)
	}
	executionDeadline := time.Now().Add(24 * time.Hour)
	options := ConnectorJobOptions{Request: identity, Deadline: executionDeadline}
	file := FileInfo{Path: "downloads/movie.mkv", Filename: "movie.mkv", Size: 20 << 30, ContentType: "video/x-matroska", LastModified: time.Now().UTC()}
	output, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	posts, gets, cancellations := 0, 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method + " " + r.URL.Path {
		case "POST /api/agent/connectors/worker/directories/files/export":
			posts++
			if r.Header.Get(protocol.RequestIDHeader) != identity.ID.String() || r.Header.Get(protocol.RequestDeadlineHeader) != identity.Deadline.UTC().Format(time.RFC3339Nano) || r.Header.Get(protocol.RequestContractVersionHeader) != "2" || r.Header.Get(protocol.ExecutionDeadlineHeader) != executionDeadline.UTC().Format(time.RFC3339Nano) {
				t.Errorf("headers = %v", r.Header)
			}
			var request ConnectorExportRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Path != "movie.mkv" || request.Destination != file.Path {
				t.Errorf("request = %+v, %v", request, err)
			}
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(protocol.CommandCallResponse{JobID: "transfer", Status: "queued"})
		case "GET /api/agent/connectors/worker/directories/files/transfers/transfer":
			gets++
			result := wire.ConnectorJobInfo{JobID: "transfer", Status: "running", Progress: &wire.ConnectorJobProgress{Phase: "finalizing"}}
			if gets > 1 {
				result.Status, result.Output = "success", output
			}
			_ = json.NewEncoder(w).Encode(result)
		case "DELETE /api/agent/connectors/worker/directories/files/transfers/transfer":
			cancellations++
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected route: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	agent := New(Config{Description: "transfer tests"})
	handle := agent.RegisterConnector(&Connector{Slug: "worker", Description: "Worker files.", Requires: connector.Require(directory)})
	agent.phase, agent.client = agentRunning, newAirlockClient(server.URL, "token", server.Client())
	request := ConnectorExportRequest{Path: "movie.mkv", Destination: file.Path}
	job, err := handle.Export(admissionCtx, options, directory, request)
	if err != nil || job.ID() != "transfer" {
		t.Fatalf("admission = %v, %v", job, err)
	}
	retry, err := handle.Export(admissionCtx, options, directory, request)
	if err != nil || retry.ID() != job.ID() {
		t.Fatalf("retry = %v, %v", retry, err)
	}
	cancelAdmission()
	restored, err := handle.OpenExportTask(directory, job.ID())
	if err != nil {
		t.Fatal(err)
	}
	info, err := restored.Get(t.Context())
	if err != nil || info.Status != "running" || info.Progress.Phase != "finalizing" {
		t.Fatalf("observation = %+v, %v", info, err)
	}
	result, err := restored.Wait(t.Context())
	if err != nil || result.Output.Size != 20<<30 || result.Output.Path != file.Path || result.Output.Filename != file.Filename {
		t.Fatalf("finalized result = %+v, %v", result, err)
	}
	if err := job.Cancel(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if posts != 2 || gets != 2 || cancellations != 1 {
		t.Fatalf("requests: posts=%d gets=%d cancellations=%d", posts, gets, cancellations)
	}
}

func TestConnectorImportDurableAdmission(t *testing.T) {
	contract := connector.DefineContract("io.airlockrun.import_test")
	directory := connector.DefineDirectory(contract, "files", connector.DirectoryOptions{Revision: 1, Write: true})
	entry := protocol.DirectoryEntry{Path: "movie.mkv", Name: "movie.mkv", Size: 20 << 30}
	output, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/agent/connectors/worker/directories/files/import":
			var request ConnectorImportRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Source != "uploads/movie.mkv" || request.Path != entry.Path || !request.Overwrite {
				t.Errorf("request = %+v, %v", request, err)
			}
			if r.Header.Get(protocol.ExecutionDeadlineHeader) == "" {
				t.Error("missing execution deadline")
			}
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(protocol.CommandCallResponse{JobID: "import", Status: "queued"})
		case "GET /api/agent/connectors/worker/directories/files/transfers/import":
			_ = json.NewEncoder(w).Encode(wire.ConnectorJobInfo{JobID: "import", Status: "success", Output: output})
		default:
			t.Errorf("unexpected route: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	agent := New(Config{Description: "import tests"})
	handle := agent.RegisterConnector(&Connector{Slug: "worker", Description: "Worker files.", Requires: connector.Require(directory)})
	agent.phase, agent.client = agentRunning, newAirlockClient(server.URL, "token", server.Client())
	job, err := handle.Import(t.Context(), ConnectorJobOptions{Request: newConnectorRequest(t), Deadline: time.Now().Add(time.Hour)}, directory, ConnectorImportRequest{Source: "uploads/movie.mkv", Path: entry.Path, Overwrite: true})
	if err != nil {
		t.Fatal(err)
	}
	restored, err := handle.OpenImportTask(directory, job.ID())
	if err != nil {
		t.Fatal(err)
	}
	result, err := restored.Wait(t.Context())
	if err != nil || result.Output.Size != entry.Size || result.Output.Path != entry.Path {
		t.Fatalf("import result = %+v, %v", result, err)
	}
}

func TestConnectorTransferRejectsMissingExecutionDeadlineAndTaskID(t *testing.T) {
	contract := connector.DefineContract("io.airlockrun.transfer_validation")
	directory := connector.DefineDirectory(contract, "files", connector.DirectoryOptions{Revision: 1, Read: true})
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"status":"queued"}`))
	}))
	defer server.Close()
	agent := New(Config{Description: "transfer validation"})
	handle := agent.RegisterConnector(&Connector{Slug: "worker", Description: "Worker files.", Requires: connector.Require(directory)})
	agent.phase, agent.client = agentRunning, newAirlockClient(server.URL, "token", server.Client())
	options := ConnectorJobOptions{Request: newConnectorRequest(t)}
	if _, err := handle.OpenExportTask(directory, ""); err == nil {
		t.Fatal("empty stored task ID accepted")
	}
	if _, err := handle.OpenImportTask(directory, "import"); err == nil {
		t.Fatal("undeclared import capability accepted")
	}
	if _, err := handle.Export(t.Context(), options, directory, ConnectorExportRequest{}); err == nil || !strings.Contains(err.Error(), "execution deadline") {
		t.Fatalf("missing deadline = %v", err)
	}
	if calls != 0 {
		t.Fatal("invalid deadline reached host")
	}
	options.Deadline = time.Now().Add(time.Hour)
	if _, err := handle.Export(t.Context(), options, directory, ConnectorExportRequest{}); err == nil || !strings.Contains(err.Error(), "empty connector transfer task ID") {
		t.Fatalf("empty admission = %v", err)
	}
}

func TestConnectorExportRejectsIntermediateMultipartOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(wire.ConnectorJobInfo{JobID: "transfer", Status: "success", Output: json.RawMessage(`{"parts":[],"size":21474836480,"sha256":"digest"}`)})
	}))
	defer server.Close()
	agent := New(Config{Description: "finalized output validation"})
	agent.phase, agent.client = agentRunning, newAirlockClient(server.URL, "token", server.Client())
	job := &ConnectorJobHandle[FileInfo]{agent: agent, need: "worker", directory: "files", id: "transfer"}
	if _, err := job.Wait(t.Context()); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("intermediate connector output accepted: %v", err)
	}
}
