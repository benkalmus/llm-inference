package ompagent

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"speech-omp-proxy/internal/omprpc"
)

type stubSession struct {
	mu       sync.Mutex
	started  bool
	alive    bool
	closed   bool
	prompts  []string
	steers   []string
	block    chan struct{}
	startedC chan struct{}
	promptFn func(ctx context.Context, message string) (string, error)
}

func newStubSession() *stubSession {
	return &stubSession{alive: true, startedC: make(chan struct{}, 1)}
}

func (s *stubSession) Start(context.Context) error {
	s.mu.Lock()
	s.started = true
	s.mu.Unlock()
	select {
	case s.startedC <- struct{}{}:
	default:
	}
	return nil
}

func (s *stubSession) Prompt(ctx context.Context, message string) (string, error) {
	s.mu.Lock()
	s.prompts = append(s.prompts, message)
	block := s.block
	promptFn := s.promptFn
	s.mu.Unlock()
	if promptFn != nil {
		return promptFn(ctx, message)
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return "reply:" + message, nil
}

func (s *stubSession) Steer(_ context.Context, message string) error {
	s.mu.Lock()
	s.steers = append(s.steers, message)
	s.mu.Unlock()
	return nil
}

func (s *stubSession) IsAlive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.alive && !s.closed
}

func (s *stubSession) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

func (s *stubSession) recordedPrompts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.prompts...)
}

func (s *stubSession) recordedSteers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.steers...)
}

type stubFactory struct {
	mu         sync.Mutex
	sessions   []*stubSession
	sessionIDs []string
}

func (f *stubFactory) newSession(sessionID string) Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	session := newStubSession()
	f.sessions = append(f.sessions, session)
	f.sessionIDs = append(f.sessionIDs, sessionID)
	return session
}

func (f *stubFactory) recordedSessionIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sessionIDs...)
}

func TestCompleteContinuesAndRestartsConversation(t *testing.T) {
	factory := &stubFactory{}
	agent := NewAgent(factory.newSession)
	t.Cleanup(func() { _ = agent.Close() })

	cases := []struct {
		users []string
		want  string
	}{
		{users: []string{"first"}, want: "reply:first"},
		{users: []string{"first", "second"}, want: "reply:second"},
		{users: []string{"first", "second", "second"}, want: "reply:second"},
		{users: []string{"new topic"}, want: "reply:new topic"},
	}
	for _, tc := range cases {
		reply, err := agent.Complete(t.Context(), tc.users)
		if err != nil {
			t.Fatalf("Complete(%v) error = %v", tc.users, err)
		}
		if reply != tc.want {
			t.Fatalf("Complete(%v) = %q, want %q", tc.users, reply, tc.want)
		}
	}

	if len(factory.sessions) != 2 {
		t.Fatalf("factory created %d sessions, want 2", len(factory.sessions))
	}
	first, second := factory.sessions[0], factory.sessions[1]
	if prompts := first.recordedPrompts(); len(prompts) != 3 || prompts[0] != "first" || prompts[1] != "second" || prompts[2] != "second" {
		t.Fatalf("first session prompts = %v, want [first second second]", prompts)
	}
	if !first.closed {
		t.Fatal("first session should be closed after conversation restart")
	}
	if prompts := second.recordedPrompts(); len(prompts) != 1 || prompts[0] != "new topic" {
		t.Fatalf("second session prompts = %v, want [new topic]", prompts)
	}
}

func TestCompleteRestartsAfterProcessExit(t *testing.T) {
	factory := &stubFactory{}
	agent := NewAgent(factory.newSession)
	t.Cleanup(func() { _ = agent.Close() })

	if _, err := agent.Complete(t.Context(), []string{"first"}); err != nil {
		t.Fatalf("first Complete() error = %v", err)
	}
	factory.sessions[0].mu.Lock()
	factory.sessions[0].alive = false
	factory.sessions[0].mu.Unlock()

	reply, err := agent.Complete(t.Context(), []string{"first", "second"})

	if err != nil || reply != "reply:second" {
		t.Fatalf("second Complete() = (%q, %v), want reply:second", reply, err)
	}
	if len(factory.sessions) != 2 {
		t.Fatalf("factory created %d sessions, want 2", len(factory.sessions))
	}
	if prompts := factory.sessions[1].recordedPrompts(); len(prompts) != 1 || prompts[0] != "second" {
		t.Fatalf("restarted session prompts = %v, want [second]", prompts)
	}
}

func TestCompleteDiscardsSessionOnProcessError(t *testing.T) {
	factory := &stubFactory{}
	session := newStubSession()
	session.promptFn = func(context.Context, string) (string, error) {
		return "", &omprpc.ProcessError{Message: "broken"}
	}
	factory.sessions = append(factory.sessions, session)
	callCount := 0
	agent := NewAgent(func(string) Session {
		if callCount == 0 {
			callCount++
			return session
		}
		return factory.newSession("")
	})
	t.Cleanup(func() { _ = agent.Close() })

	_, err := agent.Complete(t.Context(), []string{"first"})

	if !errors.Is(err, omprpc.ErrProcess) {
		t.Fatalf("Complete() error = %v, want ErrProcess", err)
	}
	if !session.closed {
		t.Fatal("dead session should be closed after process error")
	}
	reply, err := agent.Complete(t.Context(), []string{"first"})
	if err != nil || reply != "reply:first" {
		t.Fatalf("retry Complete() = (%q, %v), want reply:first", reply, err)
	}
}

func TestSteerOnlyWhileTurnActive(t *testing.T) {
	factory := &stubFactory{}
	agent := NewAgent(factory.newSession)
	t.Cleanup(func() { _ = agent.Close() })
	if err := agent.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	session := factory.sessions[0]
	session.block = make(chan struct{})
	result := make(chan string, 1)
	go func() {
		reply, err := agent.Complete(t.Context(), []string{"first"})
		if err != nil {
			result <- "error:" + err.Error()
			return
		}
		result <- reply
	}()
	select {
	case <-session.startedC:
	case <-time.After(time.Second):
		t.Fatal("session did not start prompt")
	}
	deadline := time.Now().Add(time.Second)
	for !agent.Active() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !agent.Active() {
		t.Fatal("agent should report active while prompt runs")
	}

	accepted, err := agent.Steer(t.Context(), "also check logs")

	if err != nil || !accepted {
		t.Fatalf("Steer() = (%v, %v), want accepted", accepted, err)
	}
	if steers := session.recordedSteers(); len(steers) != 1 || steers[0] != "also check logs" {
		t.Fatalf("recorded steers = %v, want [also check logs]", steers)
	}
	close(session.block)
	if reply := <-result; reply != "reply:first" {
		t.Fatalf("Complete() = %q, want reply:first", reply)
	}
	if agent.Active() {
		t.Fatal("agent should be idle after prompt completes")
	}
	accepted, err = agent.Steer(t.Context(), "too late")
	if err != nil || accepted {
		t.Fatalf("idle Steer() = (%v, %v), want not accepted", accepted, err)
	}
}
