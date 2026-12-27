package omprpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	defaultStartTimeout   = 30 * time.Second
	defaultCommandTimeout = 10 * time.Second
	defaultAbortTimeout   = 5 * time.Second
)

var (
	ErrProcess = errors.New("omp rpc process error")
	ErrAborted = errors.New("omp prompt aborted")
)

var passiveUIMethods = map[string]struct{}{
	"notify":          {},
	"setStatus":       {},
	"setWidget":       {},
	"setTitle":        {},
	"set_editor_text": {},
	"open_url":        {},
	"cancel":          {},
}

// ProcessError reports process startup, exit, timeout, or broken-pipe failures.
type ProcessError struct {
	Message string
}

func (e *ProcessError) Error() string { return e.Message }
func (e *ProcessError) Unwrap() error { return ErrProcess }

// PromptError reports an OMP prompt result with status "error".
type PromptError struct {
	Message string
}

func (e *PromptError) Error() string { return e.Message }

// UIDialog is one interactive OMP request that needs a user answer (confirm,
// select, input, and similar non-passive dialogs).
type UIDialog struct {
	Method  string         `json:"method"`
	ID      string         `json:"id"`
	Prompt  string         `json:"prompt,omitempty"`
	Options []string       `json:"options,omitempty"`
	Payload map[string]any `json:"-"`
}

// UIDialogResponse is the user's answer to a UIDialog.
type UIDialogResponse struct {
	Cancelled bool   `json:"cancelled"`
	Value     string `json:"value,omitempty"`
}

// Options configures one OMP RPC subprocess.
type Options struct {
	Command        []string
	Dir            string
	Env            []string
	StartTimeout   time.Duration
	CommandTimeout time.Duration
	AbortTimeout   time.Duration
	Logf           func(format string, args ...any)
	// DialogHandler answers interactive OMP dialogs. When nil, non-passive
	// dialogs are cancelled as before.
	DialogHandler func(dialog *UIDialog) (UIDialogResponse, error)
}

type commandResult struct {
	frame map[string]any
	err   error
}

type activePrompt struct {
	id     string
	events chan map[string]any
}

// Process drives one long-lived `omp --mode rpc` subprocess over stdin/stdout.
type Process struct {
	opts Options

	cmd   *exec.Cmd
	stdin io.WriteCloser

	writeMu sync.Mutex

	mu          sync.Mutex
	readyFrame  map[string]any
	closedErr   error
	pending     map[string]chan commandResult
	active      *activePrompt
	settleCh    chan struct{}
	stderrLines []string
	started     bool

	readyOnce  sync.Once
	readyCh    chan struct{}
	exitedOnce sync.Once
	exited     chan struct{}

	counter atomic.Uint64
}

// NewProcess creates a process client; call Start before use.
func NewProcess(opts Options) *Process {
	if opts.StartTimeout <= 0 {
		opts.StartTimeout = defaultStartTimeout
	}
	if opts.CommandTimeout <= 0 {
		opts.CommandTimeout = defaultCommandTimeout
	}
	if opts.AbortTimeout <= 0 {
		opts.AbortTimeout = defaultAbortTimeout
	}
	if opts.Logf == nil {
		opts.Logf = log.Printf
	}
	return &Process{
		opts:    opts,
		readyCh: make(chan struct{}),
		exited:  make(chan struct{}),
		pending: make(map[string]chan commandResult),
	}
}

