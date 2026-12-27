package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"speech-omp-proxy/internal/voicestore"
)

type fakeRunner struct {
	mu         sync.Mutex
	begins     []string
	ends       []string
	completes  [][]string
	steers     []string
	active     int
	maxActive  int
	beginErr   error
	completeFn func(ctx context.Context, users []string) (string, error)
	steerFn    func(ctx context.Context, message string) (bool, error)
}

func (f *fakeRunner) BeginCall(chatID string) error {
	f.mu.Lock()
	f.begins = append(f.begins, chatID)
	f.active++
	if f.active > f.maxActive {
		f.maxActive = f.active
	}
	err := f.beginErr
	f.mu.Unlock()
	return err
}

func (f *fakeRunner) Complete(ctx context.Context, users []string) (string, error) {
	f.mu.Lock()
	f.completes = append(f.completes, append([]string(nil), users...))
	fn := f.completeFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, users)
	}
	return "reply:" + users[0], nil
}

func (f *fakeRunner) EndCall(chatID string) {
	f.mu.Lock()
	f.ends = append(f.ends, chatID)
	f.active--
	f.mu.Unlock()
}

func (f *fakeRunner) Steer(ctx context.Context, message string) (bool, error) {
	f.mu.Lock()
	f.steers = append(f.steers, message)
	fn := f.steerFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, message)
	}
	return true, nil
}

func (f *fakeRunner) snapshot() (begins, ends, steers []string, completes [][]string, maxActive int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.begins...),
		append([]string(nil), f.ends...),
		append([]string(nil), f.steers...),
		append([][]string(nil), f.completes...),
		f.maxActive
}

func newTestServer(t *testing.T, runner Runner) (*Service, *httptest.Server) {
	t.Helper()
	service := NewService(runner, nil)
	server := httptest.NewServer(service)
	t.Cleanup(func() {
		server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = service.Shutdown(ctx)
	})
	return service, server
}

func postJSON(t *testing.T, client *http.Client, url, body string) (*http.Response, []byte) {
	t.Helper()
	resp, err := client.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s error = %v", url, err)
	}
	defer resp.Body.Close()
	var decoded json.RawMessage
	_ = json.NewDecoder(resp.Body).Decode(&decoded)
	return resp, decoded
}

func postTask(t *testing.T, client *http.Client, baseURL, chatID, prompt string) Task {
	t.Helper()
	payload, _ := json.Marshal(map[string]string{"chat_id": chatID, "prompt": prompt})
	resp, body := postJSON(t, client, baseURL+"/v1/tasks", string(payload))
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /v1/tasks status = %d, body = %s", resp.StatusCode, body)
	}
	var task Task
	if err := json.Unmarshal(body, &task); err != nil {
		t.Fatalf("decode task: %v", err)
	}
	return task
}

func getTaskHTTP(t *testing.T, client *http.Client, baseURL, id string) (int, Task) {
	t.Helper()
	resp, err := client.Get(baseURL + "/v1/tasks/" + id)
	if err != nil {
		t.Fatalf("GET task error = %v", err)
	}
	defer resp.Body.Close()
	var task Task
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&task); err != nil {
			t.Fatalf("decode task: %v", err)
		}
	}
	return resp.StatusCode, task
}

