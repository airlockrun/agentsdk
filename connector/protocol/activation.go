package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// ActivationObservation describes selected bytes, not a promise of live readiness.
// Error contains bounded diagnostics, never settings or credentials.
type ActivationObservation struct {
	BestEffortCleanup bool      `json:"bestEffortCleanup,omitempty"`
	OperationID       string    `json:"operationId"`
	Kind              string    `json:"kind"`
	Phase             string    `json:"phase"`
	Stage             string    `json:"stage"`
	SelectedDigest    string    `json:"selectedDigest"`
	LastReadyDigest   string    `json:"lastReadyDigest,omitempty"`
	RecoveryRequired  bool      `json:"recoveryRequired"`
	OldProcess        string    `json:"oldProcess"`
	CandidateProcess  string    `json:"candidateProcess"`
	StartedAt         time.Time `json:"startedAt"`
	SettledAt         time.Time `json:"settledAt,omitempty"`
	Error             string    `json:"error,omitempty"`
}

func ValidateActivationObservation(observation ActivationObservation, selected string) error {
	if err := validateInstallationID(observation.OperationID); err != nil {
		return fmt.Errorf("connector protocol: invalid activation operation: %w", err)
	}
	switch observation.Kind {
	case "install", "update", "rollback", "start", "migration":
	default:
		return errors.New("connector protocol: invalid activation kind")
	}
	switch observation.Stage {
	case "stopping", "launching", "readiness", "commit", "cleanup":
	default:
		return errors.New("connector protocol: invalid activation stage")
	}
	if ValidateArtifactDigest(selected) != nil || observation.SelectedDigest != selected || observation.StartedAt.IsZero() || len(observation.Error) > MaxHostedStatusErrorBytes {
		return errors.New("connector protocol: invalid activation identity or diagnostics")
	}
	if observation.LastReadyDigest != "" && ValidateArtifactDigest(observation.LastReadyDigest) != nil {
		return errors.New("connector protocol: invalid last-ready digest")
	}
	for _, state := range []string{observation.OldProcess, observation.CandidateProcess} {
		if state != "stopped" && state != "running" && state != "unknown" {
			return errors.New("connector protocol: invalid activation process evidence")
		}
	}
	switch observation.Phase {
	case "activating":
		if !observation.RecoveryRequired || !observation.SettledAt.IsZero() {
			return errors.New("connector protocol: activating installation requires a launch hold")
		}
	case "succeeded", "failed", "interrupted":
		if observation.SettledAt.IsZero() || observation.SettledAt.Before(observation.StartedAt) || observation.RecoveryRequired != (observation.Phase != "succeeded") {
			return errors.New("connector protocol: invalid settled activation hold")
		}
		if observation.Phase == "succeeded" && (observation.LastReadyDigest != selected || (observation.OldProcess != "stopped" && !(observation.BestEffortCleanup && observation.OldProcess == "unknown")) || observation.CandidateProcess != "running" || observation.Error != "") {
			return errors.New("connector protocol: invalid successful activation evidence")
		}
	default:
		return errors.New("connector protocol: invalid activation phase")
	}
	return nil
}

// InstalledConnectorBaseline is the immutable acknowledged observation admitted
// for an exact installation. It never asserts publisher continuity for manual bytes.
type InstalledConnectorBaseline struct {
	Version           int                       `json:"version"`
	HostID            string                    `json:"hostId"`
	ResourceID        string                    `json:"resourceId"`
	InstallationID    string                    `json:"installationId"`
	InventoryRevision uint64                    `json:"inventoryRevision"`
	Selected          ObservedConnectorArtifact `json:"selected"`
	ManifestHash      string                    `json:"manifestHash"`
	Kind              string                    `json:"kind"`
	ContractID        string                    `json:"contractId"`
	Provenance        string                    `json:"provenance"`
	ObservationState  string                    `json:"observationState"`
	ArtifactSetID     string                    `json:"artifactSetId,omitempty"`
	AgentID           string                    `json:"agentId"`
	NeedID            string                    `json:"needId,omitempty"`
	Adoption          bool                      `json:"adoption"`
	Activation        *ActivationObservation    `json:"activation,omitempty"`
}

func ValidateInstalledConnectorBaseline(baseline InstalledConnectorBaseline) error {
	if baseline.Version != 1 || validateInventoryRevision(baseline.InventoryRevision) != nil {
		return errors.New("connector protocol: baseline requires a real acknowledged revision and version")
	}
	for _, id := range []string{baseline.HostID, baseline.ResourceID, baseline.InstallationID, baseline.AgentID} {
		if validateInstallationID(id) != nil {
			return errors.New("connector protocol: invalid baseline authority coordinate")
		}
	}
	if baseline.NeedID != "" && validateInstallationID(baseline.NeedID) != nil || baseline.Adoption && baseline.NeedID == "" {
		return errors.New("connector protocol: adoption requires an exact selected need")
	}
	if validateObservedConnectorArtifact("baseline", baseline.Selected) != nil || baseline.Kind == "" || baseline.ContractID == "" || baseline.Kind != baseline.Selected.Manifest.Interface.Kind || baseline.ContractID != baseline.Selected.Manifest.Interface.ContractID {
		return errors.New("connector protocol: baseline manifest, kind and contract must match")
	}
	body, err := json.Marshal(baseline.Selected.Manifest)
	if err != nil {
		return err
	}
	hash, err := HashJSON(body)
	if err != nil || hash != baseline.ManifestHash {
		return errors.New("connector protocol: baseline manifest hash mismatch")
	}
	if baseline.Provenance == "airlock" {
		if baseline.Adoption {
			return errors.New("connector protocol: adoption requires unverified publisher lineage")
		}
		if baseline.ObservationState != "known" || validateInstallationID(baseline.ArtifactSetID) != nil {
			return errors.New("connector protocol: verified baseline requires an exact artifact set")
		}
	} else if baseline.Provenance != "manual" || baseline.ObservationState != "manual" || baseline.ArtifactSetID != "" || !baseline.Adoption {
		return errors.New("connector protocol: invalid baseline provenance")
	}
	if baseline.Activation != nil {
		return ValidateActivationObservation(*baseline.Activation, baseline.Selected.MeasuredDigest)
	}
	return nil
}

// ConnectorLifecycleInput authorizes selection of retained local bytes for rollback.
type ConnectorLifecycleInput struct {
	InstallationID   string                     `json:"installationId"`
	Baseline         InstalledConnectorBaseline `json:"baseline"`
	ExpectedManifest Manifest                   `json:"expectedManifest"`
}

// EquivalentManifests compares complete manifests with targets treated as a set.
// Target order does not select an executable platform; every target remains bound.
func EquivalentManifests(left, right Manifest) bool {
	left.Targets = slices.Clone(left.Targets)
	right.Targets = slices.Clone(right.Targets)
	slices.Sort(left.Targets)
	slices.Sort(right.Targets)
	l, le := json.Marshal(left)
	r, re := json.Marshal(right)
	if le != nil || re != nil {
		return false
	}
	l, le = CanonicalJSON(l)
	r, re = CanonicalJSON(r)
	return le == nil && re == nil && bytes.Equal(l, r)
}