// Start spawns OMP, waits for its ready frame, and negotiates protocol v2.
func (p *Process) Start(ctx context.Context) error {
	if len(p.opts.Command) == 0 {
		return &ProcessError{Message: "omp rpc command is empty"}
	}
	cmd := exec.Command(p.opts.Command[0], p.opts.Command[1:]...)
	cmd.Dir = p.opts.Dir
	if p.opts.Env != nil {
		cmd.Env = p.opts.Env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return &ProcessError{Message: fmt.Sprintf("could not open OMP stdin: %v", err)}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return &ProcessError{Message: fmt.Sprintf("could not open OMP stdout: %v", err)}
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return &ProcessError{Message: fmt.Sprintf("could not open OMP stderr: %v", err)}
	}
	if err := cmd.Start(); err != nil {
		return &ProcessError{Message: fmt.Sprintf("could not start OMP RPC process: %v", err)}
	}
	p.mu.Lock()
	p.cmd = cmd
	p.stdin = stdin
	p.started = true
	p.mu.Unlock()

	var readers sync.WaitGroup
	readers.Add(2)
	go func() {
		defer readers.Done()
		p.readStdout(stdout)
	}()
	go func() {
		defer readers.Done()
		p.readStderr(stderr)
	}()
	go p.waitForExit(cmd, &readers)

	return p.waitReadyAndNegotiate(ctx)
}

func (p *Process) waitReadyAndNegotiate(ctx context.Context) error {
	startCtx, cancel := context.WithTimeout(ctx, p.opts.StartTimeout)
	defer cancel()
	select {
	case <-p.readyCh:
	case <-p.exited:
		<-p.readyCh
		return p.closedError()
	case <-startCtx.Done():
		p.terminate()
		return &ProcessError{Message: fmt.Sprintf("OMP RPC process did not become ready within %s", p.opts.StartTimeout)}
	}
	p.mu.Lock()
	ready := p.readyFrame
	closed := p.closedErr
	p.mu.Unlock()
	if closed != nil {
		return closed
	}
	if ready == nil {
		return &ProcessError{Message: "OMP RPC process closed before sending its ready frame"}
	}
	p.negotiateProtocol()
	return nil
}

func (p *Process) negotiateProtocol() {
	p.mu.Lock()
	ready := p.readyFrame
	p.mu.Unlock()
	versions, ok := ready["supportedProtocolVersions"].([]any)
	if !ok || !containsVersion(versions, 2) {
		return
	}
	timeoutCtx, cancel := context.WithTimeout(context.Background(), p.opts.CommandTimeout)
	defer cancel()
	frame, err := p.request(timeoutCtx, "negotiate_protocol", "", map[string]any{"protocolVersion": 2})
	if err != nil {
		p.opts.Logf("omp: protocol v2 negotiation failed, continuing with v1: %v", err)
		return
	}
	if success, _ := frame["success"].(bool); !success {
		p.opts.Logf("omp: protocol v2 negotiation rejected, continuing with v1")
	}
}

func (p *Process) readStderr(stream io.Reader) {
	reader := bufio.NewReader(stream)
	for {
		line, err := reader.ReadString('\n')
		if text := strings.TrimSpace(line); text != "" {
			p.mu.Lock()
			p.stderrLines = append(p.stderrLines, text)
			if len(p.stderrLines) > 20 {
				p.stderrLines = p.stderrLines[len(p.stderrLines)-20:]
			}
			p.mu.Unlock()
			p.opts.Logf("%s", text)
		}
		if err != nil {
			return
		}
	}
}

