package realtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	maxMessageSize         = 4 << 20
	recentSpeechLimit      = 4000
	maxHiddenFollowUpChain = 3
	chatIDHeader           = "X-OpenWebUI-Chat-Id"
)

var echoPlaybackMargin = 5 * time.Second

// Steerer accepts advice for the active OMP run and reports whether it is busy.
type Steerer interface {
	Steer(ctx context.Context, text string) (bool, error)
	Active() bool
}

// CallController selects the persistent agent session for an Open WebUI realtime call.
type CallController interface {
	BeginCall(chatID string) error
	EndCall(chatID string)
}

// Shim proxies Open WebUI Realtime traffic to HF and owns steering policy.
type Shim struct {
	upstream *url.URL
	agent    Steerer
	logf     func(format string, args ...any)
}

// NewShim creates the Realtime policy proxy to the HF upstream URL.
func NewShim(agent Steerer, upstreamURL string) (*Shim, error) {
	parsed, err := url.Parse(upstreamURL)
	if err != nil {
		return nil, fmt.Errorf("invalid realtime upstream URL: %w", err)
	}
	if parsed.Scheme != "ws" && parsed.Scheme != "wss" {
		return nil, fmt.Errorf("realtime upstream URL must use ws or wss")
	}
	return &Shim{upstream: parsed, agent: agent, logf: log.Printf}, nil
}

// ServeHTTP upgrades one Open WebUI Realtime connection and proxies it to HF.
func (s *Shim) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	upstreamURL := *s.upstream
	if r.URL.RawQuery != "" {
		upstreamURL.RawQuery = r.URL.RawQuery
	}
	dialCtx, cancel := context.WithCancel(r.Context())
	defer cancel()
	upstream, _, err := websocket.Dial(dialCtx, upstreamURL.String(), &websocket.DialOptions{
		HTTPHeader: upstreamHeaders(r.Header),
	})
	if err != nil {
		s.logf("realtime: upstream dial failed: %v", err)
		http.Error(w, "voice upstream unavailable", http.StatusBadGateway)
		return
	}
	upstream.SetReadLimit(maxMessageSize)
	client, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		_ = upstream.Close(websocket.StatusInternalError, "client upgrade failed")
		return
	}
	client.SetReadLimit(maxMessageSize)
	chatID := strings.TrimSpace(r.Header.Get(chatIDHeader))
	defer s.trackCall(chatID)()
	session := newSession(s.agent, client, upstream)
	session.logf = s.logf
	session.run()
}

func (s *Shim) trackCall(chatID string) func() {
	calls, ok := s.agent.(CallController)
	if !ok {
		return func() {}
	}
	if chatID == "" {
		s.logf("realtime: chat_id header absent")
	}
	if err := calls.BeginCall(chatID); err != nil {
		s.logf("realtime: begin chat session failed: %v", err)
		return func() {}
	}
	if chatID == "" {
		s.logf("realtime: unkeyed chat session begin")
	} else {
		s.logf("realtime: chat session begin chat_id=%s", chatID)
	}
	return func() {
		calls.EndCall(chatID)
		if chatID == "" {
			s.logf("realtime: unkeyed chat session end")
		} else {
			s.logf("realtime: chat session end chat_id=%s", chatID)
		}
	}
}

func upstreamHeaders(source http.Header) http.Header {
	headers := make(http.Header)
	for _, key := range []string{"Authorization", "api-key"} {
		if value := source.Get(key); value != "" {
			headers.Set(key, value)
		}
	}
	return headers
}

type session struct {
	ctx      context.Context
	cancel   context.CancelFunc
	agent    Steerer
	client   *websocket.Conn
	upstream *websocket.Conn
	logf     func(format string, args ...any)

	clientWriteMu   sync.Mutex
	upstreamWriteMu sync.Mutex

	mu                  sync.Mutex
	activeResponses     map[string]struct{}
	awaitingResponse    bool
	hiddenItems         map[string]string
	hiddenFollowUpChain int
	interruptItems      map[string]struct{}
	pendingFollowUps    []string
	responseSpeech      map[string]string
	responsePlaybackEnd map[string]time.Time
	recentAssistant     string
	echoGuardUntil      time.Time
	counter             atomic.Uint64
}

