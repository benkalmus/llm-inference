package chatserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type stubBackend struct {
	mu       sync.Mutex
	alive    bool
	users    [][]string
	complete func(ctx context.Context, users []string) (string, error)
}

func newStubBackend() *stubBackend {
	return &stubBackend{alive: true}
}

func (b *stubBackend) Complete(ctx context.Context, users []string) (string, error) {
	b.mu.Lock()
	b.users = append(b.users, append([]string(nil), users...))
	complete := b.complete
	b.mu.Unlock()
	if complete != nil {
		return complete(ctx, users)
	}
	return "stub reply", nil
}

func (b *stubBackend) IsAlive() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.alive
}

func (b *stubBackend) recordedUsers() [][]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	copied := make([][]string, len(b.users))
	for i := range b.users {
		copied[i] = append([]string(nil), b.users[i]...)
	}
	return copied
}

func TestParseRequestClassifies(t *testing.T) {
	warmup := `{"model":"omp","messages":[{"role":"system","content":"You are a helpful assistant"},{"role":"user","content":"Hello"}]}`
	streamedWarmup := `{"model":"omp","stream":true,"messages":[{"role":"system","content":"You are a helpful assistant"},{"role":"user","content":"Hello"}]}`
	chat := `{"model":"omp","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"system","content":"ignore"},{"role":"user","content":"first"},{"role":"user","content":[{"type":"text","text":"second"},{"type":"input_audio","data":"abc"}]}]}`
	compaction := `{"messages":[{"role":"system","content":"You are a conversation memory compressor."},{"role":"user","content":"--- CONVERSATION START ---\nUser: hello\n--- CONVERSATION END ---"}]}`
	invalid := `{"messages":[{"role":"system","content":"no user"}]}`

	tests := []struct {
		name         string
		raw          string
		wantKind     string
		wantUsers    []string
		wantStream   bool
		wantUsage    bool
		wantParseErr bool
	}{
		{name: "classifies-warmup", raw: warmup, wantKind: "warmup"},
		{name: "streamed-warmup-is-chat", raw: streamedWarmup, wantKind: "chat", wantUsers: []string{"Hello"}, wantStream: true},
		{name: "classifies-chat", raw: chat, wantKind: "chat", wantUsers: []string{"first", "second"}, wantStream: true, wantUsage: true},
		{name: "classifies-compaction", raw: compaction, wantKind: "compaction"},
		{name: "rejects-missing-user", raw: invalid, wantParseErr: true},
		{name: "rejects-non-object", raw: `[]`, wantParseErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request, err := parseRequest([]byte(tt.raw), "omp")
			if tt.wantParseErr {
				if !errors.As(err, new(*RequestError)) {
					t.Fatalf("parseRequest() error = %v, want RequestError", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseRequest() error = %v", err)
			}
			if request.Kind != tt.wantKind || request.Stream != tt.wantStream || request.IncludeUsage != tt.wantUsage {
				t.Fatalf("parseRequest() = %+v, want kind=%s stream=%v usage=%v", request, tt.wantKind, tt.wantStream, tt.wantUsage)
			}
			if tt.wantUsers != nil && strings.Join(request.Users, ",") != strings.Join(tt.wantUsers, ",") {
				t.Fatalf("parseRequest() users = %v, want %v", request.Users, tt.wantUsers)
			}
		})
	}
}

func TestLocalCompactionSummaryIgnoresToolOutput(t *testing.T) {
	prompt := "Summarize the following conversation.\n" +
		"--- CONVERSATION START ---\n" +
		"User: hello there\n\nAssistant: hi back\n\n[Tool result: SECRET_TOOL_OUTPUT]\n\nUser: what next\n" +
		"--- CONVERSATION END ---"

	encoded := localCompactionSummary(prompt)
	var summary struct {
		UserSummary      string `json:"user_summary"`
		AssistantSummary string `json:"assistant_summary"`
	}
	if err := json.Unmarshal([]byte(encoded), &summary); err != nil {
		t.Fatalf("summary is not JSON: %v", err)
	}
	if !strings.Contains(summary.UserSummary, "hello there") || !strings.Contains(summary.UserSummary, "what next") {
		t.Fatalf("user_summary = %q, want both user lines", summary.UserSummary)
	}
	if !strings.Contains(summary.AssistantSummary, "hi back") || strings.Contains(summary.AssistantSummary, "SECRET_TOOL_OUTPUT") {
		t.Fatalf("assistant_summary = %q, want only assistant lines", summary.AssistantSummary)
	}
}

func TestBuildStreamChunksIncludesUsageOnlyWhenRequested(t *testing.T) {
	withoutUsage := buildStreamChunksFor("chatcmpl-test", 1, "hi", "omp", false)
	withUsage := buildStreamChunksFor("chatcmpl-test", 1, "hi", "omp", true)

	var combined strings.Builder
	for _, chunk := range withoutUsage {
		for _, choice := range chunk.Choices {
			combined.WriteString(choice.Delta.Content)
		}
	}
	if combined.String() != "hi" {
		t.Fatalf("streamed content = %q, want hi", combined.String())
	}
	lastWithout := withoutUsage[len(withoutUsage)-1]
	if lastWithout.Choices[0].FinishReason == nil || *lastWithout.Choices[0].FinishReason != "stop" {
		t.Fatalf("last finish_reason = %v, want stop", lastWithout.Choices[0].FinishReason)
	}
	if len(withUsage) != len(withoutUsage)+1 {
		t.Fatalf("with-usage chunk count = %d, want %d", len(withUsage), len(withoutUsage)+1)
	}
	lastWith := withUsage[len(withUsage)-1]
	if len(lastWith.Choices) != 0 || lastWith.Usage == nil {
		t.Fatalf("usage chunk = %+v, want empty choices and usage", lastWith)
	}
}

func newTestServer(t *testing.T, backend Backend, heartbeat time.Duration) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(NewService(backend, "omp", heartbeat))
	t.Cleanup(server.Close)
	return server
}

