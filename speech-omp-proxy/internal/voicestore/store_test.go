package voicestore

import (
	"path/filepath"
	"testing"
)

func TestAppendAndRecent(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.Append("chat-1", "user", "hello"); err != nil {
		t.Fatalf("Append user: %v", err)
	}
	if err := store.Append("chat-1", "assistant", "hi there"); err != nil {
		t.Fatalf("Append assistant: %v", err)
	}
	if err := store.Append("chat-2", "user", "other chat"); err != nil {
		t.Fatalf("Append chat-2: %v", err)
	}

	turns, err := store.Recent("chat-1", 10)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(turns) != 2 {
		t.Fatalf("want 2 turns, got %d", len(turns))
	}
	// Recent returns chronological order.
	if turns[0].Role != "user" || turns[0].Text != "hello" {
		t.Errorf("turn 0 = %+v, want user/hello", turns[0])
	}
	if turns[1].Role != "assistant" || turns[1].Text != "hi there" {
		t.Errorf("turn 1 = %+v, want assistant/hi there", turns[1])
	}
}

func TestRecentLimitsAndIsolatesChats(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	for i := range 5 {
		if err := store.Append("chat-1", "user", "msg"); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	turns, err := store.Recent("chat-1", 2)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(turns) != 2 {
		t.Fatalf("want 2 turns, got %d", len(turns))
	}

	other, err := store.Recent("chat-2", 10)
	if err != nil {
		t.Fatalf("Recent chat-2: %v", err)
	}
	if len(other) != 0 {
		t.Errorf("chat-2 should be empty, got %d turns", len(other))
	}
}

func TestAppendRejectsBadRole(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.Append("chat-1", "system", "nope"); err == nil {
		t.Error("want error for invalid role, got nil")
	}
}
