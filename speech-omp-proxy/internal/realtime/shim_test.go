package realtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type fakeSteerer struct {
	mu     sync.Mutex
	active bool
	steers []string
	begins []string
	ends   []string
	signal chan string
}

func newFakeSteerer(active bool) *fakeSteerer {
	return &fakeSteerer{active: active, signal: make(chan string, 16)}
}

func (f *fakeSteerer) Steer(_ context.Context, text string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.active {
		return false, nil
	}
	f.steers = append(f.steers, text)
	select {
	case f.signal <- text:
	default:
	}
	return true, nil
}

func (f *fakeSteerer) Active() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.active
}

func (f *fakeSteerer) waitSteer(t *testing.T, timeout time.Duration) string {
	t.Helper()
	select {
	case text := <-f.signal:
		return text
	case <-time.After(timeout):
		t.Fatal("timed out waiting for steer call")
		return ""
	}
}

func (f *fakeSteerer) steerCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.steers)
}

func (f *fakeSteerer) BeginCall(chatID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.begins = append(f.begins, chatID)
	return nil
}

func (f *fakeSteerer) EndCall(chatID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ends = append(f.ends, chatID)
}

func (f *fakeSteerer) recordedBegins() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.begins...)
}

func (f *fakeSteerer) recordedEnds() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ends...)
}

type wsFrame struct {
	data []byte
	err  error
}

func readFrames(ctx context.Context, conn *websocket.Conn) <-chan wsFrame {
	frames := make(chan wsFrame, 128)
	go func() {
		defer close(frames)
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				frames <- wsFrame{err: err}
				return
			}
			frames <- wsFrame{data: append([]byte(nil), data...)}
		}
	}()
	return frames
}

type shimHarness struct {
	t              *testing.T
	agent          *fakeSteerer
	client         *websocket.Conn
	upstream       *websocket.Conn
	clientFrames   <-chan wsFrame
	upstreamFrames <-chan wsFrame
}

func newShimHarness(t *testing.T, agent *fakeSteerer) *shimHarness {
	t.Helper()
	return newShimHarnessWithHeaders(t, agent, nil)
}

func newShimHarnessWithHeaders(t *testing.T, agent *fakeSteerer, headers http.Header) *shimHarness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	upstreamConn := make(chan *websocket.Conn, 1)
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			upstreamConn <- nil
			return
		}
		conn.SetReadLimit(maxMessageSize)
		upstreamConn <- conn
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	upstreamURL := "ws" + strings.TrimPrefix(upstreamServer.URL, "http") + "/v1/realtime"
	shim, err := NewShim(agent, upstreamURL)
	if err != nil {
		t.Fatalf("NewShim() error = %v", err)
	}
	shim.logf = func(string, ...any) {}
	shimServer := httptest.NewServer(shim)
	clientURL := "ws" + strings.TrimPrefix(shimServer.URL, "http") + "/v1/realtime?model=omp"
	dialCtx, cancelDial := context.WithTimeout(ctx, 5*time.Second)
	var dialOptions *websocket.DialOptions
	if len(headers) > 0 {
		dialOptions = &websocket.DialOptions{HTTPHeader: headers}
	}
	client, _, err := websocket.Dial(dialCtx, clientURL, dialOptions)
	cancelDial()
	if err != nil {
		close(release)
		shimServer.Close()
		upstreamServer.Close()
		t.Fatalf("dial shim: %v", err)
	}
	client.SetReadLimit(maxMessageSize)
	var upstream *websocket.Conn
	select {
	case upstream = <-upstreamConn:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream connection")
	}
	if upstream == nil {
		t.Fatal("upstream websocket accept failed")
	}
	harness := &shimHarness{
		t:              t,
		agent:          agent,
		client:         client,
		upstream:       upstream,
		clientFrames:   readFrames(ctx, client),
		upstreamFrames: readFrames(ctx, upstream),
	}
	t.Cleanup(func() {
		cancel()
		_ = client.CloseNow()
		_ = upstream.CloseNow()
		close(release)
		shimServer.Close()
		upstreamServer.Close()
	})
	return harness
}