func newSession(agent Steerer, client *websocket.Conn, upstream *websocket.Conn) *session {
	return &session{
		agent:               agent,
		client:              client,
		upstream:            upstream,
		activeResponses:     make(map[string]struct{}),
		hiddenItems:         make(map[string]string),
		interruptItems:      make(map[string]struct{}),
		responseSpeech:      make(map[string]string),
		responsePlaybackEnd: make(map[string]time.Time),
	}
}

func (s *session) run() {
	s.ctx, s.cancel = context.WithCancel(context.Background())
	defer s.cancel()
	done := make(chan struct{}, 2)
	go func() {
		defer func() { done <- struct{}{} }()
		s.clientLoop()
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		s.upstreamLoop()
	}()
	<-done
	s.cancel()
	_ = s.client.CloseNow()
	_ = s.upstream.CloseNow()
	<-done
}

func (s *session) clientLoop() {
	for {
		messageType, payload, err := s.client.Read(s.ctx)
		if err != nil {
			return
		}
		if messageType != websocket.MessageText {
			continue
		}
		s.handleClientEvent(payload)
	}
}

func (s *session) upstreamLoop() {
	for {
		messageType, payload, err := s.upstream.Read(s.ctx)
		if err != nil {
			return
		}
		if messageType != websocket.MessageText {
			continue
		}
		s.handleUpstreamEvent(payload)
	}
}

func (s *session) handleClientEvent(payload []byte) {
	eventType, ok := eventTypeOf(payload)
	if !ok {
		s.writeUpstreamRaw(payload)
		return
	}
	switch eventType {
	case "session.update":
		s.writeUpstreamRaw(sanitizeSessionUpdate(payload))
	case "response.create":
		s.handleResponseCreate(payload)
	default:
		s.writeUpstreamRaw(payload)
	}
}

func (s *session) handleResponseCreate(payload []byte) {
	var event struct {
		Response *struct {
			Metadata map[string]any `json:"metadata"`
		} `json:"response"`
	}
	if err := json.Unmarshal(payload, &event); err == nil && event.Response != nil {
		itemID, ok := event.Response.Metadata["input_item_id"].(string)
		if ok && s.consumeInterruptItem(itemID) {
			s.sendSyntheticEmptyResponse()
			return
		}
	}
	s.resetHiddenFollowUpChain()
	s.mu.Lock()
	s.awaitingResponse = true
	s.mu.Unlock()
	s.writeUpstreamRaw(payload)
}

func (s *session) consumeInterruptItem(itemID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, found := s.interruptItems[itemID]; !found {
		return false
	}
	delete(s.interruptItems, itemID)
	return true
}

func (s *session) handleUpstreamEvent(payload []byte) {
	eventType, ok := eventTypeOf(payload)
	if !ok {
		s.writeClientRaw(payload)
		return
	}
	if s.handleInputEvent(eventType, payload) || s.handleOutputEvent(eventType, payload) {
		return
	}
	s.writeClientRaw(payload)
}

func (s *session) handleInputEvent(eventType string, payload []byte) bool {
	switch eventType {
	case "input_audio_buffer.speech_started":
		s.handleSpeechStarted(payload)
	case "input_audio_buffer.speech_stopped":
		s.handleSpeechStopped(payload)
	case "conversation.item.input_audio_transcription.delta":
		s.handleTranscriptionDelta(payload)
	case "conversation.item.input_audio_transcription.completed":
		s.handleTranscriptionCompleted(payload)
	case "conversation.item.input_audio_transcription.failed":
		s.handleTranscriptionFailed(payload)
	default:
		return false
	}
	return true
}

