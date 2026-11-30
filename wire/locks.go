package wire

// LockDiagnostics carries safe references, not private logs or secrets.
type LockDiagnostics struct {
	Code     string   `json:"code"`
	BuildID  string   `json:"buildId,omitempty"`
	ChangeID string   `json:"changeId,omitempty"`
	EnvSlugs []string `json:"envSlugs,omitempty"`
}

type LockApplicationRequest struct {
	MessageMarkdown string          `json:"messageMarkdown"`
	Diagnostics     LockDiagnostics `json:"diagnostics"`
}
type LockApplicationResponse struct {
	LockID string `json:"lockId"`
}
type UnlockApplicationRequest struct {
	LockID string `json:"lockId"`
}
type ApplicationLockInfo struct {
	Pending         bool            `json:"pending"`
	LockID          string          `json:"lockId"`
	Owner           string          `json:"owner"`
	MessageMarkdown string          `json:"messageMarkdown"`
	Diagnostics     LockDiagnostics `json:"diagnostics"`
}
type ListApplicationLocksResponse struct {
	Locks []ApplicationLockInfo `json:"locks"`
}
