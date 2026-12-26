package chatserver

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const (
	DefaultModelName   = "omp"
	WarmupSystemPrompt = "You are a helpful assistant"
	WarmupUserMessage  = "Hello"
	WarmupReply        = "Hello!"
	EmptyReply         = "Done."
	compactionMarker   = "conversation memory compressor"
	compactionStart    = "--- CONVERSATION START ---"
	compactionEnd      = "--- CONVERSATION END ---"
)

// RequestError marks an invalid Chat Completions request.
type RequestError struct {
	Message string
}

func (e *RequestError) Error() string { return e.Message }

// Request is a validated and classified Chat Completions payload.
type Request struct {
	Model            string
	Stream           bool
	IncludeUsage     bool
	Kind             string
	Users            []string
	CompactionPrompt string
}

func parseRequest(raw []byte, defaultModel string) (Request, error) {
	payload, err := decodePayload(raw)
	if err != nil {
		return Request{}, err
	}
	messages, err := parseMessages(payload)
	if err != nil {
		return Request{}, err
	}
	model := stringValue(payload, "model")
	if strings.TrimSpace(model) == "" {
		model = defaultModel
	}
	stream, ok := payload["stream"].(bool)
	if !ok {
		stream = false
	}
	includeUsage := includeUsageRequested(payload)
	if !stream && isWarmupRequest(messages) {
		return Request{Model: model, Stream: stream, IncludeUsage: includeUsage, Kind: "warmup"}, nil
	}
	if strings.Contains(strings.ToLower(systemText(messages)), compactionMarker) {
		return Request{
			Model:            model,
			Stream:           stream,
			IncludeUsage:     includeUsage,
			Kind:             "compaction",
			CompactionPrompt: strings.Join(messageTexts(messages, "user"), "\n\n"),
		}, nil
	}
	users := messageTexts(messages, "user")
	if len(users) == 0 {
		return Request{}, &RequestError{Message: "messages must include a non-empty user message"}
	}
	return Request{
		Model:        model,
		Stream:       stream,
		IncludeUsage: includeUsage,
		Kind:         "chat",
		Users:        users,
	}, nil
}

func decodePayload(raw []byte) (map[string]any, error) {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, &RequestError{Message: fmt.Sprintf("request body is not valid JSON: %v", err)}
	}
	if payload == nil {
		return nil, &RequestError{Message: "request body must be a JSON object"}
	}
	return payload, nil
}

func parseMessages(payload map[string]any) ([]any, error) {
	rawMessages, ok := payload["messages"]
	if !ok {
		return nil, &RequestError{Message: "messages must be a non-empty list"}
	}
	messages, ok := rawMessages.([]any)
	if !ok || len(messages) == 0 {
		return nil, &RequestError{Message: "messages must be a non-empty list"}
	}
	return messages, nil
}

func stringValue(payload map[string]any, key string) string {
	value, ok := payload[key].(string)
	if !ok {
		return ""
	}
	return value
}

func includeUsageRequested(payload map[string]any) bool {
	options, ok := payload["stream_options"].(map[string]any)
	if !ok {
		return false
	}
	include, ok := options["include_usage"].(bool)
	return ok && include
}

func contentText(content any) string {
	switch value := content.(type) {
	case string:
		return value
	case []any:
		return textParts(value)
	default:
		return ""
	}
}

