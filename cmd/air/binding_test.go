package main

import "testing"

func TestWorkspaceSourceBaseRoundTrip(t *testing.T) {
	dir := t.TempDir()
	base := workspaceSourceBase{Origin: "https://airlock.example", RuntimeID: testBuildAgentID, RevisionID: testSourceRevision}
	binding := agentBinding{SourceBase: base}
	binding.putRemote("corp", agentRemoteBinding{AirlockURL: base.Origin, AgentID: testBuildAgentID})
	if err := writeAgentBinding(dir, binding); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := loadAgentBinding(dir)
	if err != nil || loaded.SourceBase != base {
		t.Fatalf("workspace source base lost: %+v %v", loaded.SourceBase, err)
	}
	loaded.putRemote("other", agentRemoteBinding{AirlockURL: base.Origin, AgentID: previewRuntimeID})
	if err := writeAgentBinding(dir, loaded); err != nil {
		t.Fatal(err)
	}
	loaded, _, err = loadAgentBinding(dir)
	if err != nil || loaded.SourceBase != base {
		t.Fatalf("target selection changed source base: %+v %v", loaded.SourceBase, err)
	}
	loaded.SourceBase.RevisionID = ""
	if err := writeAgentBinding(dir, loaded); err == nil {
		t.Fatal("partial source provenance accepted")
	}
}
