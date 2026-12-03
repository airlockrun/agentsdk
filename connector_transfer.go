package agentsdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/airlockrun/agentsdk/connector"
	"github.com/airlockrun/agentsdk/connector/protocol"
)

type ConnectorImportRequest struct {
	Source    FilePath `json:"source"`
	Path      string   `json:"path"`
	Overwrite bool     `json:"overwrite"`
}

// Import durably admits an import and returns before its transfer completes.
func (h *ConnectorHandle) Import(ctx context.Context, options ConnectorJobOptions, directory connector.Directory, request ConnectorImportRequest) (*ConnectorJobHandle[protocol.DirectoryEntry], error) {
	return startConnectorTransfer[protocol.DirectoryEntry](ctx, h, options, directory, "import", request)
}

type ConnectorExportRequest struct {
	Path        string   `json:"path"`
	Destination FilePath `json:"destination"`
}

// Export durably admits an export. Success observation contains the finalized
// application file, not the connector's intermediate multipart upload response.
func (h *ConnectorHandle) Export(ctx context.Context, options ConnectorJobOptions, directory connector.Directory, request ConnectorExportRequest) (*ConnectorJobHandle[FileInfo], error) {
	return startConnectorTransfer[FileInfo](ctx, h, options, directory, "export", request)
}

// OpenImportTask restores observation of a stored task ID without re-admission.
// The host authorizes each observation and cancellation independently.
func (h *ConnectorHandle) OpenImportTask(directory connector.Directory, taskID string) (*ConnectorJobHandle[protocol.DirectoryEntry], error) {
	return openConnectorTransfer[protocol.DirectoryEntry](h, directory, "import", taskID)
}

// OpenExportTask restores observation of a stored task ID without re-admission.
func (h *ConnectorHandle) OpenExportTask(directory connector.Directory, taskID string) (*ConnectorJobHandle[FileInfo], error) {
	return openConnectorTransfer[FileInfo](h, directory, "export", taskID)
}

func openConnectorTransfer[Out any](handle *ConnectorHandle, directory connector.Directory, operation, taskID string) (*ConnectorJobHandle[Out], error) {
	if taskID == "" {
		return nil, errors.New("agentsdk: connector transfer task ID is required")
	}
	if err := handle.validateDirectoryOperation(directory, operation); err != nil {
		return nil, err
	}
	return &ConnectorJobHandle[Out]{agent: handle.agent, need: handle.slug, id: taskID, directory: directory.Name()}, nil
}

func startConnectorTransfer[Out any](ctx context.Context, handle *ConnectorHandle, options ConnectorJobOptions, directory connector.Directory, operation string, input any) (*ConnectorJobHandle[Out], error) {
	if err := options.Request.Validate(time.Now()); err != nil {
		return nil, err
	}
	if options.Deadline.IsZero() || !options.Deadline.After(time.Now()) {
		return nil, errors.New("agentsdk: connector transfer execution deadline is required and must be in the future")
	}
	if err := handle.validateDirectoryOperation(directory, operation); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithDeadline(ctx, options.Request.Deadline)
	defer cancel()
	inputJSON, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	if len(inputJSON) > protocol.MaxJobPayloadBytes {
		return nil, fmt.Errorf("agentsdk: connector transfer input exceeds %d bytes", protocol.MaxJobPayloadBytes)
	}
	headers := connectorRequestHeaders(options.Request)
	headers.Set(protocol.ExecutionDeadlineHeader, options.Deadline.UTC().Format(time.RFC3339Nano))
	endpoint := "/api/agent/connectors/" + url.PathEscape(handle.slug) + "/directories/" + url.PathEscape(directory.Name()) + "/" + operation
	var response protocol.CommandCallResponse
	if err := handle.agent.client.doJSONWithHeaders(ctx, http.MethodPost, endpoint, json.RawMessage(inputJSON), &response, headers); err != nil {
		return nil, err
	}
	if response.JobID == "" {
		return nil, errors.New("agentsdk: Airlock returned an empty connector transfer task ID")
	}
	return openConnectorTransfer[Out](handle, directory, operation, response.JobID)
}
