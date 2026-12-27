package ompagent

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"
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

func TestSessionStoreNewSwitchSwap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	store, err := LoadSessionStore(path)
	if err != nil {
		t.Fatalf("LoadSessionStore() error = %v", err)
	}
	original, err := store.IDFor("chat-a")
	if err != nil {
		t.Fatalf("IDFor(chat-a) error = %v", err)
	}
	if _, err := store.IDFor("chat-b"); err != nil {
		t.Fatalf("IDFor(chat-b) error = %v", err)
	}

	fresh, err := store.New("chat-a")
	if err != nil {
		t.Fatalf("New(chat-a) error = %v", err)
	}
	if fresh == original || !uuidPattern.MatchString(fresh) {
		t.Fatalf("New(chat-a) = %q, want a fresh UUID distinct from %q", fresh, original)
	}
	if got, ok := store.Lookup("chat-a"); !ok || got != fresh {
		t.Fatalf("Lookup(chat-a) = (%q, %t), want %q", got, ok, fresh)
	}

	if err := store.Switch("chat-a", original); err != nil {
		t.Fatalf("Switch(chat-a) error = %v", err)
	}
	if got, ok := store.Lookup("chat-a"); !ok || got != original {
		t.Fatalf("after Switch Lookup(chat-a) = (%q, %t), want %q", got, ok, original)
	}

	if err := store.Swap("chat-a", "chat-b"); err != nil {
		t.Fatalf("Swap() error = %v", err)
	}
	aAfter, _ := store.Lookup("chat-a")
	bAfter, _ := store.Lookup("chat-b")
	if aAfter == original {
		t.Fatalf("after Swap chat-a = %q, want chat-b's old id, not %q", aAfter, original)
	}
	if bAfter != original {
		t.Fatalf("after Swap chat-b = %q, want chat-a's old id %q", bAfter, original)
	}

	reloaded, err := LoadSessionStore(path)
	if err != nil {
		t.Fatalf("LoadSessionStore(reload) error = %v", err)
	}
	if got, ok := reloaded.Lookup("chat-a"); !ok || got != aAfter {
		t.Fatalf("reloaded chat-a = (%q, %t), want %q", got, ok, aAfter)
	}
}

func TestSessionStoreSwapRequiresBothMapped(t *testing.T) {
	store, err := LoadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatalf("LoadSessionStore() error = %v", err)
	}
	if _, err := store.IDFor("chat-a"); err != nil {
		t.Fatalf("IDFor(chat-a) error = %v", err)
	}
	if err := store.Swap("chat-a", "chat-missing"); err == nil {
		t.Fatal("Swap() error = nil, want error when one chat is unmapped")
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

func TestSessionStoreLookupAndBind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	store, err := LoadSessionStore(path)
	if err != nil {
		t.Fatalf("LoadSessionStore() error = %v", err)
	}
	sessionID := "11111111-2222-4333-8444-555555555555"

	if _, found := store.Lookup("chat-a"); found {
		t.Fatal("Lookup(chat-a) found = true, want false")
	}
	if err := store.Bind("chat-a", sessionID); err != nil {
		t.Fatalf("Bind() error = %v", err)
	}
	got, found := store.Lookup("chat-a")
	if !found || got != sessionID {
		t.Fatalf("Lookup(chat-a) = (%q, %v), want (%q, true)", got, found, sessionID)
	}
	if err := store.Bind("chat-a", "other-session"); err == nil {
		t.Fatal("Bind() existing chat error = nil, want duplicate mapping error")
	}
	reloaded, err := LoadSessionStore(path)
	if err != nil {
		t.Fatalf("LoadSessionStore(reload) error = %v", err)
	}
	got, found = reloaded.Lookup("chat-a")
	if !found || got != sessionID {
		t.Fatalf("reloaded Lookup(chat-a) = (%q, %v), want (%q, true)", got, found, sessionID)
	}
}

func TestAgentHandsOffUnkeyedSessionToNextChat(t *testing.T) {
	store, err := LoadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatalf("LoadSessionStore() error = %v", err)
	}
	factory := &stubFactory{}
	agent := NewAgentWithSessions(factory.newSession, store)
	t.Cleanup(func() { _ = agent.Close() })

	if err := agent.BeginCall(""); err != nil {
		t.Fatalf("BeginCall(unkeyed) error = %v", err)
	}
	if _, err := agent.Complete(t.Context(), []string{"first"}); err != nil {
		t.Fatalf("unkeyed Complete() error = %v", err)
	}
	agent.EndCall("")
	unkeyedID := factory.recordedSessionIDs()[0]

	if err := agent.BeginCall("chat-a"); err != nil {
		t.Fatalf("BeginCall(chat-a) error = %v", err)
	}
	mappedID, found := store.Lookup("chat-a")
	if !found || mappedID != unkeyedID {
		t.Fatalf("Lookup(chat-a) = (%q, %v), want (%q, true)", mappedID, found, unkeyedID)
	}
	if _, err := agent.Complete(t.Context(), []string{"second"}); err != nil {
		t.Fatalf("adopted Complete() error = %v", err)
	}
	ids := factory.recordedSessionIDs()
	if len(ids) != 1 || ids[0] != unkeyedID {
		t.Fatalf("factory session ids = %v, want [%s]", ids, unkeyedID)
	}
	if prompts := factory.sessions[0].recordedPrompts(); len(prompts) != 2 || prompts[0] != "first" || prompts[1] != "second" {
		t.Fatalf("adopted session prompts = %v, want [first second]", prompts)
	}
}

