package ompagent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"speech-omp-proxy/internal/omprpc"
)

// ErrNoUsers means a Chat Completions request carries no user message.
var ErrNoUsers = errors.New("messages must include a non-empty user message")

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

	mu            sync.Mutex
	session       Session
	sessionID     string
	lastUsers     []string
	activeChat    string
	active        bool
	activeSession Session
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
	a.mu.Unlock()
	desiredID := ""
	if activeChat != "" {
		if a.store == nil {
			return errors.New("session store is not configured for chat sessions")
		}
		id, err := a.store.IDFor(activeChat)
		if err != nil {
			return err
		}
		desiredID = id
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
		return errors.New("chat id is empty")
	}
	if a.store == nil {
		return errors.New("session store is not configured for chat sessions")
	}
	if _, err := a.store.IDFor(chatID); err != nil {
		return err
	}
	a.mu.Lock()
	a.activeChat = chatID
	a.lastUsers = nil
	a.mu.Unlock()
	return nil
}

// EndCall releases the active Open WebUI chat while keeping its OMP session process warm.
func (a *Agent) EndCall(chatID string) {
	chatID = strings.TrimSpace(chatID)
	a.mu.Lock()
	if a.activeChat == chatID {
		a.activeChat = ""
		a.lastUsers = nil
	}
	a.mu.Unlock()
}

func (a *Agent) restartSession(ctx context.Context, target Session) error {
	if target != nil {
		a.discardSession(target)
	}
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

	a.mu.Lock()
	a.active = true
	a.activeSession = session
	a.mu.Unlock()

	reply, err := session.Prompt(ctx, prompt)

	a.mu.Lock()
	a.active = false
	a.activeSession = nil
	if err == nil {
		a.lastUsers = append([]string(nil), users...)
	}
	a.mu.Unlock()

	if err != nil && errors.Is(err, omprpc.ErrProcess) {
		a.discardSession(session)
	}
	return reply, err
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