func TestShimForwardsChatIDToCallController(t *testing.T) {
	agent := newFakeSteerer(false)
	h := newShimHarnessWithHeaders(t, agent, http.Header{chatIDHeader: []string{"chat-resume-1"}})

	deadline := time.Now().Add(time.Second)
	for len(agent.recordedBegins()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if begins := agent.recordedBegins(); len(begins) != 1 || begins[0] != "chat-resume-1" {
		t.Fatalf("BeginCall() calls = %v, want [chat-resume-1]", begins)
	}
	if err := h.client.Close(websocket.StatusNormalClosure, "done"); err != nil {
		t.Fatalf("client Close() error = %v", err)
	}
	deadline = time.Now().Add(time.Second)
	for len(agent.recordedEnds()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if ends := agent.recordedEnds(); len(ends) != 1 || ends[0] != "chat-resume-1" {
		t.Fatalf("EndCall() calls = %v, want [chat-resume-1]", ends)
	}
}

func TestShimTracksUnkeyedCall(t *testing.T) {
	agent := newFakeSteerer(false)
	h := newShimHarness(t, agent)

	deadline := time.Now().Add(time.Second)
	for len(agent.recordedBegins()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if begins := agent.recordedBegins(); len(begins) != 1 || begins[0] != "" {
		t.Fatalf("BeginCall() calls = %v, want [\"\"]", begins)
	}
	if err := h.client.Close(websocket.StatusNormalClosure, "done"); err != nil {
		t.Fatalf("client Close() error = %v", err)
	}
	deadline = time.Now().Add(time.Second)
	for len(agent.recordedEnds()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if ends := agent.recordedEnds(); len(ends) != 1 || ends[0] != "" {
		t.Fatalf("EndCall() calls = %v, want [\"\"]", ends)
	}
}

func writeWSJSON(t *testing.T, conn *websocket.Conn, payload map[string]any) {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal frame: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, encoded); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

func nextEvent(t *testing.T, frames <-chan wsFrame, timeout time.Duration) map[string]any {
	t.Helper()
	select {
	case frame, ok := <-frames:
		if !ok {
			t.Fatal("websocket channel closed")
		}
		if frame.err != nil {
			t.Fatalf("websocket read error: %v", frame.err)
		}
		var event map[string]any
		if err := json.Unmarshal(frame.data, &event); err != nil {
			t.Fatalf("decode frame %q: %v", frame.data, err)
		}
		return event
	case <-time.After(timeout):
		t.Fatal("timed out waiting for websocket frame")
		return nil
	}
}

func expectNoEvent(t *testing.T, frames <-chan wsFrame, duration time.Duration) {
	t.Helper()
	select {
	case frame, ok := <-frames:
		if !ok {
			t.Fatal("websocket channel closed unexpectedly")
		}
		if frame.err != nil {
			t.Fatalf("websocket read error: %v", frame.err)
		}
		t.Fatalf("unexpected websocket frame: %s", frame.data)
	case <-time.After(duration):
	}
}

func eventType(t *testing.T, event map[string]any) string {
	t.Helper()
	kind, ok := event["type"].(string)
	if !ok {
		t.Fatalf("event type = %v, want string", event["type"])
	}
	return kind
}

func responseIDOf(t *testing.T, event map[string]any) string {
	t.Helper()
	response, ok := event["response"].(map[string]any)
	if !ok {
		t.Fatalf("event response = %v, want object", event["response"])
	}
	id, ok := response["id"].(string)
	if !ok || id == "" {
		t.Fatalf("response id = %v, want non-empty string", response["id"])
	}
	return id
}

func TestSteersHiddenSpeechDuringActiveResponse(t *testing.T) {
	agent := newFakeSteerer(true)
	h := newShimHarness(t, agent)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r1"},
	})
	if kind := eventType(t, nextEvent(t, h.clientFrames, 2*time.Second)); kind != "response.created" {
		t.Fatalf("client event = %s, want response.created", kind)
	}
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "input_audio_buffer.speech_started", "item_id": "s1",
	})
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "conversation.item.input_audio_transcription.delta", "item_id": "s1", "delta": "also",
	})
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":    "conversation.item.input_audio_transcription.completed",
		"item_id": "s1", "transcript": "Also check the logs.",
	})

	if steered := agent.waitSteer(t, 2*time.Second); steered != "Also check the logs." {
		t.Fatalf("steered text = %q, want Also check the logs.", steered)
	}
	deleteEvent := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, deleteEvent) != "conversation.item.delete" || deleteEvent["item_id"] != "s1" {
		t.Fatalf("upstream event = %v, want conversation.item.delete s1", deleteEvent)
	}
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.done", "response": map[string]any{"id": "r1", "status": "completed"},
	})
	if kind := eventType(t, nextEvent(t, h.clientFrames, 2*time.Second)); kind != "response.done" {
		t.Fatalf("client event = %s, want response.done", kind)
	}
	expectNoEvent(t, h.upstreamFrames, 100*time.Millisecond)
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
}