func postJSON(t *testing.T, url string, body string) *http.Response {
	t.Helper()
	response, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	return response
}

func readJSONBody(t *testing.T, response *http.Response) map[string]any {
	t.Helper()
	defer response.Body.Close()
	var payload map[string]any
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return payload
}

func TestHealthAndModels(t *testing.T) {
	backend := newStubBackend()
	server := newTestServer(t, backend, time.Second)

	healthResponse, err := http.Get(server.URL + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	if healthResponse.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d, want 200", healthResponse.StatusCode)
	}
	health := readJSONBody(t, healthResponse)
	if health["omp"] != "ready" {
		t.Fatalf("health omp = %v, want ready", health["omp"])
	}
	backend.mu.Lock()
	backend.alive = false
	backend.mu.Unlock()
	healthResponse, err = http.Get(server.URL + "/health")
	if err != nil {
		t.Fatalf("GET /health degraded: %v", err)
	}
	if healthResponse.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("degraded health status = %d, want 503", healthResponse.StatusCode)
	}
	_ = healthResponse.Body.Close()

	modelsResponse, err := http.Get(server.URL + "/v1/models")
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	models := readJSONBody(t, modelsResponse)
	data, ok := models["data"].([]any)
	if !ok || len(data) != 1 {
		t.Fatalf("models data = %v, want one model", models["data"])
	}
	model, ok := data[0].(map[string]any)
	if !ok || model["id"] != "omp" {
		t.Fatalf("model = %v, want omp", data[0])
	}
}

func TestNonStreamChatReturnsTrimmedFinalReply(t *testing.T) {
	backend := newStubBackend()
	backend.complete = func(context.Context, []string) (string, error) {
		return "  Final spoken answer.  ", nil
	}
	server := newTestServer(t, backend, time.Second)

	response := postJSON(t, server.URL+"/v1/chat/completions",
		`{"model":"omp","messages":[{"role":"system","content":"voice prompt"},{"role":"user","content":"please check the build"}]}`)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}
	payload := readJSONBody(t, response)
	choices, ok := payload["choices"].([]any)
	if !ok || len(choices) != 1 {
		t.Fatalf("choices = %v, want one", payload["choices"])
	}
	choice, ok := choices[0].(map[string]any)
	if !ok {
		t.Fatalf("choice = %T, want object", choices[0])
	}
	message, ok := choice["message"].(map[string]any)
	if !ok || message["content"] != "Final spoken answer." {
		t.Fatalf("message = %v, want trimmed final reply", choice["message"])
	}
	users := backend.recordedUsers()
	if len(users) != 1 || len(users[0]) != 1 || users[0][0] != "please check the build" {
		t.Fatalf("backend users = %v, want [[please check the build]]", users)
	}
}

func streamDataLines(t *testing.T, body io.Reader) []string {
	t.Helper()
	var dataLines []string
	scanner := bufio.NewScanner(body)
	for scanner.Scan() {
		if data, found := strings.CutPrefix(scanner.Text(), "data: "); found {
			dataLines = append(dataLines, data)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan SSE: %v", err)
	}
	return dataLines
}

func TestStreamChatReturnsSSE(t *testing.T) {
	backend := newStubBackend()
	backend.complete = func(context.Context, []string) (string, error) {
		return "Final spoken answer.", nil
	}
	server := newTestServer(t, backend, time.Second)

	response := postJSON(t, server.URL+"/v1/chat/completions",
		`{"model":"omp","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello"}]}`)
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream response = %d %s", response.StatusCode, response.Header.Get("Content-Type"))
	}
	defer response.Body.Close()
	dataLines := streamDataLines(t, response.Body)
	if len(dataLines) < 2 || dataLines[len(dataLines)-1] != "[DONE]" {
		t.Fatalf("SSE data lines = %v, want trailing [DONE]", dataLines)
	}
	var combined strings.Builder
	var last chunkPayload
	for _, line := range dataLines[:len(dataLines)-1] {
		var chunk chunkPayload
		if err := json.Unmarshal([]byte(line), &chunk); err != nil {
			t.Fatalf("decode chunk %q: %v", line, err)
		}
		for _, choice := range chunk.Choices {
			combined.WriteString(choice.Delta.Content)
		}
		last = chunk
	}
	if combined.String() != "Final spoken answer." {
		t.Fatalf("streamed content = %q", combined.String())
	}
	if len(last.Choices) != 0 || last.Usage == nil {
		t.Fatalf("last chunk = %+v, want usage chunk", last)
	}
}

