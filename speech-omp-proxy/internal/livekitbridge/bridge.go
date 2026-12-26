package livekitbridge

import (
	"crypto/rand"
	"crypto/sha256"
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

const (
	chatIDHeader = "X-OpenWebUI-Chat-Id"
	userIDHeader = "X-OpenWebUI-User-Id"
)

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
	chatID := resolveChatID(r)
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

// resolveChatID returns the room name for a bridge connection. It prefers the
// Open WebUI chat id header, then a stable per-user id derived from the user
// info header or the bearer token, and only falls back to an ephemeral id when
// no stable identity is available.
func resolveChatID(r *http.Request) string {
	if header := strings.TrimSpace(r.Header.Get(chatIDHeader)); header != "" {
		return header
	}
	if userID := strings.TrimSpace(r.Header.Get(userIDHeader)); userID != "" {
		if name := sanitizeRoomName(userID); name != "" {
			return "voice-user-" + name
		}
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		sum := sha256.Sum256([]byte(auth))
		return "voice-" + hex.EncodeToString(sum[:8])
	}
	return "voice-" + randomHex(16)
}

// sanitizeRoomName maps userID into the LiveKit room-name alphabet and caps it
// at the room-name limit, returning empty when nothing survives.
func sanitizeRoomName(userID string) string {
	const maxLen = 128 - len("voice-user-")
	var b strings.Builder
	for _, r := range userID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
		if b.Len() >= maxLen {
			break
		}
	}
	return b.String()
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
