package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"

	"github.com/airlockrun/agentsdk/sourcebundle"
	"github.com/airlockrun/agentsdk/wire"
)

// A review can use a fresh credential snapshot, but cannot rotate it on
// expiry or rejection during target selection or archive download.
type deploymentReviewKey struct{}

func isDeploymentReview(ctx context.Context) bool {
	return ctx.Value(deploymentReviewKey{}) == true
}

type deploymentReview struct {
	DryRun            bool                            `json:"dryRun"`
	Target            string                          `json:"target"`
	RuntimeID         string                          `json:"runtimeId,omitempty"`
	ProjectionVersion int                             `json:"projectionVersion"`
	SourceState       string                          `json:"sourceState"`
	FileCount         int                             `json:"fileCount"`
	Exclusions        sourcebundle.ExclusionSummary   `json:"exclusions"`
	EmptyBaseline     bool                            `json:"emptyBaseline"`
	TargetRevision    string                          `json:"targetRevisionId,omitempty"`
	TargetGeneration  string                          `json:"targetGeneration,omitempty"`
	TargetETag        string                          `json:"targetEtag,omitempty"`
	TargetState       string                          `json:"targetSourceState,omitempty"`
	TargetProjection  string                          `json:"targetSourceProjection,omitempty"`
	ReplaceSource     bool                            `json:"replaceProductionSource,omitempty"`
	ReviewDigest      string                          `json:"reviewDigest,omitempty"`
	Stale             bool                            `json:"stale"`
	Conflict          string                          `json:"conflict,omitempty"`
	Warnings          []string                        `json:"warnings,omitempty"`
	Changes           []sourcebundle.DeploymentChange `json:"changes"`
}

func reviewDeployment(ctx context.Context, f deployFlags, configHeader string) error {
	var review deploymentReview
	var selected selectedDeployment
	err := sourcebundle.WithSourceRead(f.dir, func() error {
		if err := checkSourceRecovery(f.dir); err != nil {
			return err
		}
		candidate, err := freezeDeployment(f.dir)
		if err != nil {
			return err
		}
		review = deploymentReview{
			DryRun: true, Target: f.target, ProjectionVersion: sourcebundle.DeploymentVersion,
			SourceState: candidate.Digest(), FileCount: len(candidate.Files()), Exclusions: candidate.Exclusions(),
			EmptyBaseline: f.create,
		}
		var baseline []byte
		if f.create {
			binding, _, err := loadAgentBinding(f.dir)
			if err != nil {
				return err
			}
			if remote, ok := binding.remote(f.remote); ok && remote.AgentID != "" {
				return errors.New("selected remote already has an app; review without --create")
			}
		} else {
			s, err := resolveDeployment(ctx, targetFlags{dir: f.dir, remote: f.remote, url: f.url, agent: f.agent, target: f.target, timeout: f.timeout, json: f.json}, false)
			if err != nil {
				return err
			}
			selected = s
			if f.replaceSource {
				if err := s.requireReplacementTarget(); err != nil {
					return err
				}
			}
			review.Target, review.RuntimeID = s.info.Name, s.info.Id
			var metadata sourceMetadata
			baseline, metadata, err = s.reviewBaseline(ctx)
			if err != nil {
				return err
			}
			review.TargetRevision, review.TargetETag, review.TargetState = metadata.Revision, metadata.ETag, metadata.State
			review.TargetGeneration = metadata.Generation
			review.TargetProjection = metadata.Projection
			saved := s.app.Targets[s.info.Id]
			if saved.Name != "" && (saved.Name != s.info.Name || saved.OwnerUserID != s.info.OwnerUserId) {
				return errors.New("saved target source state has inconsistent ownership")
			}
			expected := saved.SourceETag
			if pinned, ok := os.LookupEnv("AIRLOCK_DEPLOYMENT_SOURCE_ETAG"); ok && s.workspaceID != "" {
				expected = pinned
			}
			if f.replaceSource {
				review.ReplaceSource = true
				review.ReviewDigest, err = s.replacementDigest(metadata, s.binding.SourceBase, candidate, configHeader)
				if err != nil {
					return err
				}
				review.Stale = expected != "" && expected != metadata.ETag
				review.Warnings = append(review.Warnings, "Replacement publishes this entire bundle over production, including the listed deletions. Review all changes before submitting.")
			} else if expected == "" {
				review.Warnings = append(review.Warnings, "No target ETag is saved; this review does not establish a deployment precondition.")
			} else if expected != metadata.ETag {
				review.Stale = true
				review.Conflict = "stale_target"
				review.Warnings = append(review.Warnings, "The saved target ETag is stale. Reconcile source and retest before deploying.")
			}
			if saved.PendingTask != "" || s.info.PendingCandidateRevisionId != "" || s.info.BuildTaskStatus == "queued" || s.info.BuildTaskStatus == "running" {
				review.Warnings = append(review.Warnings, "An outstanding deployment may change the baseline. Observe its outcome and review again.")
			}
			base := s.binding.SourceBase
			if base.Origin != "" && normalizeBaseURL(base.Origin) != s.baseURL {
				review.Conflict = "different_origin"
				review.Warnings = append(review.Warnings, "Workspace source belongs to a different origin; deployment will conflict.")
			} else if !f.replaceSource && review.SourceState != review.TargetState && s.workspaceID == "" {
				if base.RevisionID == "" {
					review.Conflict = "missing_source_base"
					review.Warnings = append(review.Warnings, "Workspace source has no recorded base; changed source requires reconciliation.")
				} else if base.RuntimeID != s.info.Id || base.RevisionID != metadata.Revision {
					review.Warnings = append(review.Warnings, "Workspace base differs from the target. Review cannot verify ancestry; deployment may conflict.")
				}
			}
		}
		changes, err := candidate.Compare(baseline, f.diff)
		if err != nil {
			return err
		}
		review.Changes = changes
		return nil
	})
	if err != nil {
		return err
	}
	if !f.create {
		setSelectedContext(selected)
	}
	if f.json {
		return writeJSONData(review)
	}
	fmt.Printf("Dry run: %s · %d files · projection v%d\nSource: %s\n", safeTableCell(review.Target), review.FileCount, review.ProjectionVersion, review.SourceState)
	if review.EmptyBaseline {
		fmt.Println("Baseline: empty (new app)")
	} else {
		fmt.Printf("Baseline: %s\n", review.TargetETag)
	}
	fmt.Printf("Excluded entries: %d system, %d Git, %d Airlock\n", review.Exclusions.System, review.Exclusions.Git, review.Exclusions.Airlock)
	for _, warning := range review.Warnings {
		fmt.Println("Warning:", warning)
	}
	if len(review.Changes) == 0 {
		fmt.Println("No source changes.")
	}
	for _, change := range review.Changes {
		fmt.Printf("%-8s %s", change.Kind, safeTableCell(change.Path))
		if change.OldExecutable != change.NewExecutable {
			fmt.Printf(" (executable: %t → %t)", change.OldExecutable, change.NewExecutable)
		}
		if change.Omitted != "" {
			fmt.Printf(" (%s)", change.Omitted)
		}
		fmt.Println()
		fmt.Print(change.Diff)
	}
	if review.ReplaceSource {
		fmt.Printf("Production replacement review digest: %s\n", review.ReviewDigest)
	}
	return nil
}

