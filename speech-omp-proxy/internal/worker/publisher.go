package worker

import (
	"context"
	"encoding/json"
	"log"

	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"

	"speech-omp-proxy/internal/omprpc"
)

// TaskEventTopic is the LiveKit data topic the worker publishes task lifecycle
// events on; the voice agent subscribes to it to learn about finished tasks and
// turns that need a user decision.
const TaskEventTopic = "omp.task"

// EventPublisher forwards task lifecycle events to the live room so the voice
// agent can react without polling.
type EventPublisher interface {
	Publish(chatID string, event Event)
	PublishDialog(chatID string, dialog omprpc.UIDialog, task Task)
}

// LiveKitPublisher publishes task events to a room over the LiveKit room data
// channel using the server room service, without joining the room as a
// participant.
type LiveKitPublisher struct {
	client *lksdk.RoomServiceClient
}

// NewLiveKitPublisher builds a publisher for the given LiveKit credentials.
func NewLiveKitPublisher(url, apiKey, secret string) *LiveKitPublisher {
	return &LiveKitPublisher{client: lksdk.NewRoomServiceClient(url, apiKey, secret)}
}

// Publish sends one task event to the room named by chatID on TaskEventTopic.
func (p *LiveKitPublisher) Publish(chatID string, event Event) {
	p.send(chatID, map[string]any{"type": "task_event", "kind": event.Kind, "task": event.Task})
}

// PublishDialog sends an interactive OMP dialog that needs a user answer.
func (p *LiveKitPublisher) PublishDialog(chatID string, dialog omprpc.UIDialog, task Task) {
	p.send(chatID, map[string]any{
		"type":   "task_event",
		"kind":   "needs_input",
		"task":   task,
		"dialog": dialog,
	})
}

func (p *LiveKitPublisher) send(chatID string, payload map[string]any) {
	if chatID == "" {
		return
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	topic := TaskEventTopic
	log.Printf("voice-omp-worker: publishing chat=%s topic=%s bytes=%d", chatID, topic, len(data))
	_, err = p.client.SendData(context.Background(), &livekit.SendDataRequest{
		Room:  chatID,
		Data:  data,
		Kind:  livekit.DataPacket_RELIABLE,
		Topic: &topic,
	})
	if err != nil {
		log.Printf("voice-omp-worker: publish chat=%s: %v", chatID, err)
	}
}
