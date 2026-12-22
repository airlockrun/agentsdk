package wire

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestSourceReviewDigest(t *testing.T) {
	r := SourceReview{
		AppID: uuid.NewString(), RuntimeID: uuid.NewString(), TargetRevisionID: uuid.NewString(),
		TargetGeneration: 3, TargetSourceState: "sha256:" + strings.Repeat("a", 64),
		BaseRuntimeID: uuid.NewString(), BaseRevisionID: uuid.NewString(),
		DeploymentDigest: "sha256:" + strings.Repeat("b", 64), ProjectionVersion: 1, ReplaceProductionSource: true,
	}
	digest, err := r.Digest()
	if err != nil || !ValidSourceReviewDigest(digest) {
		t.Fatalf("digest %q: %v", digest, err)
	}
	for name, change := range map[string]func(*SourceReview){
		"app":           func(v *SourceReview) { v.AppID = uuid.NewString() },
		"runtime":       func(v *SourceReview) { v.RuntimeID = uuid.NewString() },
		"revision":      func(v *SourceReview) { v.TargetRevisionID = uuid.NewString() },
		"generation":    func(v *SourceReview) { v.TargetGeneration++ },
		"target tree":   func(v *SourceReview) { v.TargetSourceState = r.DeploymentDigest },
		"base runtime":  func(v *SourceReview) { v.BaseRuntimeID = uuid.NewString() },
		"base revision": func(v *SourceReview) { v.BaseRevisionID = uuid.NewString() },
		"absent base":   func(v *SourceReview) { v.BaseRuntimeID, v.BaseRevisionID = "", "" },
		"deployment":    func(v *SourceReview) { v.DeploymentDigest = r.TargetSourceState },
		"projection":    func(v *SourceReview) { v.ProjectionVersion++ },
		"intent":        func(v *SourceReview) { v.ReplaceProductionSource = false },
		"configuration": func(v *SourceReview) {
			v.CandidateConfig = CandidateConfig{Version: 1, Selections: []CandidateSelection{{Type: "connection", Slug: "http", FixtureName: "test"}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			changed := r
			change(&changed)
			if got, err := changed.Digest(); err != nil || got == digest {
				t.Fatalf("changed digest %q: %v", got, err)
			}
		})
	}
	r.CandidateConfig = CandidateConfig{Version: 1, Selections: []CandidateSelection{}}
	if got, err := r.Digest(); err != nil || got != digest {
		t.Fatalf("empty configuration digest %q: %v", got, err)
	}
	r.BaseRevisionID = ""
	if _, err := r.Digest(); err == nil {
		t.Fatal("accepted partial base")
	}
	for _, invalid := range []string{"", digest + " ", digest[1:], strings.ToUpper(digest), strings.Replace(digest, "v1:", "v2:", 1), digest[:len(digest)-1] + "z"} {
		if ValidSourceReviewDigest(invalid) {
			t.Errorf("accepted %q", invalid)
		}
	}
}