func (s selectedDeployment) requireReplacementTarget() error {
	if s.workspaceID != "" || s.info.Kind != "production" || s.info.Name != "production" || !deployUUIDRe.MatchString(s.info.SourceRevisionId) {
		return errors.New("replacement requires an existing deployed production target")
	}
	if s.app.Targets[s.info.Id].PendingTask != "" || s.info.PendingCandidateRevisionId != "" {
		return errors.New("observe the pending production deployment before reviewing replacement again")
	}
	switch s.info.BuildTaskStatus {
	case "", "failed", "cancelled", "succeeded":
		return nil
	default:
		return errors.New("production deployment is unsettled; observe its outcome before reviewing replacement")
	}
}

func (s selectedDeployment) replacementDigest(metadata sourceMetadata, base workspaceSourceBase, candidate *sourcebundle.Deployment, configHeader string) (string, error) {
	if base.Origin != "" && normalizeBaseURL(base.Origin) != s.baseURL {
		return "", errors.New("workspace source belongs to a different Airlock origin")
	}
	if candidate.Digest() == metadata.State {
		return "", errors.New("production source replacement requires changed source")
	}
	generation, err := strconv.ParseInt(metadata.Generation, 10, 64)
	if err != nil || generation < 1 {
		return "", errors.New("production source replacement requires a deployed source generation")
	}
	review := wire.SourceReview{
		AppID: s.info.AppId, RuntimeID: s.info.Id,
		TargetRevisionID: metadata.Revision, TargetGeneration: generation, TargetSourceState: metadata.State,
		BaseRuntimeID: base.RuntimeID, BaseRevisionID: base.RevisionID, DeploymentDigest: candidate.Digest(),
		ProjectionVersion: sourcebundle.DeploymentVersion, ReplaceProductionSource: true,
	}
	if configHeader != "" {
		if err := json.Unmarshal([]byte(configHeader), &review.CandidateConfig); err != nil {
			return "", err
		}
	}
	return review.Digest()
}

func (s selectedDeployment) reviewBaseline(ctx context.Context) ([]byte, sourceMetadata, error) {
	resp, err := doAuthenticatedHTTP(ctx, s.baseURL, s.token, func(token string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+s.path("/source"), nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return req, err
	})
	if err != nil {
		return nil, sourceMetadata{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, sourceMetadata{}, fmt.Errorf("cannot verify deployed source for review: %w", newHTTPStatusError(resp.StatusCode, resp.Status, nil))
	}
	metadata, err := targetSourceMetadata(resp.Header)
	if err != nil {
		return nil, sourceMetadata{}, err
	}
	if metadata.Revision != s.info.SourceRevisionId {
		return nil, sourceMetadata{}, errors.New("target source changed during review or lacks a confirmed revision; review again")
	}
	const maxArchiveBytes = 128 << 20
	archive, err := io.ReadAll(io.LimitReader(resp.Body, maxArchiveBytes+1))
	if err != nil {
		return nil, sourceMetadata{}, err
	}
	if len(archive) == 0 || len(archive) > maxArchiveBytes {
		return nil, sourceMetadata{}, errors.New("deployed archive is empty or exceeds the review limit")
	}
	dir, err := os.MkdirTemp("", "air-review-*")
	if err != nil {
		return nil, sourceMetadata{}, err
	}
	defer os.RemoveAll(dir)
	state, err := sourcebundle.ExtractArchiveStateBounded(bytes.NewReader(archive), dir, 10000, 100<<20)
	if err != nil {
		return nil, sourceMetadata{}, err
	}
	if state != metadata.State {
		return nil, sourceMetadata{}, errors.New("deployed archive does not match the target source state")
	}
	if metadata.Projection != "" {
		if projected, err := sourcebundle.DeploymentDigest(dir); err != nil || projected != state {
			return nil, sourceMetadata{}, errors.New("deployed archive differs from its declared deployment projection")
		}
	}
	return archive, metadata, nil
}
