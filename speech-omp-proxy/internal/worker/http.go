package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"speech-omp-proxy/internal/omprpc"
)

const maxRequestBody = 1 << 20

type createTaskRequest struct {
	ChatID string `json:"chat_id"`
	Prompt string `json:"prompt"`
}

type steerRequest struct {
	Message string `json:"message"`
}

// ServeHTTP routes the worker HTTP API.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == "/health":
		s.handleHealth(w, r)
	case path == "/v1/tasks" || strings.HasPrefix(path, "/v1/tasks/"):
		s.routeTasks(w, r, path)
	case path == "/v1/voice/turns":
		s.handleVoiceTurns(w, r)
	case path == "/v1/voice/search":
		s.handleVoiceSearch(w, r)
	case path == "/v1/sessions" || strings.HasPrefix(path, "/v1/sessions/"):
		s.routeSessions(w, r, path)
	case strings.HasPrefix(path, "/v1/dialogs/"):
		s.handleDialogAnswer(w, r, strings.TrimPrefix(path, "/v1/dialogs/"))
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

// handleHealth answers the liveness probe.
func (s *Service) handleHealth(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// routeTasks dispatches the task collection and per-task routes.
func (s *Service) routeTasks(w http.ResponseWriter, r *http.Request, path string) {
	if path == "/v1/tasks" {
		if r.Method == http.MethodGet {
			s.handleLatestTask(w, r)
			return
		}
		if !requireMethod(w, r, http.MethodPost) {
			return
		}
		s.handleCreate(w, r)
		return
	}
	s.handleTaskRoute(w, r, strings.TrimPrefix(path, "/v1/tasks/"))
}

// handleLatestTask returns the most recent task for a chat, for callers that
// lost their task id after a reconnect.
func (s *Service) handleLatestTask(w http.ResponseWriter, r *http.Request) {
	chatID := r.URL.Query().Get("chat_id")
	if chatID == "" {
		writeError(w, http.StatusBadRequest, "chat_id is required")
		return
	}
	task, ok := s.LatestTaskForChat(chatID)
	if !ok {
		writeError(w, http.StatusNotFound, ErrNotFound.Error())
		return
	}
	writeJSON(w, http.StatusOK, task)
}

// routeSessions dispatches the session list and mutation routes.
func (s *Service) routeSessions(w http.ResponseWriter, r *http.Request, path string) {
	switch path {
	case "/v1/sessions":
		s.handleSessions(w, r)
	case "/v1/sessions/new":
		s.handleSessionNew(w, r)
	case "/v1/sessions/switch":
		s.handleSessionSwitch(w, r)
	case "/v1/sessions/swap":
		s.handleSessionSwap(w, r)
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

type dialogAnswerRequest struct {
	Cancelled bool   `json:"cancelled"`
	Value     string `json:"value"`
}

// handleDialogAnswer delivers the user's answer to a pending OMP dialog.
func (s *Service) handleDialogAnswer(w http.ResponseWriter, r *http.Request, requestID string) {
	if requestID == "" {
		writeError(w, http.StatusBadRequest, "missing dialog id")
		return
	}
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req dialogAnswerRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	dialogs := s.dialogs
	s.mu.Unlock()
	if dialogs == nil {
		writeError(w, http.StatusServiceUnavailable, "dialog coordinator disabled")
		return
	}
	resp := omprpc.UIDialogResponse{Cancelled: req.Cancelled, Value: req.Value}
	if !dialogs.Answer(requestID, resp) {
		writeError(w, http.StatusNotFound, "no pending dialog with that id")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type voiceTurnRequest struct {
	ChatID string `json:"chat_id"`
	Role   string `json:"role"`
	Text   string `json:"text"`
}

func (s *Service) handleVoiceTurnsPost(w http.ResponseWriter, r *http.Request) {
	var req voiceTurnRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.voice.Append(req.ChatID, req.Role, req.Text); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "ok"})
}

func (s *Service) handleVoiceTurnsDelete(w http.ResponseWriter, r *http.Request) {
	chatID := r.URL.Query().Get("chat_id")
	if chatID == "" {
		writeError(w, http.StatusBadRequest, "chat_id is required")
		return
	}
	if err := s.voice.Clear(chatID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "chat_id": chatID})
}

// handleVoiceTurns serves the voice chat store: POST appends a spoken turn,
// GET returns the most recent turns for a chat, DELETE clears all turns for a chat.
func (s *Service) handleVoiceTurns(w http.ResponseWriter, r *http.Request) {
	if s.voice == nil {
		writeError(w, http.StatusServiceUnavailable, "voice store disabled")
		return
	}
	switch r.Method {
	case http.MethodPost:
		s.handleVoiceTurnsPost(w, r)
	case http.MethodGet:
		chatID := r.URL.Query().Get("chat_id")
		limit := 10
		if raw := r.URL.Query().Get("limit"); raw != "" {
			var err error
			limit, err = strconv.Atoi(raw)
			if err != nil || limit <= 0 {
				writeError(w, http.StatusBadRequest, "limit must be a positive integer")
				return
			}
		}
		turns, err := s.voice.Recent(chatID, limit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"chat_id": chatID, "turns": turns})
	case http.MethodDelete:
		s.handleVoiceTurnsDelete(w, r)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleVoiceSearch searches the voice store for turns matching a query.
func (s *Service) handleVoiceSearch(w http.ResponseWriter, r *http.Request) {
	if s.voice == nil {
		writeError(w, http.StatusServiceUnavailable, "voice store disabled")
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	query := r.URL.Query().Get("q")
	chatID := r.URL.Query().Get("chat_id")
	limit := 10
	if raw := r.URL.Query().Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil || limit <= 0 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
	}
	turns, err := s.voice.Search(query, chatID, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"query": query, "turns": turns})
}

// handleSessions lists the chat-to-OMP-session mapping.
func (s *Service) handleSessions(w http.ResponseWriter, r *http.Request) {
	if s.sessions == nil {
		writeError(w, http.StatusServiceUnavailable, "session store disabled")
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": s.sessions.All()})
}

type sessionNewRequest struct {
	ChatID string `json:"chat_id"`
}

// handleSessionNew mints a fresh OMP session for a chat, replacing its mapping.
func (s *Service) handleSessionNew(w http.ResponseWriter, r *http.Request) {
	if s.sessions == nil {
		writeError(w, http.StatusServiceUnavailable, "session store disabled")
		return
	}
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req sessionNewRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	id, err := s.sessions.New(req.ChatID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"chat_id": req.ChatID, "session_id": id})
}

type sessionSwitchRequest struct {
	ChatID    string `json:"chat_id"`
	SessionID string `json:"session_id"`
}

// handleSessionSwitch points a chat at another saved OMP session.
func (s *Service) handleSessionSwitch(w http.ResponseWriter, r *http.Request) {
	if s.sessions == nil {
		writeError(w, http.StatusServiceUnavailable, "session store disabled")
		return
	}
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req sessionSwitchRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.sessions.Switch(req.ChatID, req.SessionID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"chat_id": req.ChatID, "session_id": req.SessionID})
}

type sessionSwapRequest struct {
	ChatIDA string `json:"chat_id_a"`
	ChatIDB string `json:"chat_id_b"`
}

// handleSessionSwap exchanges the session mappings of two chats.
func (s *Service) handleSessionSwap(w http.ResponseWriter, r *http.Request) {
	if s.sessions == nil {
		writeError(w, http.StatusServiceUnavailable, "session store disabled")
		return
	}
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req sessionSwapRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.sessions.Swap(req.ChatIDA, req.ChatIDB); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"chat_id_a": req.ChatIDA, "chat_id_b": req.ChatIDB})
}