func TestInterruptPhraseClearsPlaybackWithoutPrompt(t *testing.T) {
	agent := newFakeSteerer(true)
	h := newShimHarness(t, agent)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r1"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "input_audio_buffer.speech_started", "item_id": "s1",
	})
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":    "conversation.item.input_audio_transcription.completed",
		"item_id": "s1", "transcript": "Stop that!",
	})

	transcriptEvent := nextEvent(t, h.clientFrames, 2*time.Second)
	if eventType(t, transcriptEvent) != "conversation.item.input_audio_transcription.completed" {
		t.Fatalf("client event = %v, want transcription completed", transcriptEvent)
	}
	deleteEvent := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, deleteEvent) != "conversation.item.delete" || deleteEvent["item_id"] != "s1" {
		t.Fatalf("upstream event = %v, want conversation.item.delete s1", deleteEvent)
	}
	if agent.steerCount() != 0 {
		t.Fatalf("steer count = %d, want 0 for interrupt phrase", agent.steerCount())
	}

	writeWSJSON(t, h.client, map[string]any{"type": "response.cancel", "response_id": "r1"})
	cancelEvent := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, cancelEvent) != "response.cancel" {
		t.Fatalf("upstream event = %v, want response.cancel", cancelEvent)
	}
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.done", "response": map[string]any{"id": "r1", "status": "cancelled"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)

	writeWSJSON(t, h.client, map[string]any{
		"type": "response.create",
		"response": map[string]any{
			"metadata": map[string]any{"input_item_id": "s1"},
		},
	})
	created := nextEvent(t, h.clientFrames, 2*time.Second)
	if eventType(t, created) != "response.created" {
		t.Fatalf("client event = %v, want synthetic response.created", created)
	}
	createdID := responseIDOf(t, created)
	done := nextEvent(t, h.clientFrames, 2*time.Second)
	if eventType(t, done) != "response.done" || responseIDOf(t, done) != createdID {
		t.Fatalf("client event = %v, want matching synthetic response.done", done)
	}
	doneResponse, ok := done["response"].(map[string]any)
	if !ok || doneResponse["status"] != "completed" {
		t.Fatalf("synthetic done response = %v, want completed", done["response"])
	}
	expectNoEvent(t, h.upstreamFrames, 100*time.Millisecond)
}

func TestFollowUpStartsAfterResponseDone(t *testing.T) {
	agent := newFakeSteerer(false)
	h := newShimHarness(t, agent)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r1"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "input_audio_buffer.speech_started", "item_id": "s1",
	})
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":    "conversation.item.input_audio_transcription.completed",
		"item_id": "s1", "transcript": "Then run the tests.",
	})
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	expectNoEvent(t, h.upstreamFrames, 100*time.Millisecond)
	if agent.steerCount() != 0 {
		t.Fatalf("steer count = %d, want 0 when omp is idle", agent.steerCount())
	}

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.done", "response": map[string]any{"id": "r1", "status": "completed"},
	})
	if kind := eventType(t, nextEvent(t, h.clientFrames, 2*time.Second)); kind != "response.done" {
		t.Fatalf("client event = %s, want response.done", kind)
	}
	followUp := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, followUp) != "response.create" {
		t.Fatalf("upstream event = %v, want response.create", followUp)
	}
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r2"},
	})
	if kind := eventType(t, nextEvent(t, h.clientFrames, 2*time.Second)); kind != "response.created" {
		t.Fatalf("client event = %s, want response.created", kind)
	}
}

