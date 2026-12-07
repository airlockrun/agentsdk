package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestActivationObservationDistinguishesProofFromBestEffort(t *testing.T) {
	digest := strings.Repeat("a", 64)
	now := time.Now().UTC()
	base := ActivationObservation{OperationID: "11111111-1111-4111-8111-111111111111", Kind: "start", Phase: "succeeded", Stage: "commit", SelectedDigest: digest, LastReadyDigest: digest, OldProcess: "stopped", CandidateProcess: "running", StartedAt: now, SettledAt: now}
	for _, test := range []struct {
		name   string
		change func(*ActivationObservation)
		valid  bool
	}{
		{"verified success", func(*ActivationObservation) {}, true},
		{"unqualified old uncertainty", func(o *ActivationObservation) { o.OldProcess = "unknown" }, false},
		{"qualified best-effort success retains uncertainty", func(o *ActivationObservation) { o.OldProcess = "unknown"; o.BestEffortCleanup = true }, true},
		{"best-effort first install with no old process", func(o *ActivationObservation) { o.BestEffortCleanup = true }, true},
		{"best-effort cannot accept running old process", func(o *ActivationObservation) { o.OldProcess = "running"; o.BestEffortCleanup = true }, false},
		{"success cannot retain hold", func(o *ActivationObservation) { o.RecoveryRequired = true }, false},
		{"success cannot invent ready digest", func(o *ActivationObservation) { o.LastReadyDigest = strings.Repeat("b", 64) }, false},
		{"held failed cleanup", func(o *ActivationObservation) {
			o.Phase = "failed"
			o.Stage = "cleanup"
			o.RecoveryRequired = true
			o.CandidateProcess = "unknown"
			o.Error = "cleanup unconfirmed"
		}, true},
		{"held best-effort diagnostic", func(o *ActivationObservation) {
			o.Phase = "failed"
			o.Stage = "cleanup"
			o.RecoveryRequired = true
			o.BestEffortCleanup = true
			o.OldProcess, o.CandidateProcess = "unknown", "unknown"
			o.Error = "cleanup unconfirmed"
		}, true},
		{"failure cannot release hold", func(o *ActivationObservation) { o.Phase = "failed" }, false},
		{"bounded diagnostics", func(o *ActivationObservation) { o.Error = strings.Repeat("x", MaxHostedStatusErrorBytes+1) }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := base
			test.change(&observation)
			if err := ValidateActivationObservation(observation, digest); (err == nil) != test.valid {
				t.Fatalf("valid=%t: %v", test.valid, err)
			}
		})
	}
}

func TestInstalledBaselineRequiresExactAcknowledgedIdentityAndExplicitAdoption(t *testing.T) {
	manifest := validProtocolTestManifest(t)
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := HashJSON(body)
	if err != nil {
		t.Fatal(err)
	}
	id := "11111111-1111-4111-8111-111111111111"
	base := InstalledConnectorBaseline{Version: 1, HostID: id, ResourceID: id, InstallationID: id, InventoryRevision: 7, Selected: ObservedConnectorArtifact{Manifest: manifest, MeasuredDigest: manifest.ArtifactDigest}, ManifestHash: hash, Kind: manifest.Interface.Kind, ContractID: manifest.Interface.ContractID, Provenance: "airlock", ObservationState: "known", ArtifactSetID: id, AgentID: id}
	for _, test := range []struct {
		name   string
		change func(*InstalledConnectorBaseline)
		valid  bool
	}{
		{"verified baseline", func(*InstalledConnectorBaseline) {}, true},
		{"no fabricated revision zero", func(b *InstalledConnectorBaseline) { b.InventoryRevision = 0 }, false},
		{"missing host", func(b *InstalledConnectorBaseline) { b.HostID = "" }, false},
		{"contract mismatch", func(b *InstalledConnectorBaseline) { b.ContractID = "io.other" }, false},
		{"measured digest mismatch", func(b *InstalledConnectorBaseline) { b.Selected.MeasuredDigest = strings.Repeat("b", 64) }, false},
		{"manifest hash mismatch", func(b *InstalledConnectorBaseline) { b.ManifestHash = strings.Repeat("b", 64) }, false},
		{"verified lineage cannot adopt", func(b *InstalledConnectorBaseline) { b.Adoption = true; b.NeedID = id }, false},
		{"manual requires explicit mode", func(b *InstalledConnectorBaseline) {
			b.Provenance = "manual"
			b.ObservationState = "manual"
			b.ArtifactSetID = ""
		}, false},
		{"manual adoption", func(b *InstalledConnectorBaseline) {
			b.Provenance = "manual"
			b.ObservationState = "manual"
			b.ArtifactSetID = ""
			b.Adoption = true
			b.NeedID = id
		}, true},
		{"manual cannot fabricate artifact set", func(b *InstalledConnectorBaseline) {
			b.Provenance = "manual"
			b.ObservationState = "manual"
			b.Adoption = true
			b.NeedID = id
		}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			baseline := base
			test.change(&baseline)
			if err := ValidateInstalledConnectorBaseline(baseline); (err == nil) != test.valid {
				t.Fatalf("valid=%t: %v", test.valid, err)
			}
		})
	}
}