func (p *Process) readStdout(stream io.Reader) {
	reader := bufio.NewReader(stream)
	decoder := &ChunkDecoder{}
	for {
		line, err := reader.ReadString('\n')
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			if !p.handleRawLine(decoder, trimmed) {
				p.terminate()
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *Process) handleRawLine(decoder *ChunkDecoder, line string) bool {
	var frame map[string]any
	if err := json.Unmarshal([]byte(line), &frame); err != nil {
		p.opts.Logf("omp: ignoring invalid JSON frame: %.120s", line)
		return true
	}
	if frame == nil {
		return true
	}
	decoded, err := decoder.Push(frame)
	if err != nil {
		p.opts.Logf("omp: %v", err)
		return false
	}
	if decoded != nil {
		p.handleFrame(decoded)
	}
	return true
}

func (p *Process) waitForExit(cmd *exec.Cmd, readers *sync.WaitGroup) {
	readers.Wait()
	err := cmd.Wait()
	p.mu.Lock()
	tail := ""
	if len(p.stderrLines) > 0 {
		tail = p.stderrLines[len(p.stderrLines)-1]
	}
	p.mu.Unlock()
	message := fmt.Sprintf("OMP RPC process exited with code %d", exitCode(cmd))
	if tail != "" {
		message = fmt.Sprintf("%s: %s", message, tail)
	}
	if err != nil && errors.Is(err, exec.ErrWaitDelay) {
		message = fmt.Sprintf("OMP RPC process wait failed: %v", err)
	}
	p.markClosed(&ProcessError{Message: message})
}

func exitCode(cmd *exec.Cmd) int {
	if cmd.ProcessState == nil {
		return -1
	}
	return cmd.ProcessState.ExitCode()
}

func (p *Process) handleFrame(frame map[string]any) {
	switch frameType(frame) {
	case "ready":
		p.mu.Lock()
		p.readyFrame = frame
		p.mu.Unlock()
		p.readyOnce.Do(func() { close(p.readyCh) })
	case "response":
		p.deliverResponse(frame)
	case "extension_ui_request":
		p.answerUIMethod(frame)
	case "session_settled":
		p.mu.Lock()
		if p.settleCh != nil {
			close(p.settleCh)
			p.settleCh = nil
		}
		p.mu.Unlock()
	default:
		p.deliverActiveFrame(frame)
	}
}

func containsVersion(versions []any, want float64) bool {
	for _, version := range versions {
		number, ok := version.(float64)
		if ok && number == want {
			return true
		}
	}
	return false
}

func (p *Process) deliverResponse(frame map[string]any) {
	requestID, ok := frame["id"].(string)
	if !ok || requestID == "" {
		return
	}
	p.mu.Lock()
	waitCh := p.pending[requestID]
	delete(p.pending, requestID)
	p.mu.Unlock()
	if waitCh != nil {
		waitCh <- commandResult{frame: frame}
	}
}

func (p *Process) answerUIMethod(frame map[string]any) {
	method, ok := frame["method"].(string)
	if !ok {
		return
	}
	if _, passive := passiveUIMethods[method]; passive {
		return
	}
	requestID, ok := frame["id"].(string)
	if !ok || requestID == "" {
		return
	}
	if p.opts.DialogHandler == nil {
		p.opts.Logf("omp: cancelling interactive OMP dialog method=%q", method)
		if err := p.sendFrame(map[string]any{
			"type":      "extension_ui_response",
			"id":        requestID,
			"cancelled": true,
		}); err != nil {
			p.opts.Logf("omp: could not answer OMP dialog: %v", err)
		}
		return
	}
	dialog := &UIDialog{Method: method, ID: requestID, Payload: frame}
	dialog.Prompt = uiDialogPrompt(frame)
	response, err := p.opts.DialogHandler(dialog)
	if err != nil {
		p.opts.Logf("omp: dialog method=%q failed: %v", method, err)
		response = UIDialogResponse{Cancelled: true}
	}
	reply := map[string]any{"type": "extension_ui_response", "id": requestID, "cancelled": response.Cancelled}
	if response.Value != "" {
		reply["value"] = response.Value
	}
	if err := p.sendFrame(reply); err != nil {
		p.opts.Logf("omp: could not answer OMP dialog: %v", err)
	}
}

// uiDialogPrompt extracts the human-readable question from a ui request frame.
func uiDialogPrompt(frame map[string]any) string {
	for _, key := range []string{"prompt", "message", "question", "title", "label"} {
		if text, ok := frame[key].(string); ok && text != "" {
			return text
		}
	}
	return ""
}

func (p *Process) deliverActiveFrame(frame map[string]any) {
	kind := frameType(frame)
	if kind != "message_end" && kind != "prompt_result" {
		return
	}
	p.mu.Lock()
	active := p.active
	if active == nil {
		p.mu.Unlock()
		return
	}
	if kind == "prompt_result" {
		requestID, ok := frame["id"].(string)
		if !ok || requestID != active.id {
			p.mu.Unlock()
			return
		}
		if settled, ok := frame["sessionSettled"].(bool); ok && !settled && p.settleCh == nil {
			p.settleCh = make(chan struct{})
		}
		p.active = nil
	}
	p.mu.Unlock()
	active.events <- frame
}

func (p *Process) markClosed(err *ProcessError) {
	p.mu.Lock()
	if p.closedErr != nil {
		p.mu.Unlock()
		return
	}
	p.closedErr = err
	p.active = nil
	var settleCh chan struct{}
	if p.settleCh != nil {
		settleCh = p.settleCh
		p.settleCh = nil
	}
	pending := p.pending
	p.pending = make(map[string]chan commandResult)
	p.mu.Unlock()

	if settleCh != nil {
		close(settleCh)
	}
	p.readyOnce.Do(func() { close(p.readyCh) })
	p.exitedOnce.Do(func() { close(p.exited) })
	for _, waitCh := range pending {
		waitCh <- commandResult{err: err}
	}
}

func (p *Process) closedError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closedErr != nil {
		return p.closedErr
	}
	return &ProcessError{Message: "OMP RPC process closed"}
}

// Request sends one command and waits for its correlated response.
func (p *Process) request(ctx context.Context, command string, requestID string, fields map[string]any) (map[string]any, error) {
	if requestID == "" {
		requestID = p.nextID(command)
	}
	waitCh, err := p.registerRequest(requestID)
	if err != nil {
		return nil, err
	}
	if err := p.sendCommand(requestID, command, fields); err != nil {
		p.forgetRequest(requestID)
		return nil, err
	}
	return p.awaitResponse(ctx, command, requestID, waitCh)
}

func (p *Process) registerRequest(requestID string) (chan commandResult, error) {
	waitCh := make(chan commandResult, 1)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closedErr != nil {
		return nil, p.closedErr
	}
	p.pending[requestID] = waitCh
	return waitCh, nil
}

func (p *Process) forgetRequest(requestID string) {
	p.mu.Lock()
	delete(p.pending, requestID)
	p.mu.Unlock()
}

func (p *Process) sendCommand(requestID string, command string, fields map[string]any) error {
	frame := make(map[string]any, len(fields)+2)
	frame["id"] = requestID
	frame["type"] = command
	for key, value := range fields {
		frame[key] = value
	}
	return p.sendFrame(frame)
}

func (p *Process) awaitResponse(ctx context.Context, command string, requestID string, waitCh chan commandResult) (map[string]any, error) {
	select {
	case result := <-waitCh:
		return responseResult(command, result)
	case <-ctx.Done():
		p.forgetRequest(requestID)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, &ProcessError{Message: fmt.Sprintf("timed out waiting for OMP %s response", command)}
		}
		return nil, ctx.Err()
	case <-p.exited:
		p.forgetRequest(requestID)
		return nil, p.closedError()
	}
}