func waitTaskState(t *testing.T, service *Service, id string, want State) Task {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		task, ok := service.GetTask(id)
		if !ok {
			t.Fatalf("task %s not found", id)
		}
		if task.State == want {
			return task
		}
		if time.Now().After(deadline) {
			t.Fatalf("task %s state = %s, want %s", id, task.State, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitCondition(t *testing.T, description string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", description)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCreateGetAndInvalidInput(t *testing.T) {
	runner := &fakeRunner{}
	service, server := newTestServer(t, runner)

	task := postTask(t, server.Client(), server.URL, "chat-abc", "hello world")
	if task.ID == "" || len(task.ID) != 36 {
		t.Fatalf("task_id = %q, want UUID", task.ID)
	}
	if task.ChatID != "chat-abc" || task.Prompt != "hello world" {
		t.Fatalf("task = %+v, want chat_id and prompt preserved", task)
	}
	if task.State != StateQueued {
		t.Fatalf("create state = %s, want queued", task.State)
	}

	completed := waitTaskState(t, service, task.ID, StateCompleted)
	if completed.Result != "reply:hello world" {
		t.Fatalf("result = %q, want reply:hello world", completed.Result)
	}
	if completed.CreatedAt == nil || completed.StartedAt == nil || completed.FinishedAt == nil {
		t.Fatalf("timestamps = %+v, want all set", completed)
	}

	status, fetched := getTaskHTTP(t, server.Client(), server.URL, task.ID)
	if status != http.StatusOK || fetched.State != StateCompleted {
		t.Fatalf("GET task status = %d, task = %+v, want 200 completed", status, fetched)
	}

	tests := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{name: "missing-chat-id", body: `{"chat_id":"","prompt":"hello"}`, wantStatus: http.StatusBadRequest},
		{name: "missing-prompt", body: `{"chat_id":"chat","prompt":"   "}`, wantStatus: http.StatusBadRequest},
		{name: "malformed-json", body: `{`, wantStatus: http.StatusBadRequest},
		{name: "empty-body", body: ``, wantStatus: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, body := postJSON(t, server.Client(), server.URL+"/v1/tasks", tt.body)
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, body = %s, want %d", resp.StatusCode, body, tt.wantStatus)
			}
		})
	}

	status, _ = getTaskHTTP(t, server.Client(), server.URL, "missing-id")
	if status != http.StatusNotFound {
		t.Fatalf("GET missing task status = %d, want 404", status)
	}
	resp, _ := postJSON(t, server.Client(), server.URL+"/v1/tasks/missing-id/cancel", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cancel missing task status = %d, want 404", resp.StatusCode)
	}
	resp, _ = postJSON(t, server.Client(), server.URL+"/v1/tasks/missing-id/steer", `{"message":"x"}`)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("steer missing task status = %d, want 404", resp.StatusCode)
	}
	eventsResp, err := server.Client().Get(server.URL + "/v1/tasks/missing-id/events")
	if err != nil {
		t.Fatalf("GET events error = %v", err)
	}
	eventsResp.Body.Close()
	if eventsResp.StatusCode != http.StatusNotFound {
		t.Fatalf("events missing task status = %d, want 404", eventsResp.StatusCode)
	}
}