func (s *session) handleOutputEvent(eventType string, payload []byte) bool {
	switch eventType {
	case "response.created":
		s.handleResponseCreated(payload)
	case "response.output_audio_transcript.delta":
		s.handleSpeechDelta(payload)
		s.writeClientRaw(payload)
	case "response.output_audio_transcript.done":
		s.handleSpeechDone(payload)
		s.writeClientRaw(payload)
	case "response.output_audio.delta":
		s.handleAudioDelta(payload)
		s.writeClientRaw(payload)
	case "response.done":
		s.handleResponseDone(payload)
	case "error":
		s.clearAwaitingResponse()
		s.writeClientRaw(payload)
	default:
		return false
	}
	return true
}

func (s *session) clearAwaitingResponse() {
	s.mu.Lock()
	s.awaitingResponse = false
	s.mu.Unlock()
}

type itemEvent struct {
	ItemID string `json:"item_id"`
}

type transcriptionEvent struct {
	ItemID     string `json:"item_id"`
	Transcript string `json:"transcript"`
}

type responseEvent struct {
	Response *struct {
		ID string `json:"id"`
	} `json:"response"`
}

func (s *session) handleSpeechStarted(payload []byte) {
	var event itemEvent
	if err := json.Unmarshal(payload, &event); err != nil || event.ItemID == "" {
		s.writeClientRaw(payload)
		return
	}
	now := time.Now()
	s.mu.Lock()
	inResponse := len(s.activeResponses) > 0 || s.awaitingResponse || now.Before(s.echoGuardUntil)
	if inResponse {
		s.hiddenItems[event.ItemID] = s.echoAssistantTextLocked(now)
	}
	s.mu.Unlock()
	if inResponse {
		return
	}
	s.writeClientRaw(payload)
}

func (s *session) handleSpeechStopped(payload []byte) {
	var event itemEvent
	if err := json.Unmarshal(payload, &event); err != nil || event.ItemID == "" {
		s.writeClientRaw(payload)
		return
	}
	if s.isHiddenItem(event.ItemID) {
		return
	}
	s.writeClientRaw(payload)
}

func (s *session) handleTranscriptionDelta(payload []byte) {
	var event itemEvent
	if err := json.Unmarshal(payload, &event); err == nil && event.ItemID != "" && s.isHiddenItem(event.ItemID) {
		return
	}
	s.writeClientRaw(payload)
}

func (s *session) handleTranscriptionCompleted(payload []byte) {
	var event transcriptionEvent
	if err := json.Unmarshal(payload, &event); err != nil || event.ItemID == "" {
		s.writeClientRaw(payload)
		return
	}
	capturedReference, hidden := s.takeHiddenItem(event.ItemID)
	text := strings.TrimSpace(event.Transcript)
	reference := s.echoReferenceForCompletion(capturedReference, time.Now())
	analysis := analyzeEcho(text, reference)
	if analysis.full {
		s.logf("realtime: dropped assistant echo item=%s chars=%d", event.ItemID, len(text))
		s.deleteUpstreamItem(event.ItemID)
		return
	}
	if analysis.mixed {
		s.handleMixedUtterance(event.ItemID, payload, hidden, analysis.remainder)
		return
	}
	if IsInterrupt(text) {
		s.resetHiddenFollowUpChain()
		s.handleInterrupt(event.ItemID, payload)
		return
	}
	if hidden {
		s.handleHiddenUtterance(event.ItemID, text)
		return
	}
	s.resetHiddenFollowUpChain()
	s.writeClientRaw(payload)
}

func (s *session) handleTranscriptionFailed(payload []byte) {
	var event itemEvent
	if err := json.Unmarshal(payload, &event); err != nil || event.ItemID == "" {
		s.writeClientRaw(payload)
		return
	}
	if _, hidden := s.takeHiddenItem(event.ItemID); hidden {
		s.deleteUpstreamItem(event.ItemID)
		return
	}
	s.writeClientRaw(payload)
}