func TestAgentUnkeyedRestartRotatesHandoffSession(t *testing.T) {
	store, err := LoadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatalf("LoadSessionStore() error = %v", err)
	}
	factory := &stubFactory{}
	agent := NewAgentWithSessions(factory.newSession, store)
	t.Cleanup(func() { _ = agent.Close() })

	if err := agent.BeginCall(""); err != nil {
		t.Fatalf("BeginCall(unkeyed) error = %v", err)
	}
	if _, err := agent.Complete(t.Context(), []string{"first"}); err != nil {
		t.Fatalf("first Complete() error = %v", err)
	}
	if _, err := agent.Complete(t.Context(), []string{"new topic"}); err != nil {
		t.Fatalf("second Complete() error = %v", err)
	}
	agent.EndCall("")
	ids := factory.recordedSessionIDs()
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Fatalf("unkeyed session ids = %v, want two distinct IDs", ids)
	}

	if err := agent.BeginCall("chat-a"); err != nil {
		t.Fatalf("BeginCall(chat-a) error = %v", err)
	}
	mappedID, found := store.Lookup("chat-a")
	if !found || mappedID != ids[1] {
		t.Fatalf("Lookup(chat-a) = (%q, %v), want post-restart id (%q, true)", mappedID, found, ids[1])
	}
}

func TestAgentHandoffExpires(t *testing.T) {
	oldWindow := unmappedHandoffWindow
	unmappedHandoffWindow = 25 * time.Millisecond
	t.Cleanup(func() { unmappedHandoffWindow = oldWindow })

	store, err := LoadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatalf("LoadSessionStore() error = %v", err)
	}
	factory := &stubFactory{}
	agent := NewAgentWithSessions(factory.newSession, store)
	t.Cleanup(func() { _ = agent.Close() })

	if err := agent.BeginCall(""); err != nil {
		t.Fatalf("BeginCall(unkeyed) error = %v", err)
	}
	if _, err := agent.Complete(t.Context(), []string{"first"}); err != nil {
		t.Fatalf("unkeyed Complete() error = %v", err)
	}
	agent.EndCall("")
	unkeyedID := factory.recordedSessionIDs()[0]
	time.Sleep(45 * time.Millisecond)

	if err := agent.BeginCall("chat-late"); err != nil {
		t.Fatalf("BeginCall(chat-late) error = %v", err)
	}
	mappedID, found := store.Lookup("chat-late")
	if !found {
		t.Fatal("Lookup(chat-late) found = false, want new mapping")
	}
	if mappedID == unkeyedID {
		t.Fatalf("Lookup(chat-late) = %q, want expired handoff not adopted", mappedID)
	}
}

func TestAgentMappedCallClearsHandoff(t *testing.T) {
	store, err := LoadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatalf("LoadSessionStore() error = %v", err)
	}
	existingID, err := store.IDFor("chat-existing")
	if err != nil {
		t.Fatalf("IDFor(chat-existing) error = %v", err)
	}
	factory := &stubFactory{}
	agent := NewAgentWithSessions(factory.newSession, store)
	t.Cleanup(func() { _ = agent.Close() })

	if err := agent.BeginCall(""); err != nil {
		t.Fatalf("BeginCall(unkeyed) error = %v", err)
	}
	if _, err := agent.Complete(t.Context(), []string{"first"}); err != nil {
		t.Fatalf("unkeyed Complete() error = %v", err)
	}
	agent.EndCall("")
	unkeyedID := factory.recordedSessionIDs()[0]

	if err := agent.BeginCall("chat-existing"); err != nil {
		t.Fatalf("BeginCall(chat-existing) error = %v", err)
	}
	agent.EndCall("chat-existing")
	if mappedID, found := store.Lookup("chat-existing"); !found || mappedID != existingID {
		t.Fatalf("Lookup(chat-existing) = (%q, %v), want (%q, true)", mappedID, found, existingID)
	}
	if err := agent.BeginCall("chat-new"); err != nil {
		t.Fatalf("BeginCall(chat-new) error = %v", err)
	}
	newID, found := store.Lookup("chat-new")
	if !found {
		t.Fatal("Lookup(chat-new) found = false, want new mapping")
	}
	if newID == unkeyedID {
		t.Fatalf("Lookup(chat-new) = %q, want mapped-call handoff cleared", newID)
	}
}

func TestAgentTurnlessUnkeyedCallStoresNoHandoff(t *testing.T) {
	store, err := LoadSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatalf("LoadSessionStore() error = %v", err)
	}
	factory := &stubFactory{}
	agent := NewAgentWithSessions(factory.newSession, store)
	t.Cleanup(func() { _ = agent.Close() })

	if err := agent.BeginCall(""); err != nil {
		t.Fatalf("BeginCall(unkeyed) error = %v", err)
	}
	unkeyedID := agent.unkeyedCallID
	agent.EndCall("")
	if err := agent.BeginCall("chat-empty"); err != nil {
		t.Fatalf("BeginCall(chat-empty) error = %v", err)
	}
	mappedID, found := store.Lookup("chat-empty")
	if !found {
		t.Fatal("Lookup(chat-empty) found = false, want new mapping")
	}
	if mappedID == unkeyedID {
		t.Fatalf("Lookup(chat-empty) = %q, want turnless handoff not adopted", mappedID)
	}
}