func TestLatestTaskForChat(t *testing.T) {
	runner := &fakeRunner{}
	service, server := newTestServer(t, runner)
	client := server.Client()

	first := postTask(t, client, server.URL, "chat-abc", "first")
	second := postTask(t, client, server.URL, "chat-abc", "second")
	postTask(t, client, server.URL, "other-chat", "unrelated")

	waitTaskState(t, service, second.ID, StateCompleted)

	latest, ok := service.LatestTaskForChat("chat-abc")
	if !ok {
		t.Fatal("LatestTaskForChat found no task for chat-abc")
	}
	if latest.ID != second.ID {
		t.Fatalf("latest = %s, want %s (most recently created)", latest.ID, second.ID)
	}
	if first.ID == second.ID {
		t.Fatal("tasks share an id; CreatedAt ordering is untested")
	}

	resp, err := client.Get(server.URL + "/v1/tasks?chat_id=chat-abc")
	if err != nil {
		t.Fatalf("GET latest task error = %v", err)
	}
	var fetched Task
	_ = json.NewDecoder(resp.Body).Decode(&fetched)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || fetched.ID != second.ID {
		t.Fatalf("GET latest status = %d, task = %+v, want 200 %s", resp.StatusCode, fetched, second.ID)
	}

	resp, err = client.Get(server.URL + "/v1/tasks?chat_id=missing-chat")
	if err != nil {
		t.Fatalf("GET missing latest error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET missing latest status = %d, want 404", resp.StatusCode)
	}

	resp, err = client.Get(server.URL + "/v1/tasks")
	if err != nil {
		t.Fatalf("GET no chat_id error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("GET without chat_id status = %d, want 400", resp.StatusCode)
	}
}

func TestQueueSerializationAndChatPropagation(t *testing.T) {
	startedFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	runner := &fakeRunner{
		completeFn: func(ctx context.Context, users []string) (string, error) {
			if users[0] == "first" {
				close(startedFirst)
				select {
				case <-releaseFirst:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			return "reply:" + users[0], nil
		},
	}
	service, server := newTestServer(t, runner)

	first := postTask(t, server.Client(), server.URL, "chat-one", "first")
	waitCondition(t, "first task started", func() bool {
		select {
		case <-startedFirst:
			return true
		default:
			return false
		}
	})
	waitTaskState(t, service, first.ID, StateRunning)

	second := postTask(t, server.Client(), server.URL, "chat-two", "second")
	status, secondTask := getTaskHTTP(t, server.Client(), server.URL, second.ID)
	if status != http.StatusOK || secondTask.State != StateQueued {
		t.Fatalf("second task status = %d state = %s, want 200 queued", status, secondTask.State)
	}
	begins, _, _, completes, _ := runner.snapshot()
	if len(begins) != 1 || begins[0] != "chat-one" || len(completes) != 1 {
		t.Fatalf("begins = %v completes = %v, want only first task running", begins, completes)
	}

	close(releaseFirst)
	waitTaskState(t, service, first.ID, StateCompleted)
	waitTaskState(t, service, second.ID, StateCompleted)

	begins, ends, _, completes, maxActive := runner.snapshot()
	wantChats := []string{"chat-one", "chat-two"}
	if strings.Join(begins, ",") != strings.Join(wantChats, ",") {
		t.Fatalf("begins = %v, want %v", begins, wantChats)
	}
	if strings.Join(ends, ",") != strings.Join(wantChats, ",") {
		t.Fatalf("ends = %v, want %v", ends, wantChats)
	}
	if len(completes) != 2 || completes[0][0] != "first" || completes[1][0] != "second" {
		t.Fatalf("completes = %v, want first then second", completes)
	}
	if maxActive != 1 {
		t.Fatalf("maxActive = %d, want 1", maxActive)
	}
}

type sseEvent struct {
	event string
	task  Task
}

func readSSEEvent(t *testing.T, scanner *bufio.Scanner) (sseEvent, bool) {
	t.Helper()
	var event sseEvent
	found := false
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if found {
				return event, true
			}
			continue
		}
		if strings.HasPrefix(line, "event: ") {
			event.event = strings.TrimPrefix(line, "event: ")
			found = true
		}
		if strings.HasPrefix(line, "data: ") {
			raw := strings.TrimPrefix(line, "data: ")
			if err := json.Unmarshal([]byte(raw), &event.task); err != nil {
				t.Fatalf("decode SSE data %q: %v", raw, err)
			}
			found = true
		}
	}
	if !found {
		return sseEvent{}, false
	}
	return event, true
}

func TestSSETerminalEventsAndSnapshot(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	runner := &fakeRunner{
		completeFn: func(ctx context.Context, users []string) (string, error) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			return "reply:" + users[0], nil
		},
	}
	service, server := newTestServer(t, runner)
	task := postTask(t, server.Client(), server.URL, "chat-sse", "stream-prompt")
	<-started
	waitTaskState(t, service, task.ID, StateRunning)

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/v1/tasks/"+task.ID+"/events", nil)
	if err != nil {
		t.Fatalf("NewRequest error = %v", err)
	}
	resp, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("GET events error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("events status = %d content-type = %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	scanner := bufio.NewScanner(resp.Body)
	firstEvent, ok := readSSEEvent(t, scanner)
	if !ok || firstEvent.event != "status" || firstEvent.task.State != StateRunning {
		t.Fatalf("first event = %+v ok=%v, want running status", firstEvent, ok)
	}
	close(release)
	terminalEvent, ok := readSSEEvent(t, scanner)
	if !ok || terminalEvent.event != "result" || terminalEvent.task.State != StateCompleted || terminalEvent.task.Result != "reply:stream-prompt" {
		t.Fatalf("terminal event = %+v ok=%v, want result completed", terminalEvent, ok)
	}
	if _, ok := readSSEEvent(t, scanner); ok {
		t.Fatalf("expected SSE stream to close after terminal event")
	}

	snapshotResp, err := server.Client().Get(server.URL + "/v1/tasks/" + task.ID + "/events")
	if err != nil {
		t.Fatalf("GET snapshot events error = %v", err)
	}
	defer snapshotResp.Body.Close()
	snapshotScanner := bufio.NewScanner(snapshotResp.Body)
	snapshotEvent, ok := readSSEEvent(t, snapshotScanner)
	if !ok || snapshotEvent.event != "result" || snapshotEvent.task.State != StateCompleted {
		t.Fatalf("snapshot event = %+v ok=%v, want result completed", snapshotEvent, ok)
	}
	if _, ok := readSSEEvent(t, snapshotScanner); ok {
		t.Fatalf("expected snapshot stream to close after terminal event")
	}
}

func TestCancelQueuedAndTerminalConflict(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	runner := &fakeRunner{
		completeFn: func(ctx context.Context, users []string) (string, error) {
			if users[0] == "first" {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			return "reply:" + users[0], nil
		},
	}
	service, server := newTestServer(t, runner)
	first := postTask(t, server.Client(), server.URL, "chat-1", "first")
	<-started
	waitTaskState(t, service, first.ID, StateRunning)

	second := postTask(t, server.Client(), server.URL, "chat-1", "second")
	resp, body := postJSON(t, server.Client(), server.URL+"/v1/tasks/"+second.ID+"/cancel", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel queued status = %d body = %s, want 200", resp.StatusCode, body)
	}
	var cancelled Task
	if err := json.Unmarshal(body, &cancelled); err != nil {
		t.Fatalf("decode cancelled task: %v", err)
	}
	if cancelled.State != StateCancelled || cancelled.FinishedAt == nil {
		t.Fatalf("cancelled task = %+v, want cancelled with finished_at", cancelled)
	}

	close(release)
	waitTaskState(t, service, first.ID, StateCompleted)
	_, _, _, completes, _ := runner.snapshot()
	if len(completes) != 1 || completes[0][0] != "first" {
		t.Fatalf("completes = %v, want cancelled task never run", completes)
	}

	resp, _ = postJSON(t, server.Client(), server.URL+"/v1/tasks/"+first.ID+"/cancel", "")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("cancel terminal task status = %d, want 409", resp.StatusCode)
	}
}

func TestCancelRunning(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	runner := &fakeRunner{
		completeFn: func(ctx context.Context, users []string) (string, error) {
			close(started)
			<-ctx.Done()
			close(cancelled)
			return "", ctx.Err()
		},
	}
	service, server := newTestServer(t, runner)
	task := postTask(t, server.Client(), server.URL, "chat-running", "long")
	<-started
	waitTaskState(t, service, task.ID, StateRunning)

	resp, body := postJSON(t, server.Client(), server.URL+"/v1/tasks/"+task.ID+"/cancel", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel running status = %d body = %s, want 200", resp.StatusCode, body)
	}
	var cancelledTask Task
	if err := json.Unmarshal(body, &cancelledTask); err != nil {
		t.Fatalf("decode cancelled task: %v", err)
	}
	if cancelledTask.State != StateCancelled || cancelledTask.Error != "cancelled" {
		t.Fatalf("cancelled task = %+v, want cancelled", cancelledTask)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for running task context cancellation")
	}
	waitCondition(t, "EndCall after cancellation", func() bool {
		_, ends, _, _, _ := runner.snapshot()
		return len(ends) == 1
	})
	stored := waitTaskState(t, service, task.ID, StateCancelled)
	if stored.FinishedAt == nil {
		t.Fatalf("cancelled task finished_at is nil")
	}
	resp, _ = postJSON(t, server.Client(), server.URL+"/v1/tasks/"+task.ID+"/cancel", "")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("second cancel status = %d, want 409", resp.StatusCode)
	}
}

