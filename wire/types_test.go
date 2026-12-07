package wire

import (
	"encoding/json"
	"testing"
)

func TestNormalizeJobOverlapPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      JobOverlapPolicy
		invalid   bool
	}{
		{"missing", `{}`, JobOverlapSkip, false},
		{"empty", `{"overlapPolicy":""}`, JobOverlapSkip, false},
		{"skip", `{"overlapPolicy":"skip"}`, JobOverlapSkip, false},
		{"allow", `{"overlapPolicy":"allow"}`, JobOverlapAllow, false},
		{"unknown", `{"overlapPolicy":"replace"}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var definition JobHandlerDef
			if err := json.Unmarshal([]byte(tc.raw), &definition); err != nil {
				t.Fatal(err)
			}
			got, err := NormalizeJobOverlapPolicy(definition.OverlapPolicy)
			if (err != nil) != tc.invalid || got != tc.want {
				t.Fatalf("policy=%q error=%v", got, err)
			}
		})
	}
}