func (s *Service) handleTaskRoute(w http.ResponseWriter, r *http.Request, rest string) {
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	id := parts[0]
	if len(parts) == 1 {
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		s.handleGet(w, id)
		return
	}
	if len(parts) != 2 {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	s.routeTaskAction(w, r, id, parts[1])
}

func (s *Service) routeTaskAction(w http.ResponseWriter, r *http.Request, id, action string) {
	switch action {
	case "events":
		if requireMethod(w, r, http.MethodGet) {
			s.handleEvents(w, r, id)
		}
	case "cancel":
		if requireMethod(w, r, http.MethodPost) {
			s.handleCancel(w, id)
		}
	case "steer":
		if requireMethod(w, r, http.MethodPost) {
			s.handleSteer(w, r, id)
		}
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	return false
}

func (s *Service) handleCreate(w http.ResponseWriter, r *http.Request) {
	var request createTaskRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	task, err := s.CreateTask(request.ChatID, request.Prompt)
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalid):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, ErrClosed):
			writeError(w, http.StatusServiceUnavailable, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusAccepted, task)
}

func (s *Service) handleGet(w http.ResponseWriter, id string) {
	task, ok := s.GetTask(id)
	if !ok {
		writeError(w, http.StatusNotFound, ErrNotFound.Error())
		return
	}
	writeJSON(w, http.StatusOK, task)
}

func (s *Service) handleCancel(w http.ResponseWriter, id string) {
	task, err := s.CancelTask(id)
	if err != nil {
		switch {
		case errors.Is(err, ErrNotFound):
			writeError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, ErrConflict):
			writeError(w, http.StatusConflict, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, task)
}

func (s *Service) handleSteer(w http.ResponseWriter, r *http.Request, id string) {
	var request steerRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	accepted, err := s.SteerTask(r.Context(), id, request.Message)
	if err != nil {
		switch {
		case errors.Is(err, ErrNotFound):
			writeError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, ErrConflict):
			writeError(w, http.StatusConflict, err.Error())
		case errors.Is(err, ErrInvalid):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"accepted": accepted})
}

func (s *Service) handleEvents(w http.ResponseWriter, r *http.Request, id string) {
	stream, ok := s.streamState(id)
	if !ok {
		writeError(w, http.StatusNotFound, ErrNotFound.Error())
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming is not supported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	if err := writeSSE(w, flusher, stream.event); err != nil {
		return
	}
	if stream.terminal {
		return
	}
	s.followEvents(w, r, flusher, id, stream.index, stream.notify)
}

func (s *Service) followEvents(
	w http.ResponseWriter,
	r *http.Request,
	flusher http.Flusher,
	id string,
	index int,
	notify <-chan struct{},
) {
	for {
		select {
		case <-r.Context().Done():
			return
		case <-notify:
		}
		events, nextIndex, nextNotify, terminal, found := s.eventsAfter(id, index)
		if !found || !writeEvents(w, flusher, events) {
			return
		}
		index = nextIndex
		notify = nextNotify
		if terminal {
			return
		}
	}
}

func writeEvents(w http.ResponseWriter, flusher http.Flusher, events []Event) bool {
	for _, event := range events {
		if err := writeSSE(w, flusher, event); err != nil {
			return false
		}
	}
	return true
}

func writeSSE(w http.ResponseWriter, flusher http.Flusher, event Event) error {
	encoded, err := json.Marshal(event.Task)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Kind, encoded); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

func decodeJSON(r *http.Request, target any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	if err != nil {
		return errors.New("could not read request body")
	}
	if len(body) == 0 {
		return errors.New("request body must be a JSON object")
	}
	if len(body) > maxRequestBody {
		return errors.New("request body is too large")
	}
	if err := json.Unmarshal(body, target); err != nil {
		return errors.New("request body must be valid JSON")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
