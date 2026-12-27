package ompagent

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// SessionStore persists Open WebUI chat IDs to OMP session UUIDs.
type SessionStore struct {
	path     string
	mu       sync.Mutex
	sessions map[string]string
}

// LoadSessionStore loads a session map, treating a missing file as an empty map.
func LoadSessionStore(path string) (*SessionStore, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("session store path is empty")
	}
	sessions := make(map[string]string)
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read session store: %w", err)
	}
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		if unmarshalErr := json.Unmarshal(raw, &sessions); unmarshalErr != nil {
			return nil, fmt.Errorf("parse session store %s: %w", path, unmarshalErr)
		}
		if sessions == nil {
			sessions = make(map[string]string)
		}
	}
	return &SessionStore{path: path, sessions: sessions}, nil
}

// IDFor returns the persistent OMP session UUID for chatID, creating and saving one when absent.
func (s *SessionStore) IDFor(chatID string) (string, error) {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return "", errors.New("chat id is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if id, found := s.sessions[chatID]; found {
		return id, nil
	}
	id, err := newSessionUUID()
	if err != nil {
		return "", err
	}
	s.sessions[chatID] = id
	if err := s.saveLocked(); err != nil {
		delete(s.sessions, chatID)
		return "", err
	}
	return id, nil
}

// Lookup returns the stored OMP session UUID for chatID without creating one.
func (s *SessionStore) Lookup(chatID string) (string, bool) {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id, found := s.sessions[chatID]
	return id, found
}

// All returns a copy of every chat-to-session mapping currently stored.
func (s *SessionStore) All() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.sessions))
	for chatID, sessionID := range s.sessions {
		out[chatID] = sessionID
	}
	return out
}

// Bind stores a chat-to-session mapping, refusing to replace an existing mapping.
func (s *SessionStore) Bind(chatID, sessionID string) error {
	chatID = strings.TrimSpace(chatID)
	sessionID = strings.TrimSpace(sessionID)
	if chatID == "" {
		return errors.New("chat id is empty")
	}
	if sessionID == "" {
		return errors.New("session id is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, found := s.sessions[chatID]; found {
		return fmt.Errorf("chat %s is already mapped", chatID)
	}
	s.sessions[chatID] = sessionID
	if err := s.saveLocked(); err != nil {
		delete(s.sessions, chatID)
		return err
	}
	return nil
}

// New mints a fresh OMP session UUID for chatID, replacing any existing mapping,
// and returns the new session id. The next task for the chat relaunches OMP on it.
// A failed write restores the prior mapping so memory never diverges from disk.
func (s *SessionStore) New(chatID string) (string, error) {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return "", errors.New("chat id is empty")
	}
	id, err := newSessionUUID()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prior, hadPrior := s.sessions[chatID]
	s.sessions[chatID] = id
	if err := s.saveLocked(); err != nil {
		if hadPrior {
			s.sessions[chatID] = prior
		} else {
			delete(s.sessions, chatID)
		}
		return "", err
	}
	return id, nil
}

// Switch points chatID at an existing or new OMP session id, replacing the mapping.
// A failed write restores the prior mapping so memory never diverges from disk.
func (s *SessionStore) Switch(chatID, sessionID string) error {
	chatID = strings.TrimSpace(chatID)
	sessionID = strings.TrimSpace(sessionID)
	if chatID == "" {
		return errors.New("chat id is empty")
	}
	if sessionID == "" {
		return errors.New("session id is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prior, hadPrior := s.sessions[chatID]
	s.sessions[chatID] = sessionID
	if err := s.saveLocked(); err != nil {
		if hadPrior {
			s.sessions[chatID] = prior
		} else {
			delete(s.sessions, chatID)
		}
		return err
	}
	return nil
}

// Swap exchanges the session mappings of two chats so each resumes the other's
// transcript. Both chats must already be mapped. A failed write restores both
// prior mappings so memory never diverges from disk.
func (s *SessionStore) Swap(chatIDA, chatIDB string) error {
	chatIDA = strings.TrimSpace(chatIDA)
	chatIDB = strings.TrimSpace(chatIDB)
	if chatIDA == "" || chatIDB == "" {
		return errors.New("both chat ids are required")
	}
	if chatIDA == chatIDB {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, okA := s.sessions[chatIDA]
	b, okB := s.sessions[chatIDB]
	if !okA || !okB {
		return fmt.Errorf("both chats must be mapped: %s=%t %s=%t", chatIDA, okA, chatIDB, okB)
	}
	s.sessions[chatIDA] = b
	s.sessions[chatIDB] = a
	if err := s.saveLocked(); err != nil {
		s.sessions[chatIDA] = a
		s.sessions[chatIDB] = b
		return err
	}
	return nil
}

func (s *SessionStore) saveLocked() error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create session store directory: %w", err)
	}
	encoded, err := json.MarshalIndent(s.sessions, "", "  ")
	if err != nil {
		return fmt.Errorf("encode session store: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".sessions-*.json")
	if err != nil {
		return fmt.Errorf("create session store temp file: %w", err)
	}
	tmpName := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(append(encoded, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write session store temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close session store temp file: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("replace session store: %w", err)
	}
	renamed = true
	return nil
}

func newSessionUUID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate session UUID: %w", err)
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16]), nil
}