func responseResult(command string, result commandResult) (map[string]any, error) {
	if result.err != nil {
		return nil, result.err
	}
	success, ok := result.frame["success"].(bool)
	if ok && success {
		return result.frame, nil
	}
	message, hasMessage := result.frame["error"].(string)
	if !hasMessage || message == "" {
		message = fmt.Sprintf("OMP rejected %s", command)
	}
	return nil, &ProcessError{Message: message}
}

func (p *Process) nextID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, p.counter.Add(1))
}

func (p *Process) sendFrame(frame map[string]any) error {
	encoded, err := json.Marshal(frame)
	if err != nil {
		return &ProcessError{Message: fmt.Sprintf("could not encode OMP command: %v", err)}
	}
	encoded = append(encoded, '\n')
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.stdin == nil {
		return &ProcessError{Message: "OMP RPC process is not running"}
	}
	if _, err := p.stdin.Write(encoded); err != nil {
		return &ProcessError{Message: fmt.Sprintf("could not write to OMP RPC process: %v", err)}
	}
	return nil
}

// Prompt runs one prompt and returns the final assistant message's text.
func (p *Process) Prompt(ctx context.Context, message string) (string, error) {
	if !p.IsAlive() {
		return "", &ProcessError{Message: "OMP RPC process is not running"}
	}
	if err := p.waitSettled(ctx); err != nil {
		return "", err
	}
	active := &activePrompt{id: p.nextID("prompt"), events: make(chan map[string]any, 64)}
	p.mu.Lock()
	if p.closedErr != nil {
		err := p.closedErr
		p.mu.Unlock()
		return "", err
	}
	if p.active != nil {
		p.mu.Unlock()
		return "", &ProcessError{Message: "another OMP prompt is already active"}
	}
	p.active = active
	p.mu.Unlock()
	defer p.clearActive(active)

	ackCtx, cancel := context.WithTimeout(ctx, p.opts.CommandTimeout)
	_, err := p.request(ackCtx, "prompt", active.id, map[string]any{"message": message})
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			_ = p.sendAbort()
			return "", ctx.Err()
		}
		if errors.Is(err, ErrProcess) {
			p.terminate()
		}
		return "", err
	}
	return p.collectPrompt(ctx, active)
}