func TestWarmupAndCompactionBypassBackend(t *testing.T) {
	backend := newStubBackend()
	server := newTestServer(t, backend, time.Second)

	warmup := postJSON(t, server.URL+"/v1/chat/completions",
		`{"model":"omp","messages":[{"role":"system","content":"You are a helpful assistant"},{"role":"user","content":"Hello"}]}`)
	warmupPayload := readJSONBody(t, warmup)
	if got := firstMessageContent(t, warmupPayload); got != "Hello!" {
		t.Fatalf("warmup content = %q, want Hello!", got)
	}
	compaction := postJSON(t, server.URL+"/v1/chat/completions",
		`{"messages":[{"role":"system","content":"You are a conversation memory compressor."},{"role":"user","content":"--- CONVERSATION START ---\nUser: remember this\n\nAssistant: remembered\n\nTool result: SECRET_TOOL_OUTPUT\n--- CONVERSATION END ---"}]}`)
	compactionPayload := readJSONBody(t, compaction)
	content := firstMessageContent(t, compactionPayload)
	if strings.Contains(content, "SECRET_TOOL_OUTPUT") {
		t.Fatalf("compaction leaked tool output: %q", content)
	}
	var summary map[string]string
	if err := json.Unmarshal([]byte(content), &summary); err != nil {
		t.Fatalf("compaction content is not JSON: %v", err)
	}
	if !strings.Contains(summary["user_summary"], "remember this") || !strings.Contains(summary["assistant_summary"], "remembered") {
		t.Fatalf("compaction summary = %v", summary)
	}
	if users := backend.recordedUsers(); len(users) != 0 {
		t.Fatalf("backend users = %v, want none for warmup and compaction", users)
	}
}

func firstMessageContent(t *testing.T, payload map[string]any) string {
	t.Helper()
	choices, ok := payload["choices"].([]any)
	if !ok || len(choices) == 0 {
		t.Fatalf("payload choices = %v", payload["choices"])
	}
	choice, ok := choices[0].(map[string]any)
	if !ok {
		t.Fatalf("choice = %v", choices[0])
	}
	message, ok := choice["message"].(map[string]any)
	if !ok {
		t.Fatalf("message = %v", choice["message"])
	}
	content, ok := message["content"].(string)
	if !ok {
		t.Fatalf("message content = %v, want string", message["content"])
	}
	return content
}

func TestInvalidRequestReturns400(t *testing.T) {
	backend := newStubBackend()
	server := newTestServer(t, backend, time.Second)

	response := postJSON(t, server.URL+"/v1/chat/completions",
		`{"messages":[{"role":"system","content":"no user here"}]}`)
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.StatusCode)
	}
	payload := readJSONBody(t, response)
	errorBody, ok := payload["error"].(map[string]any)
	if !ok || errorBody["type"] != "invalid_request_error" {
		t.Fatalf("error payload = %v", payload)
	}
}

func TestStreamSendsKeepaliveWhileBackendRuns(t *testing.T) {
	backend := newStubBackend()
	backend.complete = func(ctx context.Context, _ []string) (string, error) {
		select {
		case <-time.After(60 * time.Millisecond):
			return "Slow done.", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	server := newTestServer(t, backend, 20*time.Millisecond)

	response := postJSON(t, server.URL+"/v1/chat/completions",
		`{"stream":true,"messages":[{"role":"user","content":"slow"}]}`)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if !strings.Contains(string(body), ": keepalive") {
		t.Fatalf("stream body missing keepalive: %q", body)
	}
	if !strings.Contains(string(body), "Slow done.") {
		t.Fatalf("stream body missing reply: %q", body)
	}
}

func TestStreamClientDisconnectCancelsBackend(t *testing.T) {
	backend := newStubBackend()
	canceled := make(chan struct{})
	backend.complete = func(ctx context.Context, _ []string) (string, error) {
		<-ctx.Done()
		close(canceled)
		return "", ctx.Err()
	}
	server := newTestServer(t, backend, time.Hour)

	ctx, cancel := context.WithCancel(t.Context())
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/chat/completions",
		strings.NewReader(`{"stream":true,"messages":[{"role":"user","content":"wait"}]}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	cancel()
	_ = response.Body.Close()

	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("backend context was not canceled after client disconnect")
	}
}
