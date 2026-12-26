package livekitbridge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/livekit/media-sdk"
)

func TestPCM16RoundTripAndAudibility(t *testing.T) {
	samples := media.PCM16Sample{0, 100, -200, 32767}
	encoded := encodePCM16(samples)
	decoded, err := decodePCM16(encoded)
	if err != nil {
		t.Fatalf("decodePCM16() error = %v", err)
	}
	if len(decoded) != len(samples) {
		t.Fatalf("decoded len = %d, want %d", len(decoded), len(samples))
	}
	for i := range samples {
		if decoded[i] != samples[i] {
			t.Fatalf("decoded[%d] = %d, want %d", i, decoded[i], samples[i])
		}
	}
	if !isAudible(samples) {
		t.Fatal("expected loud samples to be audible")
	}
	if isAudible(media.PCM16Sample{10, -20}) {
		t.Fatal("expected quiet samples to be inaudible")
	}
	if _, err := decodePCM16([]byte{1}); err == nil {
		t.Fatal("expected odd PCM length to fail")
	}
}

func TestTokenHandler(t *testing.T) {
	server, err := New(Config{
		LiveKitURL:  "ws://127.0.0.1:7880",
		APIKey:      "devkey",
		APISecret:   "secret",
		BridgeToken: "bridge-secret",
		TokenTTL:    time.Hour,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	request := httptest.NewRequest(http.MethodGet, "/livekit/token?room=chat-1&identity=android", nil)
	request.Header.Set("Authorization", "Bearer bridge-secret")
	recorder := httptest.NewRecorder()
	server.TokenHandler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	var payload map[string]string
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload["room"] != "chat-1" || payload["identity"] != "android" || payload["token"] == "" {
		t.Fatalf("unexpected token response: %v", payload)
	}
	if payload["url"] != "ws://127.0.0.1:7880" {
		t.Fatalf("url = %q, want livekit URL", payload["url"])
	}

	badRequest := httptest.NewRequest(http.MethodGet, "/livekit/token?room=bad%20room", nil)
	badRequest.Header.Set("Authorization", "Bearer bridge-secret")
	badRecorder := httptest.NewRecorder()
	server.TokenHandler().ServeHTTP(badRecorder, badRequest)
	if badRecorder.Code != http.StatusBadRequest {
		t.Fatalf("bad room status = %d, want %d", badRecorder.Code, http.StatusBadRequest)
	}
}

func TestResolveChatID(t *testing.T) {
	if got := resolveChatID("chat-123"); got != "chat-123" {
		t.Fatalf("resolveChatID(valid) = %q, want chat-123", got)
	}
	for _, header := range []string{"", "   "} {
		got := resolveChatID(header)
		if !strings.HasPrefix(got, "voice-") || len(got) != len("voice-")+32 {
			t.Fatalf("resolveChatID(%q) = %q, want generated voice- ID", header, got)
		}
	}
}

func TestServeHTTPRejectsInvalidChatIDHeader(t *testing.T) {
	server, err := New(Config{
		LiveKitURL:  "ws://127.0.0.1:7880",
		APIKey:      "devkey",
		APISecret:   "secret",
		BridgeToken: "bridge-secret",
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
	request.Header.Set("Authorization", "Bearer bridge-secret")
	request.Header.Set(chatIDHeader, "chat/with/slash")
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusBadRequest)
	}
}

func TestServeHTTPRejectsUnauthorized(t *testing.T) {
	server, err := New(Config{
		LiveKitURL:  "ws://127.0.0.1:7880",
		APIKey:      "devkey",
		APISecret:   "secret",
		BridgeToken: "bridge-secret",
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
	request.Header.Set(chatIDHeader, "chat-1")
	request.Header.Set("Authorization", "Bearer wrong")
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
}