func TestNormalSpeechForwardsWhenIdle(t *testing.T) {
	agent := newFakeSteerer(false)
	h := newShimHarness(t, agent)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "input_audio_buffer.speech_started", "item_id": "s1",
	})
	if kind := eventType(t, nextEvent(t, h.clientFrames, 2*time.Second)); kind != "input_audio_buffer.speech_started" {
		t.Fatalf("client event = %s, want speech_started", kind)
	}
	writeWSJSON(t, h.upstream, map[string]any{
		"type":    "conversation.item.input_audio_transcription.completed",
		"item_id": "s1", "transcript": "hello",
	})
	if kind := eventType(t, nextEvent(t, h.clientFrames, 2*time.Second)); kind != "conversation.item.input_audio_transcription.completed" {
		t.Fatalf("client event = %s, want transcription completed", kind)
	}
	expectNoEvent(t, h.upstreamFrames, 100*time.Millisecond)
	if agent.steerCount() != 0 {
		t.Fatalf("steer count = %d, want 0", agent.steerCount())
	}
}

func TestAssistantEchoDroppedBeforeSteering(t *testing.T) {
	agent := newFakeSteerer(true)
	h := newShimHarness(t, agent)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r1"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio.delta",
		"response_id": "r1", "delta": "AAAA",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio_transcript.delta",
		"response_id": "r1", "delta": "Yes, I hear you.",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "input_audio_buffer.speech_started", "item_id": "s1",
	})
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":    "conversation.item.input_audio_transcription.completed",
		"item_id": "s1", "transcript": "Yes, I...",
	})

	deleteEvent := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, deleteEvent) != "conversation.item.delete" || deleteEvent["item_id"] != "s1" {
		t.Fatalf("upstream event = %v, want conversation.item.delete s1", deleteEvent)
	}
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	expectNoEvent(t, h.upstreamFrames, 100*time.Millisecond)
	if agent.steerCount() != 0 {
		t.Fatalf("steer count = %d, want 0 for echo", agent.steerCount())
	}
}

func TestEchoDroppedDuringFollowUpWhilePreviousAudioTails(t *testing.T) {
	agent := newFakeSteerer(true)
	h := newShimHarness(t, agent)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r1"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio.delta",
		"response_id": "r1", "delta": "AAAA",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio_transcript.delta",
		"response_id": "r1", "delta": "Yes, I hear you.",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.done", "response": map[string]any{"id": "r1", "status": "completed"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r2"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "input_audio_buffer.speech_started", "item_id": "s2",
	})
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":    "conversation.item.input_audio_transcription.completed",
		"item_id": "s2", "transcript": "Yes, I...",
	})

	deleteEvent := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, deleteEvent) != "conversation.item.delete" || deleteEvent["item_id"] != "s2" {
		t.Fatalf("upstream event = %v, want conversation.item.delete s2", deleteEvent)
	}
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	expectNoEvent(t, h.upstreamFrames, 100*time.Millisecond)
	if agent.steerCount() != 0 {
		t.Fatalf("steer count = %d, want 0 for previous-response echo", agent.steerCount())
	}
}