func (p *Process) clearActive(active *activePrompt) {
	p.mu.Lock()
	if p.active == active {
		p.active = nil
	}
	p.mu.Unlock()
}

func (p *Process) collectPrompt(ctx context.Context, active *activePrompt) (string, error) {
	lastText := ""
	aborting := false
	ctxDone := ctx.Done()
	abortTimer := time.NewTimer(time.Hour)
	abortTimer.Stop()
	defer abortTimer.Stop()
	var abortTimeoutC <-chan time.Time

	for {
		select {
		case frame := <-active.events:
			if frameType(frame) == "message_end" {
				lastText = updateLastAssistantText(frame, lastText)
				continue
			}
			if aborting {
				abortTimer.Stop()
			}
			return promptOutcome(frame, lastText, ctx.Err())
		case <-ctxDone:
			ctxDone = nil
			if aborting {
				continue
			}
			aborting = true
			if err := p.beginAbort(abortTimer); err != nil {
				return "", err
			}
			abortTimeoutC = abortTimer.C
		case <-abortTimeoutC:
			p.opts.Logf("omp: OMP did not acknowledge abort; terminating process")
			p.terminate()
			return "", &ProcessError{Message: "OMP did not acknowledge abort"}
		case <-p.exited:
			return "", p.closedError()
		}
	}
}

func (p *Process) beginAbort(timer *time.Timer) error {
	p.opts.Logf("omp: client disconnected; aborting active OMP prompt")
	if err := p.sendAbort(); err != nil {
		p.terminate()
		return &ProcessError{Message: "OMP did not acknowledge abort"}
	}
	timer.Reset(p.opts.AbortTimeout)
	return nil
}

func updateLastAssistantText(frame map[string]any, lastText string) string {
	message, ok := frame["message"].(map[string]any)
	if !ok {
		return lastText
	}
	if text, found := extractAssistantText(message); found {
		return text
	}
	return lastText
}

func promptOutcome(frame map[string]any, lastText string, ctxErr error) (string, error) {
	status, ok := frame["status"].(string)
	if !ok {
		return "", &PromptError{Message: fmt.Sprintf("OMP prompt failed with status %v", frame["status"])}
	}
	if status == "completed" {
		if ctxErr != nil {
			return "", ctxErr
		}
		return lastText, nil
	}
	if status == "aborted" {
		if ctxErr != nil {
			return "", ctxErr
		}
		return "", ErrAborted
	}
	message := fmt.Sprintf("OMP prompt failed with status %q", status)
	promptErr, ok := frame["error"].(map[string]any)
	if !ok {
		return "", &PromptError{Message: message}
	}
	detail, ok := promptErr["message"].(string)
	if ok && detail != "" {
		message = detail
	}
	return "", &PromptError{Message: message}
}

