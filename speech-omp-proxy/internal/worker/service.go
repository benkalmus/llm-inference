package worker

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"sync"
	"time"

	"speech-omp-proxy/internal/voicestore"
)

// Runner executes prompts against the OMP session layer.
type Runner interface {
	BeginCall(chatID string) error
	Complete(ctx context.Context, users []string) (string, error)
	EndCall(chatID string)
	Steer(ctx context.Context, message string) (bool, error)
}

// SessionController exposes the chat-to-session mapping and its mutations for the
// sessions endpoint: list, create a fresh session, switch to another, and swap two.
type SessionController interface {
	All() map[string]string
	New(chatID string) (string, error)
	Switch(chatID, sessionID string) error
	Swap(chatIDA, chatIDB string) error
}

type taskRecord struct {
	task   Task
	events []Event
	notify chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
}

// Service owns the task queue and runs one task at a time on a single worker.
type Service struct {
	runner    Runner
	voice     *voicestore.Store
	publisher EventPublisher
	dialogs   *DialogCoordinator
	sessions  SessionController

	mu         sync.Mutex
	tasks      map[string]*taskRecord
	queue      []*taskRecord
	wake       chan struct{}
	ctx        context.Context
	cancel     context.CancelFunc
	closed     bool
	workerDone chan struct{}
}

// NewService creates a service with a single FIFO worker goroutine. The voice
// store, when non-nil, persists spoken turns for the voice chat endpoints.
func NewService(runner Runner, voice *voicestore.Store) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	service := &Service{
		runner:     runner,
		voice:      voice,
		tasks:      make(map[string]*taskRecord),
		wake:       make(chan struct{}, 1),
		ctx:        ctx,
		cancel:     cancel,
		workerDone: make(chan struct{}),
	}
	go service.loop()
	return service
}

func (s *Service) signalWake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// SetPublisher installs the event publisher used to forward task lifecycle
// events to the live room. Safe to call before the worker starts.
func (s *Service) SetPublisher(publisher EventPublisher) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.publisher = publisher
}

// SetDialogs installs the dialog coordinator that answers interactive OMP
// dialogs. Safe to call before the worker starts.
func (s *Service) SetDialogs(dialogs *DialogCoordinator) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dialogs = dialogs
}

// SetSessions installs the chat-to-session controller used by the sessions
// endpoint. Safe to call before the worker starts.
func (s *Service) SetSessions(sessions SessionController) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions = sessions
}

// publishEvent forwards the just-recorded event. The caller holds s.mu, so the
// publisher and task fields are read without re-locking.
func (s *Service) publishEvent(record *taskRecord) {
	publisher := s.publisher
	if publisher == nil {
		return
	}
	chatID := record.task.ChatID
	event := record.events[len(record.events)-1]
	go publisher.Publish(chatID, event)
}

// CreateTask validates and enqueues a new task.
func (s *Service) CreateTask(chatID, prompt string) (Task, error) {
	chatID = strings.TrimSpace(chatID)
	prompt = strings.TrimSpace(prompt)
	if chatID == "" {
		return Task{}, fmt.Errorf("%w: chat_id is required", ErrInvalid)
	}
	if prompt == "" {
		return Task{}, fmt.Errorf("%w: prompt is required", ErrInvalid)
	}
	id, err := newUUID()
	if err != nil {
		return Task{}, err
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Task{}, ErrClosed
	}
	record := &taskRecord{
		task: Task{
			ID:        id,
			ChatID:    chatID,
			Prompt:    prompt,
			State:     StateQueued,
			CreatedAt: &now,
		},
		notify: make(chan struct{}),
	}
	s.tasks[id] = record
	s.queue = append(s.queue, record)
	s.recordEventLocked(record)
	s.signalWake()
	return cloneTask(record.task), nil
}

// GetTask returns the current snapshot for task ID.
func (s *Service) GetTask(id string) (Task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.tasks[id]
	if !ok {
		return Task{}, false
	}
	return cloneTask(record.task), true
}

// LatestTaskForChat returns the most recently created task for a chat, so a
// caller that lost its task id (after a reconnect) can still poll the task.
func (s *Service) LatestTaskForChat(chatID string) (Task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var latest *taskRecord
	for _, record := range s.tasks {
		if record.task.ChatID != chatID {
			continue
		}
		if latest == nil || record.task.CreatedAt.After(*latest.task.CreatedAt) {
			latest = record
		}
	}
	if latest == nil {
		return Task{}, false
	}
	return cloneTask(latest.task), true
}

// CancelTask cancels a queued or running task.
func (s *Service) CancelTask(id string) (Task, error) {
	s.mu.Lock()
	record, ok := s.tasks[id]
	if !ok {
		s.mu.Unlock()
		return Task{}, ErrNotFound
	}
	if terminalState(record.task.State) {
		task := cloneTask(record.task)
		s.mu.Unlock()
		return task, fmt.Errorf("%w: task is %s", ErrConflict, task.State)
	}
	wasQueued := record.task.State == StateQueued
	cancel := record.cancel
	record.cancel = nil
	record.ctx = nil
	now := time.Now()
	record.task.State = StateCancelled
	record.task.Result = ""
	record.task.Error = "cancelled"
	record.task.FinishedAt = &now
	if wasQueued {
		s.removeQueuedLocked(record)
	}
	s.recordEventLocked(record)
	task := cloneTask(record.task)
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return task, nil
}