func TestPriorReplyPhraseSteersWhileNextResponseHasNoAudio(t *testing.T) {
	agent := newFakeSteerer(true)
	h := newShimHarness(t, agent)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r1"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio_transcript.delta",
		"response_id": "r1", "delta": "I'll run the tests now.",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.done", "response": map[string]any{"id": "r1", "status": "completed"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r2"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "input_audio_buffer.speech_started", "item_id": "s2",
	})
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":    "conversation.item.input_audio_transcription.completed",
		"item_id": "s2", "transcript": "run the tests",
	})

	if steered := agent.waitSteer(t, 2*time.Second); steered != "run the tests" {
		t.Fatalf("steered text = %q, want run the tests", steered)
	}
	deleteEvent := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, deleteEvent) != "conversation.item.delete" || deleteEvent["item_id"] != "s2" {
		t.Fatalf("upstream event = %v, want conversation.item.delete s2", deleteEvent)
	}
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
}

func TestLateTranscriptEchoDroppedUsingCapturedSpeech(t *testing.T) {
	previousMargin := echoPlaybackMargin
	echoPlaybackMargin = 500 * time.Millisecond
	t.Cleanup(func() { echoPlaybackMargin = previousMargin })
	agent := newFakeSteerer(true)
	h := newShimHarness(t, agent)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r1"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio.delta",
		"response_id": "r1", "delta": "AAAA",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio_transcript.delta",
		"response_id": "r1", "delta": "Glad you liked it. Anything else you want to poke at?",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.done", "response": map[string]any{"id": "r1", "status": "completed"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "input_audio_buffer.speech_started", "item_id": "s1",
	})
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	time.Sleep(600 * time.Millisecond)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":    "conversation.item.input_audio_transcription.completed",
		"item_id": "s1", "transcript": "Glad you liked it.",
	})

	deleteEvent := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, deleteEvent) != "conversation.item.delete" || deleteEvent["item_id"] != "s1" {
		t.Fatalf("upstream event = %v, want conversation.item.delete s1", deleteEvent)
	}
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	expectNoEvent(t, h.upstreamFrames, 100*time.Millisecond)
	if agent.steerCount() != 0 {
		t.Fatalf("steer count = %d, want 0 for echo", agent.steerCount())
	}
}

func TestOngoingSpeechEchoDroppedUsingCompletionView(t *testing.T) {
	agent := newFakeSteerer(true)
	h := newShimHarness(t, agent)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r1"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio.delta",
		"response_id": "r1", "delta": "AAAA",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio_transcript.delta",
		"response_id": "r1", "delta": "I think there's an echo loop.",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "input_audio_buffer.speech_started", "item_id": "s1",
	})
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio_transcript.delta",
		"response_id": "r1", "delta": " I'll wait for your next message.",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":       "conversation.item.input_audio_transcription.completed",
		"item_id":    "s1",
		"transcript": "I think there's an echo loop. I'll wait for your next message.",
	})

	deleteEvent := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, deleteEvent) != "conversation.item.delete" || deleteEvent["item_id"] != "s1" {
		t.Fatalf("upstream event = %v, want conversation.item.delete s1", deleteEvent)
	}
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	expectNoEvent(t, h.upstreamFrames, 100*time.Millisecond)
	if agent.steerCount() != 0 {
		t.Fatalf("steer count = %d, want 0 for ongoing echo", agent.steerCount())
	}
}