// Steer queues a steering message into the active OMP run.
func (p *Process) Steer(ctx context.Context, message string) error {
	if !p.IsAlive() {
		return &ProcessError{Message: "OMP RPC process is not running"}
	}
	requestCtx, cancel := context.WithTimeout(ctx, p.opts.CommandTimeout)
	defer cancel()
	_, err := p.request(requestCtx, "steer", "", map[string]any{"message": message})
	return err
}

func (p *Process) sendAbort() error {
	return p.sendFrame(map[string]any{"type": "abort", "id": p.nextID("abort")})
}

func (p *Process) waitSettled(ctx context.Context) error {
	for {
		p.mu.Lock()
		if p.closedErr != nil {
			err := p.closedErr
			p.mu.Unlock()
			return err
		}
		settleCh := p.settleCh
		p.mu.Unlock()
		if settleCh == nil {
			return nil
		}
		select {
		case <-settleCh:
		case <-ctx.Done():
			return ctx.Err()
		case <-p.exited:
			return p.closedError()
		}
	}
}

func extractAssistantText(message map[string]any) (string, bool) {
	role, ok := message["role"].(string)
	if !ok || role != "assistant" {
		return "", false
	}
	switch content := message["content"].(type) {
	case string:
		return nonEmptyText(content)
	case []any:
		return assistantTextBlocks(content)
	default:
		return "", false
	}
}

func nonEmptyText(text string) (string, bool) {
	if strings.TrimSpace(text) == "" {
		return "", false
	}
	return text, true
}

func assistantTextBlocks(blocks []any) (string, bool) {
	var fragments []string
	for _, rawBlock := range blocks {
		text, ok := textBlock(rawBlock)
		if ok {
			fragments = append(fragments, text)
		}
	}
	return nonEmptyText(strings.Join(fragments, ""))
}

func textBlock(raw any) (string, bool) {
	block, ok := raw.(map[string]any)
	if !ok {
		return "", false
	}
	blockType, ok := block["type"].(string)
	if !ok || blockType != "text" {
		return "", false
	}
	text, ok := block["text"].(string)
	if !ok {
		return "", false
	}
	return text, true
}

// IsAlive reports whether the OMP process is still running.
func (p *Process) IsAlive() bool {
	p.mu.Lock()
	started := p.started
	closed := p.closedErr != nil
	p.mu.Unlock()
	if !started || closed {
		return false
	}
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

func (p *Process) terminate() {
	p.mu.Lock()
	cmd := p.cmd
	p.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	go func() {
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-p.exited:
		case <-timer.C:
			_ = cmd.Process.Kill()
		}
	}()
}

// Close closes OMP stdin, waits for a graceful exit, and stops it if needed.
func (p *Process) Close() error {
	p.mu.Lock()
	cmd := p.cmd
	stdin := p.stdin
	started := p.started
	p.mu.Unlock()
	if !started || cmd == nil {
		return nil
	}
	if stdin != nil {
		p.writeMu.Lock()
		_ = stdin.Close()
		p.writeMu.Unlock()
	}
	timer := time.NewTimer(p.opts.AbortTimeout)
	defer timer.Stop()
	select {
	case <-p.exited:
	case <-timer.C:
		_ = cmd.Process.Signal(syscall.SIGTERM)
		killTimer := time.NewTimer(2 * time.Second)
		defer killTimer.Stop()
		select {
		case <-p.exited:
		case <-killTimer.C:
			_ = cmd.Process.Kill()
			<-p.exited
		}
	}
	return nil
}