func (s *session) handleInterrupt(itemID string, payload []byte) {
	s.resetHiddenFollowUpChain()
	pending := s.markInterrupt(itemID)
	s.writeClientRaw(payload)
	s.deleteUpstreamItem(itemID)
	for _, pendingID := range pending {
		s.deleteUpstreamItem(pendingID)
	}
}

func (s *session) handleHiddenUtterance(itemID string, text string) {
	if text == "" {
		s.deleteUpstreamItem(itemID)
		return
	}
	if s.agent.Active() {
		accepted, err := s.agent.Steer(s.ctx, text)
		if err != nil {
			s.logf("realtime: steer failed item=%s: %v", itemID, err)
		}
		if accepted {
			s.logf("realtime: steered active omp turn item=%s chars=%d", itemID, len(text))
			s.deleteUpstreamItem(itemID)
			return
		}
	}
	s.mu.Lock()
	if s.hiddenFollowUpChain >= maxHiddenFollowUpChain {
		s.mu.Unlock()
		s.logf("realtime: suppressed hidden follow-up after %d consecutive hidden turns item=%s", maxHiddenFollowUpChain, itemID)
		s.deleteUpstreamItem(itemID)
		return
	}
	s.pendingFollowUps = append(s.pendingFollowUps, itemID)
	s.hiddenFollowUpChain++
	s.mu.Unlock()
	s.logf("realtime: queued hidden follow-up item=%s chars=%d", itemID, len(text))
	s.maybeTriggerFollowUp()
}

func (s *session) handleMixedUtterance(itemID string, original []byte, hidden bool, remainder string) {
	clean := strings.TrimSpace(remainder)
	s.logf("realtime: stripped assistant echo from mixed utterance item=%s remainder_chars=%d", itemID, len(clean))
	if clean == "" {
		s.deleteUpstreamItem(itemID)
		return
	}
	if IsInterrupt(clean) {
		s.resetHiddenFollowUpChain()
		s.handleInterrupt(itemID, rewriteTranscriptPayload(original, clean))
		return
	}
	newItemID := fmt.Sprintf("item_voice_%d", s.counter.Add(1))
	s.replaceUpstreamItem(itemID, newItemID, clean)
	if hidden {
		s.handleHiddenUtterance(newItemID, clean)
		return
	}
	s.resetHiddenFollowUpChain()
	s.writeClientRaw(rewriteTranscriptPayload(original, clean))
}

func (s *session) replaceUpstreamItem(oldItemID string, newItemID string, text string) {
	s.deleteUpstreamItem(oldItemID)
	s.writeUpstreamJSON(map[string]any{
		"type": "conversation.item.create",
		"item": map[string]any{
			"id":   newItemID,
			"type": "message",
			"role": "user",
			"content": []any{
				map[string]any{"type": "input_text", "text": text},
			},
		},
	})
}

func rewriteTranscriptPayload(payload []byte, transcript string) []byte {
	var event map[string]any
	if err := json.Unmarshal(payload, &event); err != nil {
		return payload
	}
	event["transcript"] = transcript
	encoded, err := json.Marshal(event)
	if err != nil {
		return payload
	}
	return encoded
}

func (s *session) resetHiddenFollowUpChain() {
	s.mu.Lock()
	s.hiddenFollowUpChain = 0
	s.mu.Unlock()
}

type speechEvent struct {
	ResponseID string `json:"response_id"`
	Delta      string `json:"delta"`
	Transcript string `json:"transcript"`
}

func (s *session) handleSpeechDelta(payload []byte) {
	var event speechEvent
	if err := json.Unmarshal(payload, &event); err != nil || event.ResponseID == "" || event.Delta == "" {
		return
	}
	s.mu.Lock()
	s.responseSpeech[event.ResponseID] += event.Delta
	s.mu.Unlock()
}