func TestMixedEchoStripsAssistantSpeechAndKeepsFollowUp(t *testing.T) {
	agent := newFakeSteerer(false)
	h := newShimHarness(t, agent)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r1"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio.delta",
		"response_id": "r1", "delta": "AAAA",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio_transcript.delta",
		"response_id": "r1", "delta": "I think there's an echo loop. I'll wait for your next message. Okay.",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "input_audio_buffer.speech_started", "item_id": "s1",
	})
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":    "conversation.item.input_audio_transcription.completed",
		"item_id": "s1",
		"transcript": "I think there's an echo loop. I'll wait for your next message. Okay. " +
			"Yeah, there is definitely a loop.",
	})

	deleteEvent := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, deleteEvent) != "conversation.item.delete" || deleteEvent["item_id"] != "s1" {
		t.Fatalf("upstream event = %v, want conversation.item.delete s1", deleteEvent)
	}
	createEvent := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, createEvent) != "conversation.item.create" {
		t.Fatalf("upstream event = %v, want conversation.item.create", createEvent)
	}
	item, ok := createEvent["item"].(map[string]any)
	if !ok {
		t.Fatalf("created item = %v, want object", createEvent["item"])
	}
	if id, ok := item["id"].(string); !ok || id == "" || id == "s1" {
		t.Fatalf("created item id = %v, want non-empty replacement id", item["id"])
	}
	content, ok := item["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("created item content = %v, want one text part", item["content"])
	}
	part, ok := content[0].(map[string]any)
	if !ok || part["text"] != "yeah there is definitely a loop" {
		t.Fatalf("created item text = %v, want stripped user remainder", content[0])
	}
	expectNoEvent(t, h.upstreamFrames, 100*time.Millisecond)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.done", "response": map[string]any{"id": "r1", "status": "completed"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	followUp := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, followUp) != "response.create" {
		t.Fatalf("upstream event = %v, want response.create", followUp)
	}
	if agent.steerCount() != 0 {
		t.Fatalf("steer count = %d, want 0 when omp is idle", agent.steerCount())
	}
}

func TestProgressEchoDroppedAcrossAudioGap(t *testing.T) {
	previousMargin := echoPlaybackMargin
	echoPlaybackMargin = 100 * time.Millisecond
	t.Cleanup(func() { echoPlaybackMargin = previousMargin })
	agent := newFakeSteerer(true)
	h := newShimHarness(t, agent)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r1"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio.delta",
		"response_id": "r1", "delta": "AAAA",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio_transcript.delta",
		"response_id": "r1", "delta": "Working on it. One moment. ",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	time.Sleep(200 * time.Millisecond)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio.delta",
		"response_id": "r1", "delta": "AAAA",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio_transcript.delta",
		"response_id": "r1", "delta": "Still working on it. Give me a second.",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "input_audio_buffer.speech_started", "item_id": "s1",
	})
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":    "conversation.item.input_audio_transcription.completed",
		"item_id": "s1", "transcript": "Still working on it. Give me a second.",
	})

	deleteEvent := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, deleteEvent) != "conversation.item.delete" || deleteEvent["item_id"] != "s1" {
		t.Fatalf("upstream event = %v, want conversation.item.delete s1", deleteEvent)
	}
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	expectNoEvent(t, h.upstreamFrames, 100*time.Millisecond)
	if agent.steerCount() != 0 {
		t.Fatalf("steer count = %d, want 0 for progress echo after gap", agent.steerCount())
	}
}

func TestMixedEchoWithCumulativeProgressKeepsUserSpeech(t *testing.T) {
	agent := newFakeSteerer(false)
	h := newShimHarness(t, agent)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r1"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio.delta",
		"response_id": "r1", "delta": "AAAA",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":        "response.output_audio_transcript.delta",
		"response_id": "r1",
		"delta":       "Working on it. One moment. Still working on it. Give me a second. The answer is ready. Anything else?",
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "input_audio_buffer.speech_started", "item_id": "s1",
	})
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
	writeWSJSON(t, h.upstream, map[string]any{
		"type":       "conversation.item.input_audio_transcription.completed",
		"item_id":    "s1",
		"transcript": "Give me a second. The answer is ready. Anything else? Also check the logs.",
	})

	deleteEvent := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, deleteEvent) != "conversation.item.delete" || deleteEvent["item_id"] != "s1" {
		t.Fatalf("upstream event = %v, want conversation.item.delete s1", deleteEvent)
	}
	createEvent := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, createEvent) != "conversation.item.create" {
		t.Fatalf("upstream event = %v, want conversation.item.create", createEvent)
	}
	item, ok := createEvent["item"].(map[string]any)
	if !ok {
		t.Fatalf("created item = %v, want object", createEvent["item"])
	}
	content, ok := item["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("created item content = %v, want one text part", item["content"])
	}
	part, ok := content[0].(map[string]any)
	if !ok || part["text"] != "also check the logs" {
		t.Fatalf("created item text = %v, want user remainder", content[0])
	}
	expectNoEvent(t, h.clientFrames, 100*time.Millisecond)
}

