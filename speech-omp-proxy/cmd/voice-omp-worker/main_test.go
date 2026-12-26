package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestParseFlagsDefaults(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir() error = %v", err)
	}

	cfg, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags() error = %v", err)
	}
	if cfg.listen != "127.0.0.1:8770" {
		t.Fatalf("listen = %q, want 127.0.0.1:8770", cfg.listen)
	}
	wantSessionMap := filepath.Join(home, ".local", "state", "speech-omp-proxy", "sessions.json")
	if cfg.sessionMap != wantSessionMap {
		t.Fatalf("sessionMap = %q, want %q", cfg.sessionMap, wantSessionMap)
	}
}

func TestParseFlagsOverrides(t *testing.T) {
	args := []string{
		"--listen", "127.0.0.1:9999",
		"--omp-bin", "/opt/omp",
		"--omp-cwd", "/work",
		"--omp-config", "/etc/omp.yml",
		"--omp-model", "provider/model",
		"--session-map", "/tmp/sessions.json",
	}
	cfg, err := parseFlags(args)
	if err != nil {
		t.Fatalf("parseFlags() error = %v", err)
	}
	if cfg.listen != "127.0.0.1:9999" || cfg.ompBin != "/opt/omp" || cfg.ompCwd != "/work" ||
		cfg.ompConfig != "/etc/omp.yml" || cfg.ompModel != "provider/model" || cfg.sessionMap != "/tmp/sessions.json" {
		t.Fatalf("parseFlags() = %+v, want all overrides applied", cfg)
	}
}

func TestBuildOmpCommand(t *testing.T) {
	tests := []struct {
		name            string
		cfg             config
		sessionID       string
		wantSessionFlag bool
	}{
		{
			name:            "includes-session-id",
			cfg:             config{ompBin: "omp", ompCwd: "/tmp", ompConfig: "/etc/overlay.yml", ompModel: "provider/model"},
			sessionID:       "11111111-2222-4333-8444-555555555555",
			wantSessionFlag: true,
		},
		{
			name:            "omits-session-id-when-empty",
			cfg:             config{ompBin: "omp", ompCwd: "/tmp"},
			sessionID:       "",
			wantSessionFlag: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			command := buildOmpCommand(tt.cfg, tt.sessionID)
			idx := slices.Index(command, "--session-id")
			if tt.wantSessionFlag {
				if idx < 0 || idx+1 >= len(command) || command[idx+1] != tt.sessionID {
					t.Fatalf("buildOmpCommand() = %v, want --session-id %s", command, tt.sessionID)
				}
			} else if idx >= 0 {
				t.Fatalf("buildOmpCommand() = %v, want no --session-id", command)
			}
			if tt.cfg.ompConfig != "" && !slices.Contains(command, tt.cfg.ompConfig) {
				t.Fatalf("buildOmpCommand() = %v, want --config %s", command, tt.cfg.ompConfig)
			}
			if tt.cfg.ompModel != "" && !slices.Contains(command, tt.cfg.ompModel) {
				t.Fatalf("buildOmpCommand() = %v, want --model %s", command, tt.cfg.ompModel)
			}
		})
	}
}
