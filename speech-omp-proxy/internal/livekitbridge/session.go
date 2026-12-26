package livekitbridge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/livekit/media-sdk"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	lksdk "github.com/livekit/server-sdk-go/v2"
	lkmedia "github.com/livekit/server-sdk-go/v2/pkg/media"
	"github.com/pion/webrtc/v4"
)

type session struct {
	cfg    Config
	client *websocket.Conn
	chatID string
	logf   func(format string, args ...any)

	ctx    context.Context
	cancel context.CancelFunc

	writeMu sync.Mutex
	mu      sync.Mutex

	room        *lksdk.Room
	micTrack    *lkmedia.PCMLocalTrack
	remoteTrack *lkmedia.PCMRemoteTrack
	audioReady  chan struct{}
	audioOnce   sync.Once

	counter          int
	userItem         string
	userSpeechActive bool
	pendingAssistant []string
	active           *responseState
	ignoreUntilQuiet bool
	quietSince       time.Time
	closed           bool
}

func newSession(cfg Config, client *websocket.Conn, chatID string) *session {
	ctx, cancel := context.WithCancel(context.Background())
	return &session{
		cfg:        cfg,
		client:     client,
		chatID:     chatID,
		logf:       cfg.Logf,
		ctx:        ctx,
		cancel:     cancel,
		audioReady: make(chan struct{}),
	}
}

func (s *session) run() {
	defer s.cleanup()
	if err := s.writeEvent(map[string]any{
		"type": "session.created",
		"session": map[string]any{
			"id":     "sess_" + s.chatID,
			"object": "realtime.session",
			"model":  "omp",
		},
	}); err != nil {
		s.logf("livekit-bridge: session.created failed: %v", err)
		return
	}
	if err := s.waitForSessionUpdate(); err != nil {
		s.logf("livekit-bridge: session.update failed: %v", err)
		return
	}
	if err := s.connectRoom(); err != nil {
		s.logf("livekit-bridge: room connect failed chat_id=%s: %v", s.chatID, err)
		return
	}
	s.waitForAgentAudio()
	if err := s.writeEvent(map[string]any{
		"type": "session.updated",
		"session": map[string]any{
			"id":     "sess_" + s.chatID,
			"object": "realtime.session",
			"model":  "omp",
		},
	}); err != nil {
		s.logf("livekit-bridge: session.updated failed: %v", err)
		return
	}
	s.logf("livekit-bridge: connected chat_id=%s room=%s", s.chatID, s.chatID)
	s.readLoop()
}

func (s *session) waitForSessionUpdate() error {
	for {
		msgType, data, err := s.client.Read(s.ctx)
		if err != nil {
			return err
		}
		if msgType != websocket.MessageText {
			continue
		}
		var event clientEvent
		if err := json.Unmarshal(data, &event); err != nil {
			return fmt.Errorf("decode client event: %w", err)
		}
		if event.Type == "session.update" {
			return nil
		}
	}
}

func (s *session) connectRoom() error {
	callback := &lksdk.RoomCallback{
		ParticipantCallback: lksdk.ParticipantCallback{
			OnTrackSubscribed:   s.onTrackSubscribed,
			OnTrackUnsubscribed: s.onTrackUnsubscribed,
			OnDataPacket:        s.onDataPacket,
		},
		OnDisconnectedWithReason: func(reason lksdk.DisconnectionReason) {
			s.logf("livekit-bridge: room disconnected chat_id=%s reason=%s", s.chatID, reason)
			s.cancel()
		},
	}
	room, err := lksdk.ConnectToRoom(s.cfg.LiveKitURL, lksdk.ConnectInfo{
		APIKey:              s.cfg.APIKey,
		APISecret:           s.cfg.APISecret,
		RoomName:            s.chatID,
		ParticipantIdentity: "openwebui-" + s.chatID,
		ParticipantName:     "Open WebUI bridge",
	}, callback)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.room = room
	s.mu.Unlock()

	track, err := lkmedia.NewPCMLocalTrack(pcmSampleRate, pcmChannels, logger.GetLogger())
	if err != nil {
		return err
	}
	if _, err := room.LocalParticipant.PublishTrack(track, &lksdk.TrackPublicationOptions{
		Name:   "openwebui-mic",
		Source: livekit.TrackSource_MICROPHONE,
	}); err != nil {
		track.Close()
		return err
	}
	s.mu.Lock()
	s.micTrack = track
	s.mu.Unlock()
	return nil
}