func TestHiddenFollowUpChainCapsAndResets(t *testing.T) {
	agent := newFakeSteerer(false)
	h := newShimHarness(t, agent)

	for i := 1; i <= maxHiddenFollowUpChain; i++ {
		responseID := fmt.Sprintf("r%d", i)
		itemID := fmt.Sprintf("s%d", i)
		writeWSJSON(t, h.upstream, map[string]any{
			"type": "response.created", "response": map[string]any{"id": responseID},
		})
		_ = nextEvent(t, h.clientFrames, 2*time.Second)
		writeWSJSON(t, h.upstream, map[string]any{
			"type": "input_audio_buffer.speech_started", "item_id": itemID,
		})
		writeWSJSON(t, h.upstream, map[string]any{
			"type":    "conversation.item.input_audio_transcription.completed",
			"item_id": itemID, "transcript": fmt.Sprintf("fresh follow-up request number %d", i),
		})
		writeWSJSON(t, h.upstream, map[string]any{
			"type": "response.done", "response": map[string]any{"id": responseID, "status": "completed"},
		})
		_ = nextEvent(t, h.clientFrames, 2*time.Second)
		followUp := nextEvent(t, h.upstreamFrames, 2*time.Second)
		if eventType(t, followUp) != "response.create" {
			t.Fatalf("iteration %d upstream event = %v, want response.create", i, followUp)
		}
	}

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r4"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "input_audio_buffer.speech_started", "item_id": "s4",
	})
	writeWSJSON(t, h.upstream, map[string]any{
		"type":    "conversation.item.input_audio_transcription.completed",
		"item_id": "s4", "transcript": "another fresh request number four",
	})
	deleteEvent := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, deleteEvent) != "conversation.item.delete" || deleteEvent["item_id"] != "s4" {
		t.Fatalf("capped utterance upstream event = %v, want conversation.item.delete s4", deleteEvent)
	}
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.done", "response": map[string]any{"id": "r4", "status": "completed"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	expectNoEvent(t, h.upstreamFrames, 100*time.Millisecond)

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "input_audio_buffer.speech_started", "item_id": "visible",
	})
	if kind := eventType(t, nextEvent(t, h.clientFrames, 2*time.Second)); kind != "input_audio_buffer.speech_started" {
		t.Fatalf("client event = %s, want visible speech_started", kind)
	}
	writeWSJSON(t, h.upstream, map[string]any{
		"type":    "conversation.item.input_audio_transcription.completed",
		"item_id": "visible", "transcript": "visible user turn",
	})
	if kind := eventType(t, nextEvent(t, h.clientFrames, 2*time.Second)); kind != "conversation.item.input_audio_transcription.completed" {
		t.Fatalf("client event = %s, want visible transcription completed", kind)
	}

	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.created", "response": map[string]any{"id": "r5"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "input_audio_buffer.speech_started", "item_id": "s5",
	})
	writeWSJSON(t, h.upstream, map[string]any{
		"type":    "conversation.item.input_audio_transcription.completed",
		"item_id": "s5", "transcript": "allowed hidden follow-up after reset",
	})
	writeWSJSON(t, h.upstream, map[string]any{
		"type": "response.done", "response": map[string]any{"id": "r5", "status": "completed"},
	})
	_ = nextEvent(t, h.clientFrames, 2*time.Second)
	allowedFollowUp := nextEvent(t, h.upstreamFrames, 2*time.Second)
	if eventType(t, allowedFollowUp) != "response.create" {
		t.Fatalf("post-reset upstream event = %v, want response.create", allowedFollowUp)
	}
}

