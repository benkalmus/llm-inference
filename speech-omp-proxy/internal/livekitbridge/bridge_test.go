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

func assertEqual(t *testing.T, want, got string) {
	t.Helper()
	if want != got {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestResolveChatID(t *testing.T) {
	tests := []struct {
		name    string
		headers map[string]string
		check   func(t *testing.T, got string)
	}{
		{
			name:    "prefers-chat-id-header",
			headers: map[string]string{chatIDHeader: "chat-123", userIDHeader: "user-9"},
			check:   func(t *testing.T, got string) { assertEqual(t, "chat-123", got) },
		},
		{
			name:    "falls-back-to-user-id-header",
			headers: map[string]string{userIDHeader: "user-9"},
			check:   func(t *testing.T, got string) { assertEqual(t, "voice-user-user-9", got) },
		},
		{
			name:    "sanitizes-user-id-header",
			headers: map[string]string{userIDHeader: "user id@x"},
			check:   func(t *testing.T, got string) { assertEqual(t, "voice-user-user-id-x", got) },
		},
		{
			name:    "token-only-yields-ephemeral-room",
			headers: map[string]string{"Authorization": "Bearer bridge-secret"},
			check: func(t *testing.T, got string) {
				if !strings.HasPrefix(got, "voice-") || len(got) != len("voice-")+32 {
					t.Fatalf("resolveChatID = %q, want voice- plus 32 hex chars (ephemeral)", got)
				}
			},
		},
		{
			name:    "same-token-yields-different-rooms",
			headers: map[string]string{"Authorization": "Bearer bridge-secret"},
			check: func(t *testing.T, got string) {
				req := httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
				req.Header.Set("Authorization", "Bearer bridge-secret")
				other := resolveChatID(req)
				if got == other {
					t.Fatalf("resolveChatID yielded the same room twice: %q", got)
				}
			},
		},
		{
			name:    "empty-headers-yield-ephemeral-id",
			headers: nil,
			check: func(t *testing.T, got string) {
				if !strings.HasPrefix(got, "voice-") || len(got) != len("voice-")+32 {
					t.Fatalf("resolveChatID = %q, want voice- plus 32 hex chars", got)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
			for key, value := range tt.headers {
				req.Header.Set(key, value)
			}
			tt.check(t, resolveChatID(req))
		})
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