func (s *session) waitForAgentAudio() {
	select {
	case <-s.audioReady:
	case <-time.After(10 * time.Second):
		s.logf("livekit-bridge: agent audio track not subscribed yet chat_id=%s", s.chatID)
	case <-s.ctx.Done():
	}
}

func (s *session) onTrackSubscribed(track *webrtc.TrackRemote, _ *lksdk.RemoteTrackPublication, _ *lksdk.RemoteParticipant) {
	if track.Codec().MimeType != webrtc.MimeTypeOpus {
		s.logf("livekit-bridge: ignoring non-opus track %s", track.Codec().MimeType)
		return
	}
	writer := &agentAudioWriter{session: s}
	pcmTrack, err := lkmedia.NewPCMRemoteTrack(
		track,
		writer,
		lkmedia.WithTargetSampleRate(pcmSampleRate),
		lkmedia.WithTargetChannels(pcmChannels),
	)
	if err != nil {
		s.logf("livekit-bridge: remote audio setup failed: %v", err)
		return
	}
	s.mu.Lock()
	if s.remoteTrack != nil {
		s.mu.Unlock()
		pcmTrack.Close()
		return
	}
	s.remoteTrack = pcmTrack
	s.mu.Unlock()
	s.audioOnce.Do(func() { close(s.audioReady) })
}

func (s *session) onTrackUnsubscribed(track *webrtc.TrackRemote, _ *lksdk.RemoteTrackPublication, _ *lksdk.RemoteParticipant) {
	s.mu.Lock()
	remote := s.remoteTrack
	s.remoteTrack = nil
	s.mu.Unlock()
	if remote != nil {
		remote.Close()
	}
}

