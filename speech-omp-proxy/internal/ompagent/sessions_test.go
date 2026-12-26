package ompagent

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestSessionStorePersistsIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "sessions.json")
	store, err := LoadSessionStore(path)
	if err != nil {
		t.Fatalf("LoadSessionStore() error = %v", err)
	}

	first, err := store.IDFor("chat-a")
	if err != nil {
		t.Fatalf("IDFor() error = %v", err)
	}
	if !uuidPattern.MatchString(first) {
		t.Fatalf("IDFor() = %q, want lowercase UUID v4", first)
	}
	again, err := store.IDFor("chat-a")
	if err != nil || again != first {
		t.Fatalf("IDFor() repeat = (%q, %v), want %q", again, err, first)
	}
	other, err := store.IDFor("chat-b")
	if err != nil || other == first {
		t.Fatalf("IDFor(other) = (%q, %v), want distinct id", other, err)
	}

	reloaded, err := LoadSessionStore(path)
	if err != nil {
		t.Fatalf("LoadSessionStore(reload) error = %v", err)
	}
	persisted, err := reloaded.IDFor("chat-a")
	if err != nil || persisted != first {
		t.Fatalf("reloaded IDFor() = (%q, %v), want %q", persisted, err, first)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(session store) error = %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("session store mode = %o, want 600", perm)
	}
}

func TestLoadSessionStoreRejectsInvalidJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	if _, err := LoadSessionStore(path); err == nil {
		t.Fatal("LoadSessionStore() error = nil, want parse error")
	}
}

func TestAgentResumesChatSessionAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	store, err := LoadSessionStore(path)
	if err != nil {
		t.Fatalf("LoadSessionStore() error = %v", err)
	}
	firstFactory := &stubFactory{}
	firstAgent := NewAgentWithSessions(firstFactory.newSession, store)
	t.Cleanup(func() { _ = firstAgent.Close() })
	if err := firstAgent.BeginCall("chat-a"); err != nil {
		t.Fatalf("BeginCall() error = %v", err)
	}
	if reply, err := firstAgent.Complete(t.Context(), []string{"first"}); err != nil || reply != "reply:first" {
		t.Fatalf("first Complete() = (%q, %v), want reply:first", reply, err)
	}
	firstAgent.EndCall("chat-a")
	firstID := firstFactory.recordedSessionIDs()[0]
	if !uuidPattern.MatchString(firstID) {
		t.Fatalf("first session id = %q, want UUID", firstID)
	}

	reloaded, err := LoadSessionStore(path)
	if err != nil {
		t.Fatalf("LoadSessionStore(reload) error = %v", err)
	}
	secondFactory := &stubFactory{}
	secondAgent := NewAgentWithSessions(secondFactory.newSession, reloaded)
	t.Cleanup(func() { _ = secondAgent.Close() })
	if err := secondAgent.BeginCall("chat-a"); err != nil {
		t.Fatalf("resume BeginCall() error = %v", err)
	}
	if reply, err := secondAgent.Complete(t.Context(), []string{"second"}); err != nil || reply != "reply:second" {
		t.Fatalf("resume Complete() = (%q, %v), want reply:second", reply, err)
	}
	if ids := secondFactory.recordedSessionIDs(); len(ids) != 1 || ids[0] != firstID {
		t.Fatalf("resumed session ids = %v, want [%s]", ids, firstID)
	}
	if prompts := secondFactory.sessions[0].recordedPrompts(); len(prompts) != 1 || prompts[0] != "second" {
		t.Fatalf("resumed session prompts = %v, want [second]", prompts)
	}
}

func TestAgentChatModeIgnoresUserDivergence(t *testing.T) {
	store, err := LoadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatalf("LoadSessionStore() error = %v", err)
	}
	factory := &stubFactory{}
	agent := NewAgentWithSessions(factory.newSession, store)
	t.Cleanup(func() { _ = agent.Close() })
	if err := agent.BeginCall("chat-a"); err != nil {
		t.Fatalf("BeginCall() error = %v", err)
	}

	if reply, err := agent.Complete(t.Context(), []string{"first"}); err != nil || reply != "reply:first" {
		t.Fatalf("first Complete() = (%q, %v), want reply:first", reply, err)
	}
	if reply, err := agent.Complete(t.Context(), []string{"unrelated follow-up"}); err != nil || reply != "reply:unrelated follow-up" {
		t.Fatalf("second Complete() = (%q, %v), want reply:unrelated follow-up", reply, err)
	}
	if ids := factory.recordedSessionIDs(); len(ids) != 1 {
		t.Fatalf("chat mode created %d sessions, want 1", len(ids))
	}
	if prompts := factory.sessions[0].recordedPrompts(); len(prompts) != 2 || prompts[0] != "first" || prompts[1] != "unrelated follow-up" {
		t.Fatalf("chat session prompts = %v, want [first unrelated follow-up]", prompts)
	}
}

func TestAgentSwitchesChatSessions(t *testing.T) {
	store, err := LoadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatalf("LoadSessionStore() error = %v", err)
	}
	factory := &stubFactory{}
	agent := NewAgentWithSessions(factory.newSession, store)
	t.Cleanup(func() { _ = agent.Close() })

	if err := agent.BeginCall("chat-a"); err != nil {
		t.Fatalf("BeginCall(chat-a) error = %v", err)
	}
	if _, err := agent.Complete(t.Context(), []string{"a"}); err != nil {
		t.Fatalf("Complete(chat-a) error = %v", err)
	}
	agent.EndCall("chat-a")
	if err := agent.BeginCall("chat-b"); err != nil {
		t.Fatalf("BeginCall(chat-b) error = %v", err)
	}
	if _, err := agent.Complete(t.Context(), []string{"b"}); err != nil {
		t.Fatalf("Complete(chat-b) error = %v", err)
	}

	ids := factory.recordedSessionIDs()
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Fatalf("chat session ids = %v, want two distinct IDs", ids)
	}
	if prompts := factory.sessions[1].recordedPrompts(); len(prompts) != 1 || prompts[0] != "b" {
		t.Fatalf("second chat prompts = %v, want [b]", prompts)
	}
}

func TestBeginCallRequiresSessionStore(t *testing.T) {
	agent := NewAgent((&stubFactory{}).newSession)
	t.Cleanup(func() { _ = agent.Close() })
	if err := agent.BeginCall("chat-a"); err == nil {
		t.Fatal("BeginCall() error = nil, want missing store error")
	}
}
