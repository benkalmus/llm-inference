package livekitbridge

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/livekit/protocol/auth"
)

const chatIDHeader = "X-OpenWebUI-Chat-Id"

// Config contains the LiveKit server connection settings for the bridge.
type Config struct {
	LiveKitURL      string
	APIKey          string
	APISecret       string
	BridgeToken     string
	PublicURL       string
	ResponseSilence time.Duration
	TokenTTL        time.Duration
	Logf            func(format string, args ...any)
}

// Server accepts Open WebUI Realtime WebSocket connections and relays them to LiveKit.
type Server struct {
	cfg Config
}

// New validates configuration and creates a LiveKit bridge server.
func New(cfg Config) (*Server, error) {
	if _, err := url.ParseRequestURI(cfg.LiveKitURL); err != nil {
		return nil, err
	}
	if cfg.APIKey == "" || cfg.APISecret == "" {
		return nil, &url.Error{Op: "livekit", URL: cfg.LiveKitURL, Err: errMissingCredentials}
	}
	if cfg.BridgeToken == "" {
		return nil, &url.Error{Op: "bridge", URL: cfg.LiveKitURL, Err: errMissingBridgeToken}
	}
	if cfg.PublicURL == "" {
		cfg.PublicURL = cfg.LiveKitURL
	}
	if cfg.ResponseSilence <= 0 {
		cfg.ResponseSilence = 1200 * time.Millisecond
	}
	if cfg.TokenTTL <= 0 {
		cfg.TokenTTL = 2 * time.Hour
	}
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	return &Server{cfg: cfg}, nil
}

type credentialError string

func (e credentialError) Error() string { return string(e) }

const (
	errMissingCredentials credentialError = "livekit API key and secret are required"
	errMissingBridgeToken credentialError = "bridge bearer token is required"
)

// ServeHTTP upgrades an Open WebUI Realtime connection and joins a LiveKit room named by chat_id.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !requestAuthorized(r, s.cfg.BridgeToken) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	rawChatID := strings.TrimSpace(r.Header.Get(chatIDHeader))
	if rawChatID != "" && !validNamePattern.MatchString(rawChatID) {
		http.Error(w, "invalid X-OpenWebUI-Chat-Id", http.StatusBadRequest)
		return
	}
	chatID := resolveChatID(rawChatID)
	client, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	client.SetReadLimit(maxEventBytes)
	session := newSession(s.cfg, client, chatID)
	session.run()
}

// TokenHandler serves a local join-token endpoint for direct LiveKit clients.
func (s *Server) TokenHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/livekit/token", s.handleToken)
	return mux
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	if !requestAuthorized(r, s.cfg.BridgeToken) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	room := r.URL.Query().Get("room")
	identity := r.URL.Query().Get("identity")
	if identity == "" {
		identity = "android"
	}
	if !validNamePattern.MatchString(room) || !validNamePattern.MatchString(identity) {
		http.Error(w, "invalid room or identity", http.StatusBadRequest)
		return
	}
	at := auth.NewAccessToken(s.cfg.APIKey, s.cfg.APISecret).
		SetIdentity(identity).
		SetVideoGrant(&auth.VideoGrant{RoomJoin: true, Room: room}).
		SetValidFor(s.cfg.TokenTTL)
	token, err := at.ToJWT()
	if err != nil {
		http.Error(w, "could not create token", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"url":      s.cfg.PublicURL,
		"room":     room,
		"identity": identity,
		"token":    token,
	})
}

func resolveChatID(header string) string {
	header = strings.TrimSpace(header)
	if header == "" {
		return "voice-" + randomHex(16)
	}
	return header
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}

func requestAuthorized(r *http.Request, expected string) bool {
	const prefix = "Bearer "
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	provided := strings.TrimPrefix(header, prefix)
	return subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}