func TestSteerRunningAndQueuedConflict(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	runner := &fakeRunner{
		completeFn: func(ctx context.Context, users []string) (string, error) {
			if users[0] == "first" {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			return "reply:" + users[0], nil
		},
	}
	service, server := newTestServer(t, runner)
	first := postTask(t, server.Client(), server.URL, "chat-steer", "first")
	<-started
	waitTaskState(t, service, first.ID, StateRunning)

	second := postTask(t, server.Client(), server.URL, "chat-steer", "second")
	resp, _ := postJSON(t, server.Client(), server.URL+"/v1/tasks/"+second.ID+"/steer", `{"message":"wait"}`)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("steer queued task status = %d, want 409", resp.StatusCode)
	}

	resp, body := postJSON(t, server.Client(), server.URL+"/v1/tasks/"+first.ID+"/steer", `{"message":"be brief"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("steer running status = %d body = %s, want 200", resp.StatusCode, body)
	}
	var steerResult map[string]bool
	if err := json.Unmarshal(body, &steerResult); err != nil {
		t.Fatalf("decode steer result: %v", err)
	}
	if !steerResult["accepted"] {
		t.Fatalf("steer result = %v, want accepted true", steerResult)
	}
	_, _, steers, _, _ := runner.snapshot()
	if len(steers) != 1 || steers[0] != "be brief" {
		t.Fatalf("steers = %v, want [be brief]", steers)
	}

	resp, _ = postJSON(t, server.Client(), server.URL+"/v1/tasks/"+first.ID+"/steer", `{"message":""}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("steer empty message status = %d, want 400", resp.StatusCode)
	}

	close(release)
	waitTaskState(t, service, first.ID, StateCompleted)
	waitTaskState(t, service, second.ID, StateCompleted)
	resp, _ = postJSON(t, server.Client(), server.URL+"/v1/tasks/"+first.ID+"/steer", `{"message":"late"}`)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("steer terminal task status = %d, want 409", resp.StatusCode)
	}
}