func TestAnalyzeEcho(t *testing.T) {
	tests := []struct {
		name          string
		transcript    string
		assistant     string
		wantFull      bool
		wantMixed     bool
		wantRemainder string
	}{
		{
			name:       "full-substring",
			transcript: "Yes, I...",
			assistant:  "Yes, I hear you.",
			wantFull:   true,
		},
		{
			name:       "full-fuzzy-overlap",
			transcript: "Nothing is wrong.",
			assistant:  "Nothing is running right now.",
			wantFull:   true,
		},
		{
			name:       "full-final-fragment",
			transcript: "I'm listening.",
			assistant:  "Go ahead, I'm listening.",
			wantFull:   true,
		},
		{
			name:          "mixed-keeps-user-tail",
			transcript:    "I think there's an echo loop. I'll wait for your next message. Okay. Yeah, there is definitely a loop.",
			assistant:     "I think there's an echo loop. I'll wait for your next message. Okay.",
			wantMixed:     true,
			wantRemainder: "yeah there is definitely a loop",
		},
		{
			name:          "mixed-keeps-user-interrupt",
			transcript:    "I am reading the file. Stop that.",
			assistant:     "I am reading the file.",
			wantMixed:     true,
			wantRemainder: "stop that",
		},
		{
			name:          "mixed-short-assistant",
			transcript:    "Okay, run the tests.",
			assistant:     "Okay.",
			wantMixed:     true,
			wantRemainder: "run the tests",
		},
		{
			name:          "mixed-cumulative-progress-and-final",
			transcript:    "Give me a second. The answer is ready. Anything else? Also check the logs.",
			assistant:     "Working on it. One moment. Still working on it. Give me a second. The answer is ready. Anything else?",
			wantMixed:     true,
			wantRemainder: "also check the logs",
		},
		{
			name:       "rejects-unrelated-speech",
			transcript: "Also check the logs.",
			assistant:  "I am reading the configuration file.",
		},
		{
			name:       "rejects-interrupt-not-in-assistant",
			transcript: "Stop that.",
			assistant:  "I am reading the configuration file.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			analysis := analyzeEcho(tt.transcript, tt.assistant)
			if analysis.full != tt.wantFull {
				t.Fatalf("analyzeEcho(%q, %q).full = %v, want %v", tt.transcript, tt.assistant, analysis.full, tt.wantFull)
			}
			if analysis.mixed != tt.wantMixed {
				t.Fatalf("analyzeEcho(%q, %q).mixed = %v, want %v", tt.transcript, tt.assistant, analysis.mixed, tt.wantMixed)
			}
			if analysis.remainder != tt.wantRemainder {
				t.Fatalf("analyzeEcho(%q, %q).remainder = %q, want %q", tt.transcript, tt.assistant, analysis.remainder, tt.wantRemainder)
			}
		})
	}
}

func TestSanitizeSessionUpdateForcesNoAutoResponse(t *testing.T) {
	payload := []byte(`{
		"type":"session.update",
		"session":{
			"type":"realtime",
			"audio":{
				"input":{
					"turn_detection":{
						"type":"server_vad",
						"interrupt_response":true,
						"create_response":true,
						"threshold":0.7
					}
				}
			}
		}
	}`)

	sanitized := sanitizeSessionUpdate(payload)

	var decoded map[string]any
	if err := json.Unmarshal(sanitized, &decoded); err != nil {
		t.Fatalf("sanitized session.update is not JSON: %v", err)
	}
	session, ok := decoded["session"].(map[string]any)
	if !ok {
		t.Fatalf("session = %v, want object", decoded["session"])
	}
	audio, ok := session["audio"].(map[string]any)
	if !ok {
		t.Fatalf("audio = %v, want object", session["audio"])
	}
	input, ok := audio["input"].(map[string]any)
	if !ok {
		t.Fatalf("input = %v, want object", audio["input"])
	}
	detection, ok := input["turn_detection"].(map[string]any)
	if !ok {
		t.Fatalf("turn_detection = %v, want object", input["turn_detection"])
	}
	if detection["create_response"] != false || detection["interrupt_response"] != false {
		t.Fatalf("turn_detection = %v, want create_response and interrupt_response false", detection)
	}
	if detection["threshold"] != 0.7 {
		t.Fatalf("threshold = %v, want 0.7 preserved", detection["threshold"])
	}
}
