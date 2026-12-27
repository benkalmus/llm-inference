package worker

import (
	"sync"
	"time"

	"speech-omp-proxy/internal/omprpc"
)

// DialogCoordinator bridges interactive OMP dialogs to the live room. When OMP
// raises a non-passive dialog mid-turn, Handle publishes it as a needs_input
// event and blocks until the user's answer arrives through Answer.
type DialogCoordinator struct {
	mu        sync.Mutex
	publisher EventPublisher
	chatID    string
	task      Task
	pending   map[string]chan omprpc.UIDialogResponse
}

// NewDialogCoordinator builds a coordinator that publishes through publisher.
func NewDialogCoordinator(publisher EventPublisher) *DialogCoordinator {
	return &DialogCoordinator{publisher: publisher, pending: make(map[string]chan omprpc.UIDialogResponse)}
}

// SetContext records the chat and task a dialog belongs to. The service calls
// this before running each task so published dialogs carry the right room.
func (c *DialogCoordinator) SetContext(chatID string, task Task) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.chatID = chatID
	c.task = task
}

// Handle is the omprpc DialogHandler: publish the dialog, then wait for the
// user's answer. It blocks the OMP frame reader until answered or timed out.
func (c *DialogCoordinator) Handle(dialog *omprpc.UIDialog) (omprpc.UIDialogResponse, error) {
	c.mu.Lock()
	chatID := c.chatID
	task := c.task
	if c.publisher != nil {
		c.publisher.PublishDialog(chatID, *dialog, task)
	}
	answer := make(chan omprpc.UIDialogResponse, 1)
	c.pending[dialog.ID] = answer
	c.mu.Unlock()

	select {
	case resp := <-answer:
		return resp, nil
	case <-time.After(5 * time.Minute):
		c.mu.Lock()
		delete(c.pending, dialog.ID)
		c.mu.Unlock()
		return omprpc.UIDialogResponse{Cancelled: true}, nil
	}
}

// Answer delivers the user's response to a pending dialog. It reports whether
// the request ID was still pending.
func (c *DialogCoordinator) Answer(requestID string, resp omprpc.UIDialogResponse) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch, ok := c.pending[requestID]
	if !ok {
		return false
	}
	delete(c.pending, requestID)
	ch <- resp
	return true
}

// Pending lists the dialogs currently awaiting an answer.
func (c *DialogCoordinator) Pending() []omprpc.UIDialog {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]omprpc.UIDialog, 0, len(c.pending))
	for id := range c.pending {
		out = append(out, omprpc.UIDialog{ID: id})
	}
	return out
}
