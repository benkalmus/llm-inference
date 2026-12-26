package main

import (
	"slices"
	"testing"
)

func TestBuildOmpCommandIncludesSessionID(t *testing.T) {
	cfg := config{ompBin: "omp", ompCwd: "/tmp", ompModel: "provider/model", voicePrompt: "voice rules"}
	sessionID := "11111111-2222-4333-8444-555555555555"

	command := buildOmpCommand(cfg, sessionID)
	idx := slices.Index(command, "--session-id")
	if idx < 0 || idx+1 >= len(command) || command[idx+1] != sessionID {
		t.Fatalf("buildOmpCommand() = %v, want --session-id %s", command, sessionID)
	}

	legacy := buildOmpCommand(cfg, "")
	if slices.Contains(legacy, "--session-id") {
		t.Fatalf("buildOmpCommand(legacy) = %v, want no --session-id", legacy)
	}
}

func TestBuildOmpCommandIncludesOverlayConfig(t *testing.T) {
	cfg := config{ompBin: "omp", ompCwd: "/tmp", ompConfig: "/etc/voice-overlay.yml"}
	command := buildOmpCommand(cfg, "")
	idx := slices.Index(command, "--config")
	if idx < 0 || idx+1 >= len(command) || command[idx+1] != cfg.ompConfig {
		t.Fatalf("buildOmpCommand() = %v, want --config %s", command, cfg.ompConfig)
	}
}
