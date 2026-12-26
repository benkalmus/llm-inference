package ompagent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"speech-omp-proxy/internal/omprpc"
)

// ErrNoUsers means a Chat Completions request carries no user message.
var ErrNoUsers = errors.New("messages must include a non-empty user message")

var unmappedHandoffWindow = 3 * time.Minute

// Session is one OMP RPC conversation process.
type Session interface {
	Start(ctx context.Context) error
	Prompt(ctx context.Context, message string) (string, error)
	Steer(ctx context.Context, message string) error
	IsAlive() bool
	Close() error
}

// Factory creates an OMP RPC session, optionally identified by an OMP session UUID.
type Factory func(sessionID string) Session

// Agent serializes Chat Completions turns onto one persistent OMP process.
type Agent struct {
	factory Factory
	store   *SessionStore
	turn    chan struct{}

	mu               sync.Mutex
	session          Session
	sessionID        string
	lastUsers        []string
	activeChat       string
	unkeyedCallID    string
	unkeyedTurnUsed  bool
	pendingHandoff   string
	pendingHandoffAt time.Time
	active           bool
	activeSession    Session
}

// NewAgent creates an agent backed by factory sessions without persistent chat mapping.
func NewAgent(factory Factory) *Agent {
	return NewAgentWithSessions(factory, nil)
}

// NewAgentWithSessions creates an agent that maps Open WebUI chats to persistent OMP session UUIDs.
func NewAgentWithSessions(factory Factory, store *SessionStore) *Agent {
	return &Agent{factory: factory, store: store, turn: make(chan struct{}, 1)}
}

func (a *Agent) acquireTurn(ctx context.Context) error {
	select {
	case a.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *Agent) releaseTurn() {
	<-a.turn
}

// Start eagerly starts the persistent OMP process.
func (a *Agent) Start(ctx context.Context) error {
	if err := a.acquireTurn(ctx); err != nil {
		return err
	}
	defer a.releaseTurn()
	return a.ensureSession(ctx)
}

func (a *Agent) ensureSession(ctx context.Context) error {
	a.mu.Lock()
	activeChat := a.activeChat
	unkeyedCallID := a.unkeyedCallID
	a.mu.Unlock()
	desiredID := ""
	switch {
	case activeChat != "":
		if a.store == nil {
			return errors.New("session store is not configured for chat sessions")
		}
		id, err := a.store.IDFor(activeChat)
		if err != nil {
			return err
		}
		desiredID = id
	case unkeyedCallID != "":
		desiredID = unkeyedCallID
	}
	a.mu.Lock()
	current := a.session
	currentID := a.sessionID
	alive := current != nil && current.IsAlive()
	a.mu.Unlock()
	if alive && currentID == desiredID {
		return nil
	}
	if current != nil {
		a.discardSession(current)
	}
	next := a.factory(desiredID)
	if err := next.Start(ctx); err != nil {
		_ = next.Close()
		return err
	}
	a.mu.Lock()
	a.session = next
	a.sessionID = desiredID
	a.lastUsers = nil
	a.mu.Unlock()
	return nil
}

func (a *Agent) discardSession(target Session) {
	a.mu.Lock()
	if a.session == target {
		a.session = nil
		a.sessionID = ""
		a.lastUsers = nil
	}
	a.mu.Unlock()
	if target != nil {
		_ = target.Close()
	}
}

// BeginCall selects the persistent OMP session for an Open WebUI chat and resets per-call turn tracking.
func (a *Agent) BeginCall(chatID string) error {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return a.beginUnkeyedCall()
	}
	return a.beginKeyedCall(chatID)
}

func (a *Agent) beginUnkeyedCall() error {
	unkeyedID := ""
	if a.store != nil {
		id, err := newSessionUUID()
		if err != nil {
			return err
		}
		unkeyedID = id
	}
	a.mu.Lock()
	a.activeChat = ""
	a.unkeyedCallID = unkeyedID
	a.unkeyedTurnUsed = false
	a.pendingHandoff = ""
	a.pendingHandoffAt = time.Time{}
	a.lastUsers = nil
	a.mu.Unlock()
	return nil
}

func (a *Agent) beginKeyedCall(chatID string) error {
	if a.store == nil {
		return errors.New("session store is not configured for chat sessions")
	}
	pendingID, pendingAt := a.takeHandoff()
	if _, found := a.store.Lookup(chatID); !found {
		if err := a.assignChatSession(chatID, pendingID, pendingAt); err != nil {
			return err
		}
	}
	a.mu.Lock()
	a.activeChat = chatID
	a.unkeyedCallID = ""
	a.unkeyedTurnUsed = false
	a.lastUsers = nil
	a.mu.Unlock()
	return nil
}

func (a *Agent) takeHandoff() (string, time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := a.pendingHandoff
	at := a.pendingHandoffAt
	a.pendingHandoff = ""
	a.pendingHandoffAt = time.Time{}
	return id, at
}

func (a *Agent) assignChatSession(chatID, pendingID string, pendingAt time.Time) error {
	if pendingID != "" && !pendingAt.IsZero() && time.Since(pendingAt) <= unmappedHandoffWindow {
		return a.store.Bind(chatID, pendingID)
	}
	_, err := a.store.IDFor(chatID)
	return err
}