func (s *session) onDataPacket(data lksdk.DataPacket, _ lksdk.DataReceiveParams) {
	packet, ok := data.(*lksdk.UserDataPacket)
	if !ok {
		return
	}
	if packet.Topic != "" && packet.Topic != voiceTopic {
		return
	}
	var event agentEvent
	if err := json.Unmarshal(packet.Payload, &event); err != nil {
		s.logf("livekit-bridge: invalid agent event: %v", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch event.Type {
	case "user_speaking":
		s.handleUserSpeakingLocked(event.Speaking, time.Now())
	case "user_transcript":
		s.handleUserTranscriptLocked(event.Text)
	case "assistant_text":
		s.handleAssistantTextLocked(event.Text)
	case "agent_speaking":
		s.handleAgentSpeakingLocked(event.Speaking, time.Now())
	}
}

func (s *session) handleUserSpeakingLocked(speaking bool, now time.Time) {
	if speaking {
		if s.userSpeechActive {
			return
		}
		if s.userItem == "" {
			s.userItem = s.nextIDLocked("item_user")
		}
		s.userSpeechActive = true
		s.sendEventLocked(map[string]any{
			"type":    "input_audio_buffer.speech_started",
			"item_id": s.userItem,
		})
		return
	}
	if !s.userSpeechActive {
		return
	}
	s.userSpeechActive = false
	if s.userItem != "" {
		s.sendEventLocked(map[string]any{
			"type":    "input_audio_buffer.speech_stopped",
			"item_id": s.userItem,
		})
	}
}

func (s *session) handleUserTranscriptLocked(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if s.userItem == "" {
		s.userItem = s.nextIDLocked("item_user")
	}
	if s.userSpeechActive {
		s.userSpeechActive = false
		s.sendEventLocked(map[string]any{
			"type":    "input_audio_buffer.speech_stopped",
			"item_id": s.userItem,
		})
	}
	s.sendEventLocked(map[string]any{
		"type":          "conversation.item.input_audio_transcription.completed",
		"item_id":       s.userItem,
		"content_index": 0,
		"transcript":    text,
	})
	s.userItem = ""
}

func (s *session) handleAssistantTextLocked(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if s.active != nil && s.active.transcript == "" && !s.active.transcriptDeltaSent {
		s.active.transcript = text
		s.sendTranscriptDeltaLocked(s.active, text)
		return
	}
	s.pendingAssistant = append(s.pendingAssistant, text)
}

func (s *session) handleAgentSpeakingLocked(speaking bool, now time.Time) {
	if speaking {
		if s.active == nil {
			s.startResponseLocked(now)
		}
		return
	}
	if s.active != nil {
		s.finishResponseLocked("completed")
	}
}

func (s *session) handleAudioSample(sample media.PCM16Sample) error {
	now := time.Now()
	sound := isAudible(sample)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.shouldIgnoreAudioLocked(sound, now) {
		return nil
	}
	if done, err := s.advanceResponseLocked(sound, now); done || s.active == nil {
		return err
	}
	if sound {
		s.active.lastSound = now
	}
	return s.sendEventLocked(map[string]any{
		"type":          "response.output_audio.delta",
		"response_id":   s.active.id,
		"item_id":       s.active.itemID,
		"output_index":  0,
		"content_index": 0,
		"delta":         base64.StdEncoding.EncodeToString(encodePCM16(sample)),
	})
}

func (s *session) shouldIgnoreAudioLocked(sound bool, now time.Time) bool {
	if !s.ignoreUntilQuiet {
		return false
	}
	if sound {
		s.quietSince = time.Time{}
		return true
	}
	if s.quietSince.IsZero() {
		s.quietSince = now
		return true
	}
	if now.Sub(s.quietSince) >= 300*time.Millisecond {
		s.ignoreUntilQuiet = false
		s.quietSince = time.Time{}
	}
	return true
}

func (s *session) advanceResponseLocked(sound bool, now time.Time) (bool, error) {
	if s.active == nil {
		if !sound {
			return true, nil
		}
		s.startResponseLocked(now)
		return false, nil
	}
	if !sound && now.Sub(s.active.lastSound) >= s.cfg.ResponseSilence {
		return true, s.finishResponseLocked("completed")
	}
	return false, nil
}

func (s *session) startResponseLocked(now time.Time) {
	id := s.nextIDLocked("resp")
	itemID := s.nextIDLocked("item_assistant")
	s.active = &responseState{id: id, itemID: itemID, lastSound: now}
	s.sendEventLocked(map[string]any{
		"type": "response.created",
		"response": map[string]any{
			"id":       id,
			"object":   "realtime.response",
			"status":   "in_progress",
			"metadata": map[string]any{},
		},
	})
	if len(s.pendingAssistant) == 0 {
		return
	}
	text := s.pendingAssistant[0]
	s.pendingAssistant = s.pendingAssistant[1:]
	s.active.transcript = text
	s.sendTranscriptDeltaLocked(s.active, text)
}

func (s *session) sendTranscriptDeltaLocked(state *responseState, text string) {
	state.transcriptDeltaSent = true
	s.sendEventLocked(map[string]any{
		"type":          "response.output_audio_transcript.delta",
		"response_id":   state.id,
		"item_id":       state.itemID,
		"output_index":  0,
		"content_index": 0,
		"delta":         text,
	})
}

func (s *session) finishResponseLocked(status string) error {
	if s.active == nil {
		return nil
	}
	state := s.active
	if state.transcript != "" && !state.transcriptDone {
		state.transcriptDone = true
		s.sendEventLocked(map[string]any{
			"type":          "response.output_audio_transcript.done",
			"response_id":   state.id,
			"item_id":       state.itemID,
			"output_index":  0,
			"content_index": 0,
			"transcript":    state.transcript,
		})
	}
	s.active = nil
	return s.sendEventLocked(map[string]any{
		"type": "response.done",
		"response": map[string]any{
			"id":     state.id,
			"status": status,
		},
	})
}

func (s *session) handleResponseCreate() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil {
		return nil
	}
	id := s.nextIDLocked("resp")
	if err := s.sendEventLocked(map[string]any{
		"type": "response.created",
		"response": map[string]any{
			"id":       id,
			"object":   "realtime.response",
			"status":   "in_progress",
			"metadata": map[string]any{},
		},
	}); err != nil {
		return err
	}
	return s.sendEventLocked(map[string]any{
		"type": "response.done",
		"response": map[string]any{
			"id":     id,
			"status": "completed",
		},
	})
}

func (s *session) handleResponseCancel(responseID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil || s.active.id != responseID {
		return
	}
	if s.active.transcript != "" && !s.active.transcriptDone {
		s.active.transcriptDone = true
		s.sendEventLocked(map[string]any{
			"type":          "response.output_audio_transcript.done",
			"response_id":   s.active.id,
			"item_id":       s.active.itemID,
			"output_index":  0,
			"content_index": 0,
			"transcript":    s.active.transcript,
		})
	}
	id := s.active.id
	s.active = nil
	s.ignoreUntilQuiet = true
	s.quietSince = time.Now()
	s.sendEventLocked(map[string]any{
		"type": "response.done",
		"response": map[string]any{
			"id":     id,
			"status": "cancelled",
		},
	})
}

func (s *session) readLoop() {
	for {
		msgType, data, err := s.client.Read(s.ctx)
		if err != nil {
			return
		}
		if msgType != websocket.MessageText {
			continue
		}
		var event clientEvent
		if err := json.Unmarshal(data, &event); err != nil {
			s.logf("livekit-bridge: decode client event failed: %v", err)
			continue
		}
		switch event.Type {
		case "input_audio_buffer.append":
			if err := s.handleInputAudio(event.Audio); err != nil {
				s.logf("livekit-bridge: input audio failed: %v", err)
			}
		case "response.create":
			if err := s.handleResponseCreate(); err != nil {
				s.logf("livekit-bridge: response.create failed: %v", err)
			}
		case "response.cancel":
			s.handleResponseCancel(event.ResponseID)
		}
	}
}

func (s *session) handleInputAudio(encoded string) error {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return fmt.Errorf("decode audio: %w", err)
	}
	samples, err := decodePCM16(raw)
	if err != nil {
		return err
	}
	s.mu.Lock()
	track := s.micTrack
	s.mu.Unlock()
	if track == nil {
		return nil
	}
	return track.WriteSample(samples)
}

