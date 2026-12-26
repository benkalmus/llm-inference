package chatserver

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func collectDataLines(body io.Reader) <-chan string {
	lines := make(chan string, 128)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(body)
		for scanner.Scan() {
			if data, found := strings.CutPrefix(scanner.Text(), "data: "); found {
				lines <- data
			}
		}
	}()
	return lines
}

func nextDataLine(t *testing.T, lines <-chan string, timeout time.Duration) string {
	t.Helper()
	select {
	case line, ok := <-lines:
		if !ok {
			t.Fatal("stream closed before expected data line")
		}
		return line
	case <-time.After(timeout):
		t.Fatal("timed out waiting for stream data line")
		return ""
	}
}

func contentFromDataLine(t *testing.T, line string) string {
	t.Helper()
	var chunk chunkPayload
	if err := json.Unmarshal([]byte(line), &chunk); err != nil {
		t.Fatalf("decode chunk %q: %v", line, err)
	}
	var content strings.Builder
	for _, choice := range chunk.Choices {
		content.WriteString(choice.Delta.Content)
	}
	return content.String()
}

func TestStreamSendsProgressBeforeFinalAnswer(t *testing.T) {
	backend := newStubBackend()
	release := make(chan struct{})
	backend.complete = func(ctx context.Context, _ []string) (string, error) {
		select {
		case <-release:
			return "Final answer.", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	service := NewService(backend, "omp", time.Hour)
	service.progressFirstDelay = 20 * time.Millisecond
	service.progressIntervalMin = 30 * time.Millisecond
	service.progressIntervalMax = 30 * time.Millisecond
	server := httptest.NewServer(service)
	t.Cleanup(server.Close)

	response := postJSON(t, server.URL+"/v1/chat/completions",
		`{"stream":true,"messages":[{"role":"user","content":"do the work"}]}`)
	defer response.Body.Close()
	lines := collectDataLines(response.Body)
	firstContent := contentFromDataLine(t, nextDataLine(t, lines, 2*time.Second))
	if firstContent != "Working on it."+progressFlushMarker+" " {
		t.Fatalf("first progress content = %q, want Working on it with flush marker", firstContent)
	}

	close(release)
	var combined strings.Builder
	combined.WriteString(firstContent)
	for line := range lines {
		if line == "[DONE]" {
			break
		}
		combined.WriteString(contentFromDataLine(t, line))
	}
	if !strings.HasSuffix(combined.String(), "Final answer.") {
		t.Fatalf("stream content = %q, want final answer last", combined.String())
	}
	if strings.Index(combined.String(), "Working on it.") > strings.Index(combined.String(), "Final answer.") {
		t.Fatalf("progress content appeared after final answer: %q", combined.String())
	}
}

func TestFastStreamOmitsProgress(t *testing.T) {
	backend := newStubBackend()
	backend.complete = func(context.Context, []string) (string, error) {
		return "Final spoken answer.", nil
	}
	service := NewService(backend, "omp", time.Second)
	service.progressFirstDelay = 200 * time.Millisecond
	server := httptest.NewServer(service)
	t.Cleanup(server.Close)

	response := postJSON(t, server.URL+"/v1/chat/completions",
		`{"stream":true,"messages":[{"role":"user","content":"quick"}]}`)
	defer response.Body.Close()
	var combined strings.Builder
	for _, line := range streamDataLines(t, response.Body) {
		if line == "[DONE]" {
			break
		}
		combined.WriteString(contentFromDataLine(t, line))
	}
	if combined.String() != "Final spoken answer." {
		t.Fatalf("stream content = %q, want only final answer", combined.String())
	}
}

func TestProgressSkipsNonChatRequests(t *testing.T) {
	tests := []struct {
		name string
		kind string
	}{
		{name: "skips-warmup", kind: "warmup"},
		{name: "skips-compaction", kind: "compaction"},
	}
	service := NewService(newStubBackend(), "omp", time.Second)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writer := &sseWriter{w: recorder, flusher: recorder}
			progress := &streamProgress{
				service: service,
				writer:  writer,
				request: Request{Kind: tt.kind, Model: "omp"},
				id:      "chatcmpl-test",
				created: 1,
			}
			stop := make(chan struct{})
			done := make(chan struct{})
			progress.run(t.Context(), func() {}, stop, done)
			<-done
			if recorder.Body.Len() != 0 {
				t.Fatalf("progress output = %q, want none for %s", recorder.Body.String(), tt.kind)
			}
		})
	}
}

func TestNextProgressDelayStaysInBounds(t *testing.T) {
	service := NewService(newStubBackend(), "omp", time.Second)
	minDelay := 15 * time.Second
	maxDelay := 22 * time.Second
	service.progressIntervalMin = minDelay
	service.progressIntervalMax = maxDelay
	for range 100 {
		delay := service.nextProgressDelay()
		if delay < minDelay || delay > maxDelay {
			t.Fatalf("nextProgressDelay() = %s, want [%s, %s]", delay, minDelay, maxDelay)
		}
	}
	service.progressIntervalMin = 5 * time.Second
	service.progressIntervalMax = 5 * time.Second
	if delay := service.nextProgressDelay(); delay != 5*time.Second {
		t.Fatalf("fixed nextProgressDelay() = %s, want 5s", delay)
	}
}
