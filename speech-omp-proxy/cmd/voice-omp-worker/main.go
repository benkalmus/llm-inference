package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"speech-omp-proxy/internal/ompagent"
	"speech-omp-proxy/internal/omprpc"
	"speech-omp-proxy/internal/voicestore"
	"speech-omp-proxy/internal/worker"
)

type config struct {
	listen        string
	ompBin        string
	ompCwd        string
	ompConfig     string
	ompModel      string
	sessionMap    string
	voiceDB       string
	livekitURL    string
	livekitAPIKey string
	livekitSecret string
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, err := parseFlags(os.Args[1:])
	if err != nil {
		return err
	}
	sessionStore, err := ompagent.LoadSessionStore(cfg.sessionMap)
	if err != nil {
		return err
	}
	publisher := liveKitPublisher(cfg)
	dialogs := worker.NewDialogCoordinator(publisher)

	agent := ompagent.NewAgentWithSessions(func(sessionID string) ompagent.Session {
		return omprpc.NewProcess(omprpc.Options{
			Command:        buildOmpCommand(cfg, sessionID),
			Dir:            cfg.ompCwd,
			StartTimeout:   30 * time.Second,
			CommandTimeout: 10 * time.Second,
			AbortTimeout:   5 * time.Second,
			Logf:           log.Printf,
			DialogHandler:  dialogs.Handle,
		})
	}, sessionStore)
	startCtx, cancelStart := context.WithTimeout(context.Background(), 30*time.Second)
	if err := agent.Start(startCtx); err != nil {
		log.Printf("voice-omp-worker: OMP did not start yet; tasks will retry: %v", err)
	}
	cancelStart()

	voiceStore, err := voicestore.Open(cfg.voiceDB)
	if err != nil {
		return err
	}
	defer voiceStore.Close()

	service := worker.NewService(agent, voiceStore)
	if publisher != nil {
		service.SetPublisher(publisher)
		log.Printf("voice-omp-worker: publishing task events to %s topic %s", cfg.livekitURL, worker.TaskEventTopic)
	}
	service.SetDialogs(dialogs)
	service.SetSessions(sessionStore)
	server := &http.Server{
		Addr:              cfg.listen,
		Handler:           service,
		ReadHeaderTimeout: 10 * time.Second,
	}
	serverErrs := make(chan error, 1)
	go listen(server, serverErrs)
	log.Printf("voice-omp-worker: listening on http://%s", cfg.listen)

	signalCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()
	var runErr error
	select {
	case <-signalCtx.Done():
	case runErr = <-serverErrs:
	}
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	serverDone := make(chan struct{})
	go func() {
		_ = server.Shutdown(shutdownCtx)
		close(serverDone)
	}()
	_ = service.Shutdown(shutdownCtx)
	<-serverDone
	cancelShutdown()
	_ = agent.Close()
	return runErr
}

// liveKitPublisher builds the task event publisher when all LiveKit
// credentials are present, otherwise nil.
func liveKitPublisher(cfg config) worker.EventPublisher {
	if cfg.livekitURL == "" || cfg.livekitAPIKey == "" || cfg.livekitSecret == "" {
		return nil
	}
	return worker.NewLiveKitPublisher(cfg.livekitURL, cfg.livekitAPIKey, cfg.livekitSecret)
}

func listen(server *http.Server, errs chan<- error) {
	err := server.ListenAndServe()
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		return
	}
	errs <- fmt.Errorf("voice-omp-worker: %w", err)
}

func parseFlags(args []string) (config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return config{}, err
	}
	var cfg config
	flags := flag.NewFlagSet("voice-omp-worker", flag.ContinueOnError)
	flags.StringVar(&cfg.listen, "listen", "127.0.0.1:8770", "HTTP listen address")
	flags.StringVar(&cfg.ompBin, "omp-bin", "omp", "OMP executable")
	flags.StringVar(&cfg.ompCwd, "omp-cwd", home, "Working directory for OMP sessions")
	flags.StringVar(&cfg.ompConfig, "omp-config", "", "Optional OMP config overlay passed with --config")
	flags.StringVar(&cfg.ompModel, "omp-model", "", "Optional OMP model flag; empty uses OMP settings")
	flags.StringVar(&cfg.sessionMap, "session-map", filepath.Join(home, ".local", "state", "speech-omp-proxy", "sessions.json"), "Path to persistent chat to OMP session mapping")
	flags.StringVar(&cfg.voiceDB, "voice-db", filepath.Join(home, ".local", "state", "speech-omp-proxy", "voice.db"), "Path to the SQLite voice turn store")
	flags.StringVar(&cfg.livekitURL, "livekit-url", os.Getenv("LIVEKIT_URL"), "LiveKit URL for publishing task events; empty disables publishing")
	flags.StringVar(&cfg.livekitAPIKey, "livekit-api-key", os.Getenv("LIVEKIT_API_KEY"), "LiveKit API key for task event publishing")
	flags.StringVar(&cfg.livekitSecret, "livekit-api-secret", os.Getenv("LIVEKIT_API_SECRET"), "LiveKit API secret for task event publishing")
	if err := flags.Parse(args); err != nil {
		return config{}, err
	}
	if cfg.listen == "" {
		return config{}, errors.New("--listen must not be empty")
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
	return command
}