func (s *Service) removeQueuedLocked(target *taskRecord) {
	for i, record := range s.queue {
		if record == target {
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			return
		}
	}
}

// SteerTask forwards a steering message to the running task's OMP session.
func (s *Service) SteerTask(ctx context.Context, id, message string) (bool, error) {
	message = strings.TrimSpace(message)
	if message == "" {
		return false, fmt.Errorf("%w: message is required", ErrInvalid)
	}
	s.mu.Lock()
	record, ok := s.tasks[id]
	if !ok {
		s.mu.Unlock()
		return false, ErrNotFound
	}
	if record.task.State != StateRunning {
		state := record.task.State
		s.mu.Unlock()
		return false, fmt.Errorf("%w: task is %s", ErrConflict, state)
	}
	runCtx := record.ctx
	if runCtx == nil {
		runCtx = ctx
	}
	s.mu.Unlock()
	return s.runner.Steer(runCtx, message)
}

func (s *Service) recordEventLocked(record *taskRecord) {
	record.events = append(record.events, Event{
		Kind: eventKind(record.task.State),
		Task: cloneTask(record.task),
	})
	close(record.notify)
	record.notify = make(chan struct{})
	s.publishEvent(record)
}

func (s *Service) finishLocked(record *taskRecord, state State, result, errText string) bool {
	if terminalState(record.task.State) {
		return false
	}
	now := time.Now()
	record.task.State = state
	record.task.Result = result
	record.task.Error = errText
	record.task.FinishedAt = &now
	record.cancel = nil
	record.ctx = nil
	s.recordEventLocked(record)
	return true
}

func (s *Service) loop() {
	defer close(s.workerDone)
	for {
		record := s.nextTask()
		if record == nil {
			select {
			case <-s.wake:
				continue
			case <-s.ctx.Done():
				return
			}
		}
		s.runTask(record)
	}
}

func (s *Service) nextTask() *taskRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil
	}
	for len(s.queue) > 0 {
		record := s.queue[0]
		s.queue = s.queue[1:]
		if terminalState(record.task.State) {
			continue
		}
		return record
	}
	return nil
}

func (s *Service) runTask(record *taskRecord) {
	s.mu.Lock()
	if s.ctx.Err() != nil || record.task.State != StateQueued {
		s.mu.Unlock()
		return
	}
	now := time.Now()
	record.task.State = StateRunning
	record.task.StartedAt = &now
	runCtx, cancel := context.WithCancel(s.ctx)
	record.ctx = runCtx
	record.cancel = cancel
	chatID := record.task.ChatID
	prompt := record.task.Prompt
	task := cloneTask(record.task)
	dialogs := s.dialogs
	s.recordEventLocked(record)
	s.mu.Unlock()

	if dialogs != nil {
		dialogs.SetContext(chatID, task)
	}
	if err := s.runner.BeginCall(chatID); err != nil {
		cancel()
		s.failTask(record, err)
		return
	}
	result, err := s.runner.Complete(runCtx, []string{prompt})
	s.runner.EndCall(chatID)
	cancel()
	if err != nil {
		s.failTask(record, err)
		return
	}
	s.mu.Lock()
	s.finishLocked(record, StateCompleted, result, "")
	s.mu.Unlock()
}

func (s *Service) failTask(record *taskRecord, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if terminalState(record.task.State) {
		record.cancel = nil
		record.ctx = nil
		return
	}
	s.finishLocked(record, StateFailed, "", err.Error())
}

// Shutdown stops the worker, cancels outstanding tasks, and waits for the worker goroutine.
func (s *Service) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	now := time.Now()
	for _, record := range s.queue {
		if terminalState(record.task.State) {
			continue
		}
		record.task.State = StateCancelled
		record.task.Result = ""
		record.task.Error = "cancelled"
		record.task.FinishedAt = &now
		s.recordEventLocked(record)
	}
	s.queue = nil
	for _, record := range s.tasks {
		if record.task.State != StateRunning {
			continue
		}
		record.cancel = nil
		record.ctx = nil
		record.task.State = StateCancelled
		record.task.Result = ""
		record.task.Error = "cancelled"
		record.task.FinishedAt = &now
		s.recordEventLocked(record)
	}
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.signalWake()
	select {
	case <-s.workerDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type eventStream struct {
	event    Event
	index    int
	notify   <-chan struct{}
	terminal bool
}

func (s *Service) streamState(id string) (eventStream, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.tasks[id]
	if !ok || len(record.events) == 0 {
		return eventStream{}, false
	}
	index := len(record.events) - 1
	return eventStream{
		event:    record.events[index],
		index:    index,
		notify:   record.notify,
		terminal: terminalState(record.task.State),
	}, true
}

func (s *Service) eventsAfter(id string, after int) ([]Event, int, <-chan struct{}, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.tasks[id]
	if !ok {
		return nil, after, nil, true, false
	}
	start := after + 1
	if start < 0 {
		start = 0
	}
	if start > len(record.events) {
		start = len(record.events)
	}
	events := append([]Event(nil), record.events[start:]...)
	index := len(record.events) - 1
	return events, index, record.notify, terminalState(record.task.State), true
}

func newUUID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate task UUID: %w", err)
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16]), nil
}