func (s *session) handleSpeechDone(payload []byte) {
	var event speechEvent
	if err := json.Unmarshal(payload, &event); err != nil || event.ResponseID == "" || event.Transcript == "" {
		return
	}
	s.mu.Lock()
	current := s.responseSpeech[event.ResponseID]
	currentPhrase := normalizePhrase(current)
	transcriptPhrase := normalizePhrase(event.Transcript)
	switch {
	case transcriptPhrase == "":
	case currentPhrase == "":
		s.responseSpeech[event.ResponseID] = event.Transcript
	case strings.Contains(" "+currentPhrase+" ", " "+transcriptPhrase+" "):
	case strings.Contains(" "+transcriptPhrase+" ", " "+currentPhrase+" "):
		s.responseSpeech[event.ResponseID] = event.Transcript
	default:
		s.responseSpeech[event.ResponseID] = strings.TrimSpace(current) + " " + event.Transcript
	}
	s.mu.Unlock()
}

func (s *session) handleAudioDelta(payload []byte) {
	var event speechEvent
	if err := json.Unmarshal(payload, &event); err != nil || event.ResponseID == "" || event.Delta == "" {
		return
	}
	duration := time.Duration(float64(base64.StdEncoding.DecodedLen(len(event.Delta))) / 48000 * float64(time.Second))
	now := time.Now()
	s.mu.Lock()
	base := now
	if previous, ok := s.responsePlaybackEnd[event.ResponseID]; ok && previous.After(now) {
		base = previous
	}
	s.responsePlaybackEnd[event.ResponseID] = base.Add(duration)
	s.mu.Unlock()
}

func (s *session) handleResponseCreated(payload []byte) {
	var event responseEvent
	responseID := ""
	if err := json.Unmarshal(payload, &event); err == nil && event.Response != nil {
		responseID = event.Response.ID
	}
	s.mu.Lock()
	s.awaitingResponse = false
	if responseID != "" {
		s.activeResponses[responseID] = struct{}{}
		if _, exists := s.responseSpeech[responseID]; !exists {
			s.responseSpeech[responseID] = ""
		}
	}
	s.mu.Unlock()
	s.writeClientRaw(payload)
}

func (s *session) handleResponseDone(payload []byte) {
	var event responseEvent
	responseID := ""
	if err := json.Unmarshal(payload, &event); err == nil && event.Response != nil {
		responseID = event.Response.ID
	}
	s.mu.Lock()
	if responseID != "" {
		delete(s.activeResponses, responseID)
		s.finishResponseSpeechLocked(responseID)
	}
	s.mu.Unlock()
	s.writeClientRaw(payload)
	s.maybeTriggerFollowUp()
}

func (s *session) finishResponseSpeechLocked(responseID string) {
	speech := strings.TrimSpace(s.responseSpeech[responseID])
	if speech != "" {
		s.recentAssistant = speech
		if len(s.recentAssistant) > recentSpeechLimit {
			s.recentAssistant = s.recentAssistant[len(s.recentAssistant)-recentSpeechLimit:]
		}
	}
	now := time.Now()
	if end, ok := s.responsePlaybackEnd[responseID]; ok {
		remaining := end.Sub(now)
		if remaining < 0 {
			remaining = 0
		}
		s.echoGuardUntil = now.Add(remaining + echoPlaybackMargin)
	}
	delete(s.responseSpeech, responseID)
	delete(s.responsePlaybackEnd, responseID)
}

func (s *session) echoReferenceForCompletion(captured string, now time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current := s.echoAssistantTextLocked(now); current != "" {
		return current
	}
	if captured == "" {
		return ""
	}
	recent := strings.TrimSpace(s.recentAssistant)
	if recent != "" && strings.Contains(" "+normalizePhrase(recent)+" ", " "+normalizePhrase(captured)+" ") {
		return recent
	}
	return captured
}

func (s *session) echoAssistantText(now time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.echoAssistantTextLocked(now)
}

func (s *session) echoAssistantTextLocked(now time.Time) string {
	speech := s.activeAudioSpeechLocked(now)
	if now.Before(s.echoGuardUntil) {
		recent := strings.TrimSpace(s.recentAssistant)
		if recent != "" {
			if speech == "" {
				return recent
			}
			return speech + " " + recent
		}
	}
	return speech
}