// EndCall releases the active Open WebUI chat while keeping its OMP session process warm.
func (a *Agent) EndCall(chatID string) {
	chatID = strings.TrimSpace(chatID)
	a.mu.Lock()
	defer a.mu.Unlock()
	if chatID == "" {
		if a.activeChat != "" {
			return
		}
		if a.unkeyedTurnUsed && a.unkeyedCallID != "" && a.sessionID == a.unkeyedCallID {
			a.pendingHandoff = a.sessionID
			a.pendingHandoffAt = time.Now()
		}
		a.unkeyedCallID = ""
		a.unkeyedTurnUsed = false
		a.lastUsers = nil
		return
	}
	if a.activeChat == chatID {
		a.activeChat = ""
		a.lastUsers = nil
	}
}

func (a *Agent) restartSession(ctx context.Context, target Session) error {
	if target != nil {
		a.discardSession(target)
	}
	a.mu.Lock()
	if a.activeChat == "" && a.unkeyedCallID != "" {
		id, err := newSessionUUID()
		if err != nil {
			a.mu.Unlock()
			return err
		}
		a.unkeyedCallID = id
	}
	a.mu.Unlock()
	return a.ensureSession(ctx)
}

// Complete sends new user text to OMP and returns the final assistant reply.
func (a *Agent) Complete(ctx context.Context, users []string) (string, error) {
	if len(users) == 0 {
		return "", ErrNoUsers
	}
	if err := a.acquireTurn(ctx); err != nil {
		return "", err
	}
	defer a.releaseTurn()
	session, prompt, err := a.prepareTurn(ctx, users)
	if err != nil {
		return "", err
	}

	unkeyed := a.beginPrompt(session)
	reply, err := session.Prompt(ctx, prompt)
	a.finishPrompt(users, err, unkeyed)

	if err != nil && errors.Is(err, omprpc.ErrProcess) {
		a.discardSession(session)
	}
	return reply, err
}

func (a *Agent) beginPrompt(session Session) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	unkeyed := a.activeChat == "" && a.unkeyedCallID != ""
	a.active = true
	a.activeSession = session
	return unkeyed
}

func (a *Agent) finishPrompt(users []string, err error, unkeyed bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.active = false
	a.activeSession = nil
	if err != nil {
		return
	}
	a.lastUsers = append([]string(nil), users...)
	if unkeyed && a.activeChat == "" && a.unkeyedCallID != "" {
		a.unkeyedTurnUsed = true
	}
}

func (a *Agent) prepareTurn(ctx context.Context, users []string) (Session, string, error) {
	if err := a.ensureSession(ctx); err != nil {
		return nil, "", err
	}
	current := append([]string(nil), users...)
	a.mu.Lock()
	previous := append([]string(nil), a.lastUsers...)
	session := a.session
	chatMode := a.activeChat != ""
	a.mu.Unlock()

	prompt, continues := continuationPrompt(previous, current)
	if continues {
		return session, prompt, nil
	}
	if !chatMode && len(previous) > 0 {
		if err := a.restartSession(ctx, session); err != nil {
			return nil, "", err
		}
		a.mu.Lock()
		session = a.session
		a.mu.Unlock()
	}
	return session, current[len(current)-1], nil
}

// Steer queues advice into the active OMP run, returning false when idle.
func (a *Agent) Steer(ctx context.Context, message string) (bool, error) {
	if strings.TrimSpace(message) == "" {
		return false, nil
	}
	a.mu.Lock()
	active := a.active
	session := a.activeSession
	a.mu.Unlock()
	if !active || session == nil {
		return false, nil
	}
	if err := session.Steer(ctx, message); err != nil {
		return false, err
	}
	return true, nil
}

// Active reports whether an OMP prompt is currently running.
func (a *Agent) Active() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.active
}

// IsAlive reports whether the persistent OMP process is running.
func (a *Agent) IsAlive() bool {
	a.mu.Lock()
	session := a.session
	a.mu.Unlock()
	return session != nil && session.IsAlive()
}

// Close stops the persistent OMP process.
func (a *Agent) Close() error {
	a.mu.Lock()
	session := a.session
	a.session = nil
	a.sessionID = ""
	a.lastUsers = nil
	a.activeChat = ""
	a.unkeyedCallID = ""
	a.unkeyedTurnUsed = false
	a.pendingHandoff = ""
	a.pendingHandoffAt = time.Time{}
	a.active = false
	a.activeSession = nil
	a.mu.Unlock()
	if session != nil {
		return session.Close()
	}
	return nil
}

func continuationPrompt(previous, current []string) (string, bool) {
	if len(previous) == 0 || len(current) == 0 {
		return "", false
	}
	if len(current) > len(previous) && slices.Equal(current[:len(previous)], previous) {
		return strings.Join(current[len(previous):], "\n\n"), true
	}
	if len(current) != len(previous) {
		return "", false
	}
	if current[len(current)-1] == previous[len(previous)-1] {
		return previous[len(previous)-1], true
	}
	if len(previous) > 1 && slices.Equal(current[:len(current)-1], previous[:len(previous)-1]) {
		return current[len(current)-1], true
	}
	return "", false
}
