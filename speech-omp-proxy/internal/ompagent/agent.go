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

// Factory creates a fresh OMP RPC session.
type Factory func() Session

// Agent serializes Chat Completions turns onto one persistent OMP process.
type Agent struct {
	factory Factory
	turn    chan struct{}

	mu            sync.Mutex
	session       Session
	lastUsers     []string
	active        bool
	activeSession Session
}

// NewAgent creates an agent backed by factory sessions.
func NewAgent(factory Factory) *Agent {
	return &Agent{factory: factory, turn: make(chan struct{}, 1)}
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
	current := a.session
	alive := current != nil && current.IsAlive()
	a.mu.Unlock()
	if alive {
		return nil
	}
	if current != nil {
		a.discardSession(current)
	}
	next := a.factory()
	if err := next.Start(ctx); err != nil {
		_ = next.Close()
		return err
	}
	a.mu.Lock()
	a.session = next
	a.lastUsers = nil
	a.mu.Unlock()
	return nil
}

func (a *Agent) discardSession(target Session) {
	a.mu.Lock()
	if a.session == target {
		a.session = nil
		a.lastUsers = nil
	}
	a.mu.Unlock()
	if target != nil {
		_ = target.Close()
	}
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
	if err := a.ensureSession(ctx); err != nil {
		return "", err
	}

	current := append([]string(nil), users...)
	a.mu.Lock()
	previous := append([]string(nil), a.lastUsers...)
	session := a.session
	a.mu.Unlock()

	prompt, continues := continuationPrompt(previous, current)
	if !continues {
		if len(previous) > 0 {
			if err := a.restartSession(ctx, session); err != nil {
				return "", err
			}
			a.mu.Lock()
			session = a.session
			a.mu.Unlock()
		}
		prompt = current[len(current)-1]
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
		a.lastUsers = current
	}
	a.mu.Unlock()

	if err != nil && errors.Is(err, omprpc.ErrProcess) {
		a.discardSession(session)
	}
	return reply, err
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
	a.lastUsers = nil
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
