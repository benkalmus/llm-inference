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
	"syscall"
	"time"

	"github.com/livekit/protocol/logger"
	lksdk "github.com/livekit/server-sdk-go/v2"

	"speech-omp-proxy/internal/livekitbridge"
)

type flags struct {
	listen          string
	tokenListen     string
	livekitURL      string
	publicURL       string
	apiKey          string
	apiSecret       string
	bridgeToken     string
	responseSilence time.Duration
	tokenTTL        time.Duration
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
	logger.InitFromConfig(&logger.Config{Level: "warn"}, "livekit-bridge")
	lksdk.SetLogger(logger.GetLogger())

	bridge, err := livekitbridge.New(livekitbridge.Config{
		LiveKitURL:      cfg.livekitURL,
		APIKey:          cfg.apiKey,
		APISecret:       cfg.apiSecret,
		BridgeToken:     cfg.bridgeToken,
		PublicURL:       cfg.publicURL,
		ResponseSilence: cfg.responseSilence,
		TokenTTL:        cfg.tokenTTL,
	})
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", health)
	mux.Handle("/v1/realtime", bridge)
	mux.Handle("/realtime", bridge)
	servers := []*http.Server{{
		Addr:              cfg.listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}}
	serverErrs := make(chan error, 2)
	go listen(servers[0], "livekit-bridge", serverErrs)
	log.Printf("livekit-bridge: listening on ws://%s/v1/realtime -> %s", cfg.listen, cfg.livekitURL)

	if cfg.tokenListen != "" {
		tokenServer := &http.Server{
			Addr:              cfg.tokenListen,
			Handler:           bridge.TokenHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		servers = append(servers, tokenServer)
		go listen(tokenServer, "livekit-token", serverErrs)
		log.Printf("livekit-bridge: token endpoint listening on http://%s/livekit/token", cfg.tokenListen)
	}

	signalCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	var runErr error
	select {
	case <-signalCtx.Done():
	case runErr = <-serverErrs:
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, server := range servers {
		_ = server.Shutdown(shutdownCtx)
	}
	return runErr
}

func health(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func listen(server *http.Server, name string, errs chan<- error) {
	err := server.ListenAndServe()
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		return
	}
	errs <- fmt.Errorf("%s: %w", name, err)
}

func parseFlags() (flags, error) {
	var cfg flags
	flag.StringVar(&cfg.listen, "listen", "127.0.0.1:8780", "Open WebUI Realtime bridge listen address")
	flag.StringVar(&cfg.tokenListen, "token-listen", "", "Optional direct LiveKit token endpoint listen address; empty disables it")
	flag.StringVar(&cfg.livekitURL, "livekit-url", "ws://127.0.0.1:7880", "LiveKit WebSocket URL")
	flag.StringVar(&cfg.publicURL, "public-url", "", "LiveKit URL returned to token clients; defaults to --livekit-url")
	flag.StringVar(&cfg.apiKey, "livekit-api-key", os.Getenv("LIVEKIT_API_KEY"), "LiveKit API key")
	flag.StringVar(&cfg.apiSecret, "livekit-api-secret", os.Getenv("LIVEKIT_API_SECRET"), "LiveKit API secret")
	flag.StringVar(&cfg.bridgeToken, "bridge-token", os.Getenv("LIVEKIT_BRIDGE_TOKEN"), "Bearer token required by the Open WebUI bridge and token endpoint")
	flag.DurationVar(&cfg.responseSilence, "response-silence", 1200*time.Millisecond, "Silence before finishing an agent response")
	flag.DurationVar(&cfg.tokenTTL, "token-ttl", 2*time.Hour, "Lifetime of tokens issued by the token endpoint")
	flag.Parse()
	if cfg.listen == "" {
		return flags{}, errors.New("--listen must not be empty")
	}
	if cfg.livekitURL == "" {
		return flags{}, errors.New("--livekit-url must not be empty")
	}
	if cfg.apiKey == "" || cfg.apiSecret == "" {
		return flags{}, errors.New("--livekit-api-key and --livekit-api-secret are required")
	}
	if cfg.bridgeToken == "" {
		return flags{}, errors.New("--bridge-token or LIVEKIT_BRIDGE_TOKEN is required")
	}
	return cfg, nil
}
