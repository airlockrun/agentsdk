package wire

import "encoding/json"

const ResourceChangeHandler = "airlock_resource_change"

// ResourceChange describes observable interface metadata, not a tool grant or a
// claim of behavioral equivalence. IDs target one consumer deployment/revision.
type ResourceChange struct {
	ID                 string          `json:"id"`
	ResourceType       string          `json:"resourceType"`
	Slug               string          `json:"slug"`
	ConsumerRevisionID string          `json:"consumerRevisionId"`
	SourceID           string          `json:"sourceId"`
	Before             json.RawMessage `json:"before"`
	After              json.RawMessage `json:"after"`
	Status             string          `json:"status"`
	Assessment         string          `json:"assessment"`
	UpgradeStatus      string          `json:"upgradeStatus"`
	DenialReason       string          `json:"denialReason,omitempty"`
	TaskID             string          `json:"taskId,omitempty"`
}

type ResourceChangesResponse struct {
	Changes []ResourceChange `json:"changes"`
}
type AcceptResourceChangeRequest struct {
	ChangeID string `json:"changeId"`
}
type RequestUpgradeRequest struct {
	ChangeID string `json:"changeId"`
	Reason   string `json:"reason"`
}
type RequestUpgradeResponse struct {
	ChangeID     string `json:"changeId"`
	Status       string `json:"status"`
	TaskID       string `json:"taskId,omitempty"`
	DenialReason string `json:"denialReason,omitempty"`
}
