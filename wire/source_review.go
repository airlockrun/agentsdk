package wire

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
)

const (
	SourceProjectionHeader        = "X-Airlock-Source-Projection"
	SourceIntentHeader            = "X-Airlock-Source-Intent"
	SourceReviewDigestHeader      = "X-Airlock-Source-Review-Digest"
	ReplaceProductionSourceIntent = "replace-production-source"
	sourceReviewPrefix            = "airlock-source-review-v1:"
)

// SourceReview binds a frozen deployment to the reviewed production snapshot.
// Both base IDs are empty when the workspace has no recorded provenance.
type SourceReview struct {
	AppID                   string          `json:"appId"`
	RuntimeID               string          `json:"runtimeId"`
	TargetRevisionID        string          `json:"targetRevisionId"`
	TargetGeneration        int64           `json:"targetGeneration"`
	TargetSourceState       string          `json:"targetSourceState"`
	BaseRuntimeID           string          `json:"baseRuntimeId"`
	BaseRevisionID          string          `json:"baseRevisionId"`
	DeploymentDigest        string          `json:"deploymentDigest"`
	ProjectionVersion       int             `json:"projectionVersion"`
	ReplaceProductionSource bool            `json:"replaceProductionSource"`
	CandidateConfig         CandidateConfig `json:"candidateConfig"`
}

func validReviewHash(value, prefix string) bool {
	raw, ok := strings.CutPrefix(value, prefix)
	if !ok || len(raw) != 2*sha256.Size {
		return false
	}
	b, err := hex.DecodeString(raw)
	return err == nil && hex.EncodeToString(b) == raw
}

func ValidSourceReviewDigest(value string) bool {
	return validReviewHash(value, sourceReviewPrefix)
}

func (r SourceReview) Digest() (string, error) {
	ids := []string{r.AppID, r.RuntimeID, r.TargetRevisionID}
	if r.BaseRuntimeID != "" || r.BaseRevisionID != "" {
		ids = append(ids, r.BaseRuntimeID, r.BaseRevisionID)
	}
	for _, raw := range ids {
		if id, err := uuid.Parse(raw); err != nil || id == uuid.Nil || id.String() != raw {
			return "", errors.New("source review requires canonical non-nil IDs")
		}
	}
	if r.TargetGeneration < 0 || r.ProjectionVersion <= 0 ||
		!validReviewHash(r.TargetSourceState, "sha256:") || !validReviewHash(r.DeploymentDigest, "sha256:") {
		return "", errors.New("invalid source review generation, projection or source digest")
	}
	if r.CandidateConfig.Version == 0 && len(r.CandidateConfig.Selections) == 0 {
		r.CandidateConfig.Version = 1
	}
	if r.CandidateConfig.Selections == nil {
		r.CandidateConfig.Selections = []CandidateSelection{}
	}
	if _, err := r.CandidateConfig.HeaderValue(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte(sourceReviewPrefix), raw...))
	return sourceReviewPrefix + hex.EncodeToString(sum[:]), nil
}
