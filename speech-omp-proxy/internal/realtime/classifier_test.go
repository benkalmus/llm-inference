package realtime

import "testing"

func TestIsInterrupt(t *testing.T) {
	tests := []struct {
		name string
		text string
		want bool
	}{
		{name: "bare-stop", text: "Stop.", want: true},
		{name: "stop-that", text: "Stop that!", want: true},
		{name: "stop-talking", text: "stop talking", want: true},
		{name: "please-stop-right-now", text: "Please stop right now.", want: true},
		{name: "cancel-it", text: "Cancel it.", want: true},
		{name: "can-you-cancel-that", text: "Can you cancel that, please?", want: true},
		{name: "abort", text: "Abort.", want: true},
		{name: "hang-on-a-second", text: "Hang on a second.", want: true},
		{name: "hold-on", text: "Hold on!", want: true},
		{name: "never-mind", text: "Never mind.", want: true},
		{name: "forget-about-it", text: "Forget about it.", want: true},
		{name: "wait-a-moment", text: "Wait a moment", want: true},
		{name: "rejects-dont-stop-service", text: "Don't stop the service.", want: false},
		{name: "rejects-stop-mid-sentence", text: "I said stop that already.", want: false},
		{name: "rejects-stop-service-request", text: "Stop the nginx service.", want: false},
		{name: "rejects-cancel-deployment", text: "Cancel the deployment.", want: false},
		{name: "rejects-later-cancel", text: "We should cancel it after lunch.", want: false},
		{name: "rejects-empty", text: "   ", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsInterrupt(tt.text); got != tt.want {
				t.Fatalf("IsInterrupt(%q) = %v, want %v", tt.text, got, tt.want)
			}
		})
	}
}
