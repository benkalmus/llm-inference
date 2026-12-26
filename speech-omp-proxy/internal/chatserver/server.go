package chatserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

const maxRequestBody = 4 << 20

// Backend runs Chat Completions turns on the persistent OMP session.
type Backend interface {
	Complete(ctx context.Context, users []string) (string, error)
	IsAlive() bool
}

// Service serves the Chat Completions adapter over HTTP.
type Service struct {
	backend             Backend
	defaultModel        string
	heartbeat           time.Duration
	progressFirstDelay  time.Duration
	progressIntervalMin time.Duration
	progressIntervalMax time.Duration
	logf                func(format string, args ...any)
}

// NewService creates a Chat Completions service.
func NewService(backend Backend, defaultModel string, heartbeat time.Duration) *Service {
	if defaultModel == "" {
		defaultModel = DefaultModelName
	}
	if heartbeat <= 0 {
		heartbeat = 5 * time.Second
	}
	return &Service{
		backend:             backend,
		defaultModel:        defaultModel,
		heartbeat:           heartbeat,
		progressFirstDelay:  defaultProgressFirstDelay,
		progressIntervalMin: defaultProgressIntervalMin,
		progressIntervalMax: defaultProgressIntervalMax,
		logf:                log.Printf,
	}
}

// Generate returns the assistant text for a classified request.
func (s *Service) Generate(ctx context.Context, request Request) (string, error) {
	if request.Kind == "warmup" {
		return WarmupReply, nil
	}
	if request.Kind == "compaction" {
		return localCompactionSummary(request.CompactionPrompt), nil
	}
	reply, err := s.backend.Complete(ctx, request.Users)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(reply)
	if trimmed == "" {
		return EmptyReply, nil
	}
	return trimmed, nil
}

func (s *Service) health() (int, map[string]any) {
	ready := s.backend.IsAlive()
	if ready {
		return http.StatusOK, map[string]any{"status": "ok", "omp": "ready"}
	}
	return http.StatusServiceUnavailable, map[string]any{"status": "degraded", "omp": "unavailable"}
}

func (s *Service) models() map[string]any {
	return map[string]any{
		"object": "list",
		"data": []any{
			map[string]any{
				"id":       s.defaultModel,
				"object":   "model",
				"created":  0,
				"owned_by": "omp",
			},
		},
	}
}

// ServeHTTP routes health, model listing, and Chat Completions requests.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if r.Method == http.MethodGet && path == "/health" {
		status, payload := s.health()
		writeJSON(w, status, payload)
		return
	}
	if r.Method == http.MethodGet && (path == "/v1/models" || path == "/v1/models/") {
		writeJSON(w, http.StatusOK, s.models())
		return
	}
	if r.Method == http.MethodPost && (path == "/v1/chat/completions" || path == "/v1/chat/completions/") {
		s.handleChat(w, r)
		return
	}
	writeError(w, http.StatusNotFound, "not found", "not_found_error")
}

func (s *Service) handleChat(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	if err != nil || len(body) == 0 {
		writeError(w, http.StatusBadRequest, "request body must be a JSON object", "invalid_request_error")
		return
	}
	if len(body) > maxRequestBody {
		writeError(w, http.StatusBadRequest, "request body is too large", "invalid_request_error")
		return
	}
	request, err := parseRequest(body, s.defaultModel)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error")
		return
	}
	if request.Stream {
		s.handleStream(w, r, request)
		return
	}
	s.handleNonStream(w, r, request)
}

func (s *Service) handleNonStream(w http.ResponseWriter, r *http.Request, request Request) {
	text, err := s.Generate(r.Context(), request)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		writeError(w, http.StatusBadGateway, err.Error(), "server_error")
		return
	}
	writeJSON(w, http.StatusOK, buildCompletion(text, request.Model))
}

func (s *Service) handleStream(w http.ResponseWriter, r *http.Request, request Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming is not supported", "server_error")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	writer := &sseWriter{w: w, flusher: flusher}
	streamID := completionID()
	created := time.Now().Unix()
	stopKeepalive := make(chan struct{})
	keepaliveDone := make(chan struct{})
	go s.keepalive(ctx, cancel, writer, stopKeepalive, keepaliveDone)
	stopProgress := make(chan struct{})
	progressDone := make(chan struct{})
	progress := &streamProgress{service: s, writer: writer, request: request, id: streamID, created: created}
	go progress.run(ctx, cancel, stopProgress, progressDone)

	text, err := s.Generate(ctx, request)
	close(stopKeepalive)
	close(stopProgress)
	<-keepaliveDone
	<-progressDone

	if err != nil {
		if ctx.Err() != nil {
			return
		}
		writeStreamError(writer, err.Error())
		return
	}
	for _, chunk := range buildStreamChunksFor(streamID, created, text, request.Model, request.IncludeUsage) {
		if writeErr := writeSSEChunk(writer, chunk); writeErr != nil {
			return
		}
	}
	_ = writer.write([]byte("data: [DONE]\n\n"))
}

func (s *Service) keepalive(
	ctx context.Context,
	cancel context.CancelFunc,
	writer *sseWriter,
	stop <-chan struct{},
	done chan<- struct{},
) {
	defer close(done)
	ticker := time.NewTicker(s.heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := writer.write([]byte(": keepalive\n\n")); err != nil {
				cancel()
				return
			}
		}
	}
}

func writeSSEChunk(writer *sseWriter, chunk chunkPayload) error {
	encoded, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	return writer.write(append(append([]byte("data: "), encoded...), '\n', '\n'))
}

func writeStreamError(writer *sseWriter, message string) {
	encoded, err := json.Marshal(map[string]any{
		"error": map[string]any{"message": message, "type": "server_error"},
	})
	if err != nil {
		return
	}
	_ = writer.write(append(append([]byte("data: "), encoded...), '\n', '\n'))
	_ = writer.write([]byte("data: [DONE]\n\n"))
}

type sseWriter struct {
	mu      sync.Mutex
	w       io.Writer
	flusher http.Flusher
}

func (w *sseWriter) write(payload []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := w.w.Write(payload); err != nil {
		return err
	}
	w.flusher.Flush()
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, message string, errorType string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": message, "type": errorType},
	})
}