func TestGracefulShutdownCancelsOutstandingTasks(t *testing.T) {
	started := make(chan struct{})
	runner := &fakeRunner{
		completeFn: func(ctx context.Context, users []string) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		},
	}
	service := NewService(runner, nil)
	first, err := service.CreateTask("chat-shutdown", "first")
	if err != nil {
		t.Fatalf("CreateTask() error = %v", err)
	}
	<-started
	waitTaskState(t, service, first.ID, StateRunning)
	second, err := service.CreateTask("chat-shutdown", "second")
	if err != nil {
		t.Fatalf("CreateTask() error = %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := service.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	firstTask, _ := service.GetTask(first.ID)
	secondTask, _ := service.GetTask(second.ID)
	if firstTask.State != StateCancelled || secondTask.State != StateCancelled {
		t.Fatalf("tasks after shutdown = %s, %s, want both cancelled", firstTask.State, secondTask.State)
	}
	_, ends, _, _, _ := runner.snapshot()
	if len(ends) != 1 || ends[0] != "chat-shutdown" {
		t.Fatalf("EndCall calls = %v, want one for running task", ends)
	}
	if _, err := service.CreateTask("chat-shutdown", "third"); err != ErrClosed {
		t.Fatalf("CreateTask after shutdown error = %v, want ErrClosed", err)
	}
}

func TestVoiceTurnsRoutes(t *testing.T) {
	store, err := voicestore.Open(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	service := NewService(&fakeRunner{}, store)
	server := httptest.NewServer(service)
	t.Cleanup(server.Close)

	// Append a user turn and an assistant turn.
	for _, turn := range []struct{ role, text string }{
		{"user", "what is the status"},
		{"assistant", "all green"},
	} {
		body := `{"chat_id":"chat-9","role":"` + turn.role + `","text":"` + turn.text + `"}`
		resp, err := http.Post(server.URL+"/v1/voice/turns", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("Post turn: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("Post status = %d, want %d", resp.StatusCode, http.StatusAccepted)
		}
	}

	// Read them back in chronological order.
	resp, err := http.Get(server.URL + "/v1/voice/turns?chat_id=chat-9")
	if err != nil {
		t.Fatalf("Get turns: %v", err)
	}
	defer resp.Body.Close()
	var payload struct {
		ChatID string `json:"chat_id"`
		Turns  []struct {
			Role string `json:"role"`
			Text string `json:"text"`
		} `json:"turns"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if payload.ChatID != "chat-9" || len(payload.Turns) != 2 {
		t.Fatalf("payload = %+v, want chat-9 with 2 turns", payload)
	}
	if payload.Turns[0].Role != "user" || payload.Turns[1].Role != "assistant" {
		t.Errorf("turn order = %v, %v, want user then assistant", payload.Turns[0], payload.Turns[1])
	}
}

type stubSessions struct {
	mu       sync.Mutex
	sessions map[string]string
}

func (s *stubSessions) All() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.sessions)
}

func (s *stubSessions) New(chatID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := "fresh-" + chatID
	s.sessions[chatID] = id
	return id, nil
}

func (s *stubSessions) Switch(chatID, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if chatID == "" || sessionID == "" {
		return errors.New("chat id and session id are required")
	}
	s.sessions[chatID] = sessionID
	return nil
}

func (s *stubSessions) Swap(chatIDA, chatIDB string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, okA := s.sessions[chatIDA]
	b, okB := s.sessions[chatIDB]
	if !okA || !okB {
		return errors.New("both chats must be mapped")
	}
	s.sessions[chatIDA] = b
	s.sessions[chatIDB] = a
	return nil
}

func TestSessionEndpoints(t *testing.T) {
	runner := &fakeRunner{}
	service, server := newTestServer(t, runner)
	stub := &stubSessions{sessions: map[string]string{"chat-a": "sess-a", "chat-b": "sess-b"}}
	service.SetSessions(stub)
	client := server.Client()

	resp, body := postJSON(t, client, server.URL+"/v1/sessions/new", `{"chat_id":"chat-a"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/sessions/new status = %d, body = %s", resp.StatusCode, body)
	}
	var created struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("decode new session: %v", err)
	}
	if created.SessionID != "fresh-chat-a" {
		t.Fatalf("new session id = %q, want fresh-chat-a", created.SessionID)
	}

	resp, body = postJSON(t, client, server.URL+"/v1/sessions/switch", `{"chat_id":"chat-a","session_id":"sess-z"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/sessions/switch status = %d, body = %s", resp.StatusCode, body)
	}
	if stub.sessions["chat-a"] != "sess-z" {
		t.Fatalf("after switch chat-a = %q, want sess-z", stub.sessions["chat-a"])
	}

	resp, body = postJSON(t, client, server.URL+"/v1/sessions/swap", `{"chat_id_a":"chat-a","chat_id_b":"chat-b"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/sessions/swap status = %d, body = %s", resp.StatusCode, body)
	}
	if stub.sessions["chat-a"] != "sess-b" || stub.sessions["chat-b"] != "sess-z" {
		t.Fatalf("after swap = %q, %q, want sess-b, sess-z", stub.sessions["chat-a"], stub.sessions["chat-b"])
	}

	var listed struct {
		Sessions map[string]string `json:"sessions"`
	}
	resp, err := client.Get(server.URL + "/v1/sessions")
	if err != nil {
		t.Fatalf("GET /v1/sessions error = %v", err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&listed); err != nil {
		t.Fatalf("decode sessions: %v", err)
	}
	if len(listed.Sessions) != 2 {
		t.Fatalf("listed sessions = %v, want 2 entries", listed.Sessions)
	}
}
