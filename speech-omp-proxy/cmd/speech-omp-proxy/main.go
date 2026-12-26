package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"speech-omp-proxy/internal/chatserver"
	"speech-omp-proxy/internal/ompagent"
	"speech-omp-proxy/internal/omprpc"
	"speech-omp-proxy/internal/realtime"
)

const voicePrompt = "You are speaking aloud in a live voice conversation. " +
	"Answer in short, natural spoken sentences that are easy to follow by ear, and keep it brief unless the user asks for detail. " +
	"Use plain spoken words only: no markdown, bullets, headings, tables, emoji, code blocks, or URLs unless the user explicitly asks for them. " +
	"Do not narrate tool calls, internal reasoning, progress, or status updates; the system already speaks progress phrases. " +
	"After using tools, give only the short final answer the user needs to hear. " +
	"Treat repeated, partial, or garbled transcribed text as speech-to-text noise: answer the latest clear intent and do not comment on echo or transcription unless the user asks. " +
	"If a request is ambiguous, ask one short clarifying question."

type config struct {
	host             string
	port             int
	ompBin           string
	ompModel         string
	ompCwd           string
	ompConfig        string
	voicePrompt      string
	modelName        string
	heartbeat        time.Duration
	realtimeListen   string
	realtimeUpstream string
	sessionMap       string
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, err := parseFlags()
	if err != nil {
		return err
	}
	sessionStore, err := ompagent.LoadSessionStore(cfg.sessionMap)
	if err != nil {
		return err
	}
	agent := ompagent.NewAgentWithSessions(func(sessionID string) ompagent.Session {
		return omprpc.NewProcess(omprpc.Options{
			Command:        buildOmpCommand(cfg, sessionID),
			Dir:            cfg.ompCwd,
			StartTimeout:   30 * time.Second,
			CommandTimeout: 10 * time.Second,
			AbortTimeout:   5 * time.Second,
			Logf:           log.Printf,
		})
	}, sessionStore)
	startCtx, cancelStart := context.WithTimeout(context.Background(), 30*time.Second)
	if err := agent.Start(startCtx); err != nil {
		log.Printf("omp-proxy: OMP did not start yet; requests will retry: %v", err)
	}
	cancelStart()

	chatServer := &http.Server{
		Addr:              net.JoinHostPort(cfg.host, strconv.Itoa(cfg.port)),
		Handler:           chatserver.NewService(agent, cfg.modelName, cfg.heartbeat),
		ReadHeaderTimeout: 10 * time.Second,
	}
	servers := []*http.Server{chatServer}
	serverErrs := make(chan error, 2)
	go listen(chatServer, "omp-proxy", serverErrs)
	log.Printf("omp-proxy: listening on http://%s/v1 with OMP %s", chatServer.Addr, cfg.ompBin)

	realtimeServer, err := startRealtimeServer(cfg, agent, serverErrs)
	if err != nil {
		_ = agent.Close()
		return err
	}
	if realtimeServer != nil {
		servers = append(servers, realtimeServer)
	}

	signalCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()
	var runErr error
	select {
	case <-signalCtx.Done():
	case runErr = <-serverErrs:
	}
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	for _, server := range servers {
		_ = server.Shutdown(shutdownCtx)
	}
	cancelShutdown()
	_ = agent.Close()
	return runErr
}

func startRealtimeServer(cfg config, agent *ompagent.Agent, serverErrs chan<- error) (*http.Server, error) {
	if cfg.realtimeListen == "" {
		return nil, nil
	}
	shim, err := realtime.NewShim(agent, cfg.realtimeUpstream)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/v1/realtime", shim)
	mux.Handle("/realtime", shim)
	server := &http.Server{
		Addr:              cfg.realtimeListen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go listen(server, "realtime-proxy", serverErrs)
	log.Printf("realtime-proxy: listening on ws://%s/v1/realtime -> %s", cfg.realtimeListen, cfg.realtimeUpstream)
	return server, nil
}

func listen(server *http.Server, name string, errs chan<- error) {
	err := server.ListenAndServe()
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		return
	}
	errs <- fmt.Errorf("%s: %w", name, err)
}

func parseFlags() (config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return config{}, err
	}
	var cfg config
	flag.StringVar(&cfg.host, "host", "127.0.0.1", "Chat Completions bind address")
	flag.IntVar(&cfg.port, "port", 8766, "Chat Completions port")
	flag.StringVar(&cfg.ompBin, "omp-bin", "omp", "OMP executable")
	flag.StringVar(&cfg.ompModel, "omp-model", "", "Optional OMP model flag; empty uses OMP settings")
	flag.StringVar(&cfg.ompCwd, "omp-cwd", home, "Working directory for the OMP session")
	flag.StringVar(&cfg.ompConfig, "omp-config", "", "Optional OMP config overlay passed with --config")
	flag.StringVar(&cfg.voicePrompt, "voice-prompt", voicePrompt, "System prompt appended to every OMP session")
	flag.StringVar(&cfg.modelName, "model-name", chatserver.DefaultModelName, "Model id advertised by /v1/models")
	flag.DurationVar(&cfg.heartbeat, "heartbeat-interval", 5*time.Second, "Interval between SSE keepalives")
	flag.StringVar(&cfg.realtimeListen, "realtime-listen", "127.0.0.1:8767", "Realtime WebSocket shim listen address; empty disables it")
	flag.StringVar(&cfg.realtimeUpstream, "realtime-upstream", "ws://127.0.0.1:8765/v1/realtime", "Hugging Face speech-to-speech realtime WebSocket URL")
	flag.StringVar(&cfg.sessionMap, "session-map", filepath.Join(home, ".local", "state", "speech-omp-proxy", "sessions.json"), "Path to persistent Open WebUI chat to OMP session mapping")
	flag.Parse()
	if cfg.heartbeat <= 0 {
		return config{}, errors.New("--heartbeat-interval must be positive")
	}
	return cfg, nil
}

func buildOmpCommand(cfg config, sessionID string) []string {
	command := []string{
		cfg.ompBin,
		"--mode", "rpc",
		"--auto-approve",
		"--allow-home",
		"--cwd", cfg.ompCwd,
	}
	if sessionID != "" {
		command = append(command, "--session-id", sessionID)
	}
	if cfg.ompConfig != "" {
		command = append(command, "--config", cfg.ompConfig)
	}
	if cfg.ompModel != "" {
		command = append(command, "--model", cfg.ompModel)
	}
	if cfg.voicePrompt != "" {
		command = append(command, "--append-system-prompt", cfg.voicePrompt)
	}
	return command
}
