package cancellation

import (
	"context"
	"encoding/json"
	"testing"
)

func TestFormatChannel(t *testing.T) {
	ch := FormatChannel("scandrix/backend", 42)
	expected := "cancel:pr:scandrix/backend:42"
	if ch != expected {
		t.Errorf("expected %s, got %s", expected, ch)
	}

	chUpper := FormatChannel("ScanDrix/BackEnd  ", 101)
	expectedUpper := "cancel:pr:scandrix/backend:101"
	if chUpper != expectedUpper {
		t.Errorf("expected %s, got %s", expectedUpper, chUpper)
	}
}

func TestCancellationSignal_Serialization(t *testing.T) {
	sig := CancellationSignal{
		RepoNamespace: "owner/repo",
		RepoID:        "12345",
		PullNumber:    42,
		SupersededBy:  "sha_new_999",
		Timestamp:     1729400000,
	}

	b, err := json.Marshal(sig)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}

	var parsed CancellationSignal
	if err := json.Unmarshal(b, &parsed); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}

	if parsed.SupersededBy != "sha_new_999" || parsed.PullNumber != 42 {
		t.Errorf("mismatched parsed signal: %+v", parsed)
	}
}

func TestFormatWorkspaceChannel(t *testing.T) {
	chA := FormatWorkspaceChannel("11111111-1111-1111-1111-111111111111", "acme/repo", 42)
	chB := FormatWorkspaceChannel("22222222-2222-2222-2222-222222222222", "acme/repo", 42)
	if chA == chB {
		t.Fatalf("expected distinct channels across workspaces, both were %s", chA)
	}
	if chA != "cancel:pr:11111111-1111-1111-1111-111111111111:acme/repo:42" {
		t.Fatalf("unexpected workspace channel: %s", chA)
	}
}

func TestWatchSuperseded_NilRedis(t *testing.T) {
	called := false
	cleanup := WatchSuperseded(context.Background(), nil, "owner/repo", "123", 42, "old_sha", func(newerSHA string) {
		called = true
	})
	cleanup()
	if called {
		t.Errorf("should not be called for nil redis")
	}

	cleanupWS := WatchSupersededForWorkspace(context.Background(), nil, "ws-1", "owner/repo", "123", 42, "old_sha", func(newerSHA string) {
		called = true
	})
	cleanupWS()
	if called {
		t.Errorf("should not be called for nil redis (workspace-scoped)")
	}
}