func (s *session) activeAudioSpeechLocked(now time.Time) string {
	for responseID := range s.activeResponses {
		end, ok := s.responsePlaybackEnd[responseID]
		if !ok {
			continue
		}
		if now.Before(end.Add(echoPlaybackMargin)) {
			return strings.TrimSpace(s.responseSpeech[responseID])
		}
	}
	return ""
}

func (s *session) maybeTriggerFollowUp() {
	s.mu.Lock()
	if len(s.pendingFollowUps) == 0 || len(s.activeResponses) > 0 || s.awaitingResponse {
		s.mu.Unlock()
		return
	}
	count := len(s.pendingFollowUps)
	s.pendingFollowUps = nil
	s.awaitingResponse = true
	s.mu.Unlock()
	s.logf("realtime: starting follow-up response for %d hidden utterance(s)", count)
	s.writeUpstreamJSON(map[string]any{"type": "response.create"})
}

func (s *session) markInterrupt(itemID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.interruptItems[itemID] = struct{}{}
	pending := s.pendingFollowUps
	s.pendingFollowUps = nil
	return pending
}

func (s *session) takeHiddenItem(itemID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reference, found := s.hiddenItems[itemID]
	if !found {
		return "", false
	}
	delete(s.hiddenItems, itemID)
	return reference, true
}

func (s *session) isHiddenItem(itemID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, found := s.hiddenItems[itemID]
	return found
}

func (s *session) sendSyntheticEmptyResponse() {
	sequence := s.counter.Add(1)
	responseID := fmt.Sprintf("resp_synth_%d", sequence)
	eventID := fmt.Sprintf("evt_synth_%d", sequence)
	created := map[string]any{
		"type":     "response.created",
		"event_id": eventID + "_created",
		"response": map[string]any{
			"id": responseID, "object": "realtime.response", "status": "in_progress", "output": []any{},
		},
	}
	done := map[string]any{
		"type":     "response.done",
		"event_id": eventID + "_done",
		"response": map[string]any{
			"id": responseID, "object": "realtime.response", "status": "completed", "output": []any{},
		},
	}
	s.writeClientJSON(created)
	s.writeClientJSON(done)
}

func (s *session) deleteUpstreamItem(itemID string) {
	s.writeUpstreamJSON(map[string]any{"type": "conversation.item.delete", "item_id": itemID})
}

func (s *session) writeClientRaw(payload []byte) {
	s.clientWriteMu.Lock()
	defer s.clientWriteMu.Unlock()
	if err := s.client.Write(s.ctx, websocket.MessageText, payload); err != nil {
		s.cancel()
	}
}

func (s *session) writeClientJSON(payload any) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return
	}
	s.writeClientRaw(encoded)
}

func (s *session) writeUpstreamRaw(payload []byte) {
	s.upstreamWriteMu.Lock()
	defer s.upstreamWriteMu.Unlock()
	if err := s.upstream.Write(s.ctx, websocket.MessageText, payload); err != nil {
		s.cancel()
	}
}

func (s *session) writeUpstreamJSON(payload any) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return
	}
	s.writeUpstreamRaw(encoded)
}

func eventTypeOf(payload []byte) (string, bool) {
	var header struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(payload, &header); err != nil || header.Type == "" {
		return "", false
	}
	return header.Type, true
}

func sanitizeSessionUpdate(payload []byte) []byte {
	var event map[string]any
	if err := json.Unmarshal(payload, &event); err != nil {
		return payload
	}
	session, ok := event["session"].(map[string]any)
	if !ok {
		return payload
	}
	audio, ok := session["audio"].(map[string]any)
	if !ok {
		return payload
	}
	input, ok := audio["input"].(map[string]any)
	if !ok {
		return payload
	}
	turnDetection, ok := input["turn_detection"].(map[string]any)
	if !ok {
		return payload
	}
	turnDetection["create_response"] = false
	turnDetection["interrupt_response"] = false
	encoded, err := json.Marshal(event)
	if err != nil {
		return payload
	}
	return encoded
}
