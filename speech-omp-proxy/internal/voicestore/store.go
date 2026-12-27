// Package voicestore persists the spoken turns of each voice conversation in
// SQLite. It mirrors what the user hears through Open WebUI: every voice
// message travels Open WebUI -> LiveKit -> this store, so the store's chat for
// a given chat_id matches exactly what the Open WebUI chat shows.
package voicestore

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Turn is one spoken message in a voice conversation.
type Turn struct {
	Role string `json:"role"` // "user" or "assistant"
	Text string `json:"text"`
	TS   int64  `json:"ts"` // unix milliseconds
}

// Store is a SQLite-backed record of voice turns keyed by chat id.
type Store struct {
	db *sql.DB
}

// Open opens (creating if needed) the SQLite database at path and ensures the
// schema exists.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("voicestore: open %s: %w", path, err)
	}
	// SQLite allows one writer; serialize access and keep the pool small.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS voice_turns (
			chat_id TEXT NOT NULL,
			role    TEXT NOT NULL,
			text    TEXT NOT NULL,
			ts      INTEGER NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_turns_chat ON voice_turns(chat_id, ts);
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("voicestore: schema: %w", err)
	}
	return &Store{db: db}, nil
}

// Append records one spoken turn for chatID at the current time.
func (s *Store) Append(chatID, role, text string) error {
	if chatID == "" || text == "" {
		return nil
	}
	if role != "user" && role != "assistant" {
		return fmt.Errorf("voicestore: invalid role %q", role)
	}
	_, err := s.db.Exec(
		`INSERT INTO voice_turns (chat_id, role, text, ts) VALUES (?, ?, ?, ?)`,
		chatID, role, text, time.Now().UnixMilli(),
	)
	if err != nil {
		return fmt.Errorf("voicestore: append: %w", err)
	}
	return nil
}

// Recent returns the last limit turns for chatID, oldest first.
func (s *Store) Recent(chatID string, limit int) ([]Turn, error) {
	if chatID == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.db.Query(
		`SELECT role, text, ts FROM voice_turns WHERE chat_id = ? ORDER BY ts DESC, rowid DESC LIMIT ?`,
		chatID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("voicestore: recent: %w", err)
	}
	defer rows.Close()

	var turns []Turn
	for rows.Next() {
		var t Turn
		if err := rows.Scan(&t.Role, &t.Text, &t.TS); err != nil {
			return nil, fmt.Errorf("voicestore: scan: %w", err)
		}
		turns = append(turns, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("voicestore: rows: %w", err)
	}
	// Query returns newest-first; callers want chronological order.
	for i, j := 0, len(turns)-1; i < j; i, j = i+1, j-1 {
		turns[i], turns[j] = turns[j], turns[i]
	}
	return turns, nil
}

// SearchTurn is a voice turn matched by Search, carrying its chat id.
type SearchTurn struct {
	ChatID string `json:"chat_id"`
	Role   string `json:"role"`
	Text   string `json:"text"`
	TS     int64  `json:"ts"`
}

// Search returns up to limit turns whose text contains query (case-insensitive),
// newest first, across all chats or just chatID when it is non-empty.
func (s *Store) Search(query, chatID string, limit int) ([]SearchTurn, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	pattern := "%" + query + "%"
	where := ""
	args := []any{pattern}
	if chatID != "" {
		where = " AND chat_id = ?"
		args = append(args, chatID)
	}
	args = append(args, limit)
	rows, err := s.db.Query(
		`SELECT chat_id, role, text, ts FROM voice_turns WHERE text LIKE ?`+where+
			` ORDER BY ts DESC, rowid DESC LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("voicestore: search: %w", err)
	}
	defer rows.Close()

	var turns []SearchTurn
	for rows.Next() {
		var t SearchTurn
		if err := rows.Scan(&t.ChatID, &t.Role, &t.Text, &t.TS); err != nil {
			return nil, fmt.Errorf("voicestore: scan: %w", err)
		}
		turns = append(turns, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("voicestore: rows: %w", err)
	}
	return turns, nil
}

// Clear deletes all turns for chatID.
func (s *Store) Clear(chatID string) error {
	if chatID == "" {
		return nil
	}
	_, err := s.db.Exec("DELETE FROM voice_turns WHERE chat_id = ?", chatID)
	if err != nil {
		return fmt.Errorf("voicestore: clear: %w", err)
	}
	return nil
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }
