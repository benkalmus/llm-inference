package omprpc

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestFakeOMPProcess(t *testing.T) {
	if os.Getenv("FAKE_OMP_CHILD") != "1" {
		return
	}
	runFakeOMP()
	os.Exit(0)
}

type fakeRun struct {
	id      string
	message string
}

type fakePeer struct {
	out    *bufio.Writer
	chunk  bool
	active *fakeRun
	timer  *time.Timer
	timerC <-chan time.Time
}

func runFakeOMP() {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1024), 1<<20)
	frames := make(chan map[string]any)
	go readFakeFrames(scanner, frames)
	peer := &fakePeer{
		out:   bufio.NewWriter(os.Stdout),
		chunk: os.Getenv("FAKE_OMP_CHUNK") == "1",
	}
	peer.emit(map[string]any{
		"type":                      "ready",
		"protocolVersion":           1,
		"supportedProtocolVersions": []any{1, 2},
	})
	for {
		select {
		case frame, ok := <-frames:
			if !ok {
				return
			}
			peer.handleFrame(frame)
		case <-peer.timerC:
			peer.handleTimeout()
		}
	}
}

func readFakeFrames(scanner *bufio.Scanner, frames chan<- map[string]any) {
	defer close(frames)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil || frame == nil {
			continue
		}
		frames <- frame
	}
}

func (p *fakePeer) emit(frame map[string]any) {
	if p.chunk && (frameType(frame) == "message_end" || frameType(frame) == "prompt_result") {
		p.emitChunked(frame)
		return
	}
	encoded, err := json.Marshal(frame)
	if err != nil {
		return
	}
	_, _ = p.out.Write(append(encoded, '\n'))
	_ = p.out.Flush()
}

func (p *fakePeer) emitChunked(frame map[string]any) {
	payload, err := json.Marshal(frame)
	if err != nil {
		return
	}
	count := (len(payload) + 47) / 48
	for index := range count {
		end := min((index+1)*48, len(payload))
		piece := base64.StdEncoding.EncodeToString(payload[index*48 : end])
		p.emit(map[string]any{
			"type":       "rpc_chunk",
			"chunkId":    "chunk-1",
			"index":      index,
			"count":      count,
			"byteLength": len(payload),
			"data":       piece,
		})
	}
}

func (p *fakePeer) respond(id any, command string, success bool, data any, message string) {
	frame := map[string]any{"type": "response", "id": id, "command": command, "success": success}
	if data != nil {
		frame["data"] = data
	}
	if message != "" {
		frame["error"] = message
	}
	p.emit(frame)
}

func (p *fakePeer) handleFrame(frame map[string]any) {
	kind := frameType(frame)
	id := frame["id"]
	switch kind {
	case "negotiate_protocol":
		p.respond(id, kind, true, map[string]any{"protocolVersion": 2}, "")
	case "prompt":
		p.startPrompt(id, stringField(frame, "message"))
	case "steer":
		message := stringField(frame, "message")
		p.respond(id, kind, true, nil, "")
		if p.active != nil {
			p.finishCurrent("Steered: "+message+".", "completed")
		}
	case "abort":
		p.respond(id, kind, true, map[string]any{}, "")
		if p.active != nil {
			p.finishCurrent("", "aborted")
		}
	case "extension_ui_response":
		if p.active != nil && p.active.message == "confirm" {
			p.emitAssistantText("Dialog cancelled.")
			p.finishCurrent("", "completed")
		}
	}
}

func (p *fakePeer) startPrompt(id any, message string) {
	if p.active != nil {
		p.respond(id, "prompt", false, nil, "busy")
		return
	}
	p.respond(id, "prompt", true, map[string]any{"agentInvoked": true}, "")
	runID, ok := id.(string)
	if !ok {
		runID = ""
	}
	switch message {
	case "crash":
		os.Exit(3)
	case "error":
		p.emit(map[string]any{
			"type": "prompt_result", "id": runID, "status": "error",
			"agentInvoked": true, "sessionSettled": true,
			"error": map[string]any{"message": "provider exploded"},
		})
	case "only-tool":
		p.active = &fakeRun{id: runID, message: message}
		p.emit(map[string]any{
			"type": "message_end", "messageId": "msg-tool",
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "SECRET_THINKING"},
					map[string]any{"type": "toolCall", "id": "call-1", "name": "bash"},
				},
			},
		})
		p.finishCurrent("", "completed")
	case "confirm":
		p.active = &fakeRun{id: runID, message: message}
		p.emit(map[string]any{
			"type": "extension_ui_request", "id": "ui-1", "method": "confirm",
			"title": "Confirm", "message": "Proceed?",
		})
		p.startTimer(2 * time.Second)
	case "slow", "steerable":
		p.active = &fakeRun{id: runID, message: message}
		p.startTimer(2 * time.Second)
	default:
		p.active = &fakeRun{id: runID, message: message}
		p.emitAssistantText("Final spoken answer.")
		p.finishCurrent("", "completed")
	}
}

func stringField(frame map[string]any, key string) string {
	value, ok := frame[key].(string)
	if !ok {
		return ""
	}
	return value
}

func (p *fakePeer) startTimer(duration time.Duration) {
	p.timer = time.NewTimer(duration)
	p.timerC = p.timer.C
}

func (p *fakePeer) stopTimer() {
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	p.timerC = nil
}

func (p *fakePeer) handleTimeout() {
	if p.active == nil {
		p.stopTimer()
		return
	}
	switch p.active.message {
	case "slow":
		p.finishCurrent("Slow done.", "completed")
	case "steerable":
		p.finishCurrent("Steered: none.", "completed")
	case "confirm":
		p.emit(map[string]any{
			"type": "prompt_result", "id": p.active.id, "status": "error",
			"agentInvoked": true, "sessionSettled": true,
			"error": map[string]any{"message": "dialog was not cancelled"},
		})
		p.active = nil
		p.stopTimer()
	}
}

func (p *fakePeer) emitAssistantText(text string) {
	p.emit(map[string]any{
		"type": "message_end", "messageId": "msg-assistant",
		"message": map[string]any{
			"role": "assistant",
			"content": []any{
				map[string]any{"type": "thinking", "thinking": "SECRET_FINAL_THINKING"},
				map[string]any{"type": "text", "text": text},
			},
		},
	})
}

func (p *fakePeer) finishCurrent(assistantText string, status string) {
	if p.active == nil {
		return
	}
	if assistantText != "" {
		p.emitAssistantText(assistantText)
	}
	p.emit(map[string]any{
		"type": "agent_end", "messages": []any{}, "isTerminal": true, "yielded": true,
	})
	p.emit(map[string]any{
		"type": "prompt_result", "id": p.active.id, "status": status,
		"agentInvoked": true, "sessionSettled": true,
	})
	p.active = nil
	p.stopTimer()
}

func fixtureCommand() []string {
	return []string{os.Args[0], "-test.run=^TestFakeOMPProcess$"}
}

func startFixture(t *testing.T, chunked bool) *Process {
	t.Helper()
	t.Setenv("FAKE_OMP_CHILD", "1")
	if chunked {
		t.Setenv("FAKE_OMP_CHUNK", "1")
	}
	process := NewProcess(Options{
		Command:        fixtureCommand(),
		StartTimeout:   5 * time.Second,
		CommandTimeout: 5 * time.Second,
		AbortTimeout:   2 * time.Second,
		Logf:           func(string, ...any) {},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := process.Start(ctx); err != nil {
		t.Fatalf("start fixture: %v", err)
	}
	t.Cleanup(func() { _ = process.Close() })
	return process
}

func TestExtractAssistantText(t *testing.T) {
	tests := []struct {
		name        string
		message     map[string]any
		wantText    string
		wantPresent bool
	}{
		{
			name: "keeps-only-text-blocks",
			message: map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "hidden"},
					map[string]any{"type": "text", "text": "Visible "},
					map[string]any{"type": "toolCall", "name": "bash"},
					map[string]any{"type": "text", "text": "answer."},
				},
			},
			wantText:    "Visible answer.",
			wantPresent: true,
		},
		{
			name:        "rejects-tool-only-assistant",
			message:     map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "toolCall"}}},
			wantPresent: false,
		},
		{
			name:        "rejects-other-role",
			message:     map[string]any{"role": "toolResult", "content": "secret"},
			wantPresent: false,
		},
		{
			name:        "accepts-string-content",
			message:     map[string]any{"role": "assistant", "content": "  hello  "},
			wantText:    "  hello  ",
			wantPresent: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text, present := extractAssistantText(tt.message)
			if present != tt.wantPresent || text != tt.wantText {
				t.Fatalf("extractAssistantText() = (%q, %v), want (%q, %v)", text, present, tt.wantText, tt.wantPresent)
			}
		})
	}
}

func TestPromptReturnsFinalAssistantText(t *testing.T) {
	process := startFixture(t, false)

	reply, err := process.Prompt(t.Context(), "hello")

	if err != nil {
		t.Fatalf("Prompt() error = %v", err)
	}
	if reply != "Final spoken answer." {
		t.Fatalf("Prompt() = %q, want %q", reply, "Final spoken answer.")
	}
	if !process.IsAlive() {
		t.Fatal("process should remain alive")
	}
}

func TestPromptReturnsEmptyForToolOnlyReply(t *testing.T) {
	process := startFixture(t, false)

	reply, err := process.Prompt(t.Context(), "only-tool")

	if err != nil {
		t.Fatalf("Prompt() error = %v", err)
	}
	if reply != "" {
		t.Fatalf("Prompt() = %q, want empty", reply)
	}
}

func TestPromptReassemblesChunkedFrames(t *testing.T) {
	process := startFixture(t, true)

	reply, err := process.Prompt(t.Context(), "hello")

	if err != nil {
		t.Fatalf("Prompt() error = %v", err)
	}
	if reply != "Final spoken answer." {
		t.Fatalf("Prompt() = %q, want %q", reply, "Final spoken answer.")
	}
	if !process.IsAlive() {
		t.Fatal("process should remain alive after chunked protocol")
	}
}

func TestPromptCancelsInteractiveDialog(t *testing.T) {
	process := startFixture(t, false)

	reply, err := process.Prompt(t.Context(), "confirm")

	if err != nil {
		t.Fatalf("Prompt() error = %v", err)
	}
	if reply != "Dialog cancelled." {
		t.Fatalf("Prompt() = %q, want %q", reply, "Dialog cancelled.")
	}
}

func TestPromptErrorKeepsProcessAlive(t *testing.T) {
	process := startFixture(t, false)

	_, err := process.Prompt(t.Context(), "error")
	var promptErr *PromptError
	if !errors.As(err, &promptErr) || !strings.Contains(err.Error(), "provider exploded") {
		t.Fatalf("Prompt() error = %v, want PromptError", err)
	}
	reply, nextErr := process.Prompt(t.Context(), "hello")
	if nextErr != nil || reply != "Final spoken answer." {
		t.Fatalf("next Prompt() = (%q, %v), want final spoken answer", reply, nextErr)
	}
}

func TestPromptContextCancelAbortsSlowPrompt(t *testing.T) {
	process := startFixture(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := process.Prompt(ctx, "slow")
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Prompt() error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for aborted prompt")
	}
	if !process.IsAlive() {
		t.Fatal("process should remain alive after abort")
	}
	reply, err := process.Prompt(t.Context(), "hello")
	if err != nil || reply != "Final spoken answer." {
		t.Fatalf("next Prompt() = (%q, %v), want final spoken answer", reply, err)
	}
}

func TestSteerDuringActivePrompt(t *testing.T) {
	process := startFixture(t, false)
	done := make(chan struct {
		reply string
		err   error
	}, 1)
	go func() {
		reply, err := process.Prompt(t.Context(), "steerable")
		done <- struct {
			reply string
			err   error
		}{reply: reply, err: err}
	}()
	time.Sleep(100 * time.Millisecond)

	if err := process.Steer(t.Context(), "also check the logs"); err != nil {
		t.Fatalf("Steer() error = %v", err)
	}
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatalf("Prompt() error = %v", result.err)
		}
		if result.reply != "Steered: also check the logs." {
			t.Fatalf("Prompt() = %q, want steered answer", result.reply)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for steered prompt")
	}
}

func TestPromptProcessExitReportsProcessError(t *testing.T) {
	process := startFixture(t, false)

	_, err := process.Prompt(t.Context(), "crash")

	if !errors.Is(err, ErrProcess) {
		t.Fatalf("Prompt() error = %v, want ErrProcess", err)
	}
	if process.IsAlive() {
		t.Fatal("process should not be alive after crash")
	}
}

func TestChunkDecoderRejectsOutOfOrderRun(t *testing.T) {
	decoder := &ChunkDecoder{}

	_, err := decoder.Push(map[string]any{
		"type": "rpc_chunk", "chunkId": "c1", "index": 1, "count": 2,
		"byteLength": 2, "data": base64.StdEncoding.EncodeToString([]byte("{}")),
	})

	if err == nil {
		t.Fatal("Push() error = nil, want out-of-order error")
	}
}
