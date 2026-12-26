package worker

import (
	"errors"
	"time"
)

// State is the lifecycle state of an asynchronous task.
type State string

const (
	StateQueued    State = "queued"
	StateRunning   State = "running"
	StateCompleted State = "completed"
	StateFailed    State = "failed"
	StateCancelled State = "cancelled"
)

// Task is the JSON representation of one asynchronous OMP request.
type Task struct {
	ID         string     `json:"task_id"`
	ChatID     string     `json:"chat_id"`
	Prompt     string     `json:"prompt"`
	State      State      `json:"state"`
	Result     string     `json:"result"`
	Error      string     `json:"error"`
	CreatedAt  *time.Time `json:"created_at,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// Event is one SSE event emitted for a task.
type Event struct {
	Kind string
	Task Task
}

var (
	// ErrNotFound means the task ID is unknown.
	ErrNotFound = errors.New("task not found")
	// ErrConflict means the task is already terminal or not running.
	ErrConflict = errors.New("task conflict")
	// ErrInvalid means the request payload is invalid.
	ErrInvalid = errors.New("invalid task request")
	// ErrClosed means the worker is shutting down.
	ErrClosed = errors.New("worker is shutting down")
)

func terminalState(state State) bool {
	return state == StateCompleted || state == StateFailed || state == StateCancelled
}

func eventKind(state State) string {
	switch state {
	case StateCompleted:
		return "result"
	case StateFailed, StateCancelled:
		return "error"
	default:
		return "status"
	}
}

func copyTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func cloneTask(task Task) Task {
	task.CreatedAt = copyTime(task.CreatedAt)
	task.StartedAt = copyTime(task.StartedAt)
	task.FinishedAt = copyTime(task.FinishedAt)
	return task
}