func textParts(parts []any) string {
	var texts []string
	for _, rawPart := range parts {
		part, ok := rawPart.(map[string]any)
		if !ok {
			continue
		}
		partType, ok := part["type"].(string)
		if !ok || (partType != "text" && partType != "input_text" && partType != "output_text") {
			continue
		}
		text, ok := part["text"].(string)
		if ok {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, "\n")
}

func messageTexts(messages []any, role string) []string {
	var texts []string
	for _, rawMessage := range messages {
		message, ok := rawMessage.(map[string]any)
		if !ok {
			continue
		}
		messageRole, ok := message["role"].(string)
		if !ok || messageRole != role {
			continue
		}
		text := strings.TrimSpace(contentText(message["content"]))
		if text != "" {
			texts = append(texts, text)
		}
	}
	return texts
}

func systemText(messages []any) string {
	parts := append(messageTexts(messages, "system"), messageTexts(messages, "developer")...)
	return strings.Join(parts, "\n")
}

func isWarmupRequest(messages []any) bool {
	if len(messages) != 2 {
		return false
	}
	first, okFirst := messages[0].(map[string]any)
	second, okSecond := messages[1].(map[string]any)
	if !okFirst || !okSecond {
		return false
	}
	firstRole, ok := first["role"].(string)
	if !ok || (firstRole != "system" && firstRole != "developer") {
		return false
	}
	secondRole, ok := second["role"].(string)
	if !ok || secondRole != "user" {
		return false
	}
	return strings.TrimSpace(contentText(first["content"])) == WarmupSystemPrompt &&
		strings.TrimSpace(contentText(second["content"])) == WarmupUserMessage
}

func transcriptBody(prompt string) string {
	start := strings.Index(prompt, compactionStart)
	if start == -1 {
		return prompt
	}
	start += len(compactionStart)
	end := strings.Index(prompt[start:], compactionEnd)
	if end == -1 {
		return prompt[start:]
	}
	return prompt[start : start+end]
}

func localCompactionSummary(prompt string) string {
	var userLines, assistantLines []string
	for _, raw := range strings.Split(transcriptBody(prompt), "\n") {
		line := strings.TrimSpace(raw)
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "user:") {
			userLines = append(userLines, strings.TrimSpace(line[len("user:"):]))
		} else if strings.HasPrefix(lower, "assistant:") {
			assistantLines = append(assistantLines, strings.TrimSpace(line[len("assistant:"):]))
		}
	}
	summary := struct {
		UserSummary      string `json:"user_summary"`
		AssistantSummary string `json:"assistant_summary"`
	}{
		UserSummary:      clipTranscript(userLines, "No user messages were recorded."),
		AssistantSummary: clipTranscript(assistantLines, "No assistant messages were recorded."),
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		return `{"user_summary":"No user messages were recorded.","assistant_summary":"No assistant messages were recorded."}`
	}
	return string(encoded)
}

func clipTranscript(lines []string, fallback string) string {
	var parts []string
	for _, line := range lines {
		if line != "" {
			parts = append(parts, line)
		}
	}
	text := strings.TrimSpace(strings.Join(parts, " "))
	if text == "" {
		return fallback
	}
	const maxLength = 2000
	if len(text) > maxLength {
		return text[len(text)-maxLength:]
	}
	return text
}

type completionPayload struct {
	ID      string             `json:"id"`
	Object  string             `json:"object"`
	Created int64              `json:"created"`
	Model   string             `json:"model"`
	Choices []completionChoice `json:"choices"`
	Usage   usagePayload       `json:"usage"`
}

type completionChoice struct {
	Index        int               `json:"index"`
	Message      completionMessage `json:"message"`
	FinishReason string            `json:"finish_reason"`
}

type completionMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type usagePayload struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type chunkPayload struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []chunkChoice `json:"choices"`
	Usage   *usagePayload `json:"usage,omitempty"`
}

type chunkChoice struct {
	Index        int        `json:"index"`
	Delta        chunkDelta `json:"delta"`
	FinishReason *string    `json:"finish_reason"`
}

type chunkDelta struct {
	Role    string `json:"role,omitempty"`
	Content string `json:"content,omitempty"`
}

func completionID() string {
	return fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
}

func buildCompletion(text string, model string) completionPayload {
	return completionPayload{
		ID:      completionID(),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   model,
		Choices: []completionChoice{{
			Index:        0,
			Message:      completionMessage{Role: "assistant", Content: text},
			FinishReason: "stop",
		}},
		Usage: usagePayload{},
	}
}

func buildStreamChunksFor(id string, created int64, text string, model string, includeUsage bool) []chunkPayload {
	stop := "stop"
	chunks := []chunkPayload{
		{
			ID: id, Object: "chat.completion.chunk", Created: created, Model: model,
			Choices: []chunkChoice{{Index: 0, Delta: chunkDelta{Role: "assistant"}}},
		},
		{
			ID: id, Object: "chat.completion.chunk", Created: created, Model: model,
			Choices: []chunkChoice{{Index: 0, Delta: chunkDelta{Content: text}}},
		},
		{
			ID: id, Object: "chat.completion.chunk", Created: created, Model: model,
			Choices: []chunkChoice{{Index: 0, Delta: chunkDelta{}, FinishReason: &stop}},
		},
	}
	if includeUsage {
		usage := usagePayload{}
		chunks = append(chunks, chunkPayload{
			ID: id, Object: "chat.completion.chunk", Created: created, Model: model,
			Choices: []chunkChoice{}, Usage: &usage,
		})
	}
	return chunks
}

func buildContentDeltaChunk(id string, created int64, model string, content string) chunkPayload {
	return chunkPayload{
		ID:      id,
		Object:  "chat.completion.chunk",
		Created: created,
		Model:   model,
		Choices: []chunkChoice{{Index: 0, Delta: chunkDelta{Content: content}}},
	}
}