func (s *session) writeEvent(event map[string]any) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	return s.client.Write(ctx, websocket.MessageText, data)
}

func (s *session) sendEventLocked(event map[string]any) error {
	if err := s.writeEvent(event); err != nil {
		s.logf("livekit-bridge: event %v failed: %v", event["type"], err)
		return err
	}
	return nil
}

func (s *session) nextIDLocked(prefix string) string {
	s.counter++
	return fmt.Sprintf("%s_%d", prefix, s.counter)
}

func (s *session) cleanup() {
	s.cancel()
	s.mu.Lock()
	s.closed = true
	remote := s.remoteTrack
	s.remoteTrack = nil
	mic := s.micTrack
	s.micTrack = nil
	room := s.room
	s.room = nil
	s.mu.Unlock()
	if remote != nil {
		remote.Close()
	}
	if mic != nil {
		mic.ClearQueue()
		mic.Close()
	}
	if room != nil {
		room.Disconnect()
	}
	_ = s.client.Close(websocket.StatusNormalClosure, "bridge closed")
}

type agentAudioWriter struct {
	session *session
}

func (w *agentAudioWriter) WriteSample(sample media.PCM16Sample) error {
	return w.session.handleAudioSample(sample)
}

func (w *agentAudioWriter) Close() error {
	return nil
}
