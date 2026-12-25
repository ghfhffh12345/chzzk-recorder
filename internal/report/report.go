package report

import (
	"encoding/json"
	"os"
	"sync"
	"time"
)

// Event represents a URL- and cookie-free continuity event matching Chzzk-Rekoda's schema.
type Event struct {
	Version           int     `json:"version"`
	Kind              string  `json:"kind"`
	LiveID            int64   `json:"live_id"`
	Rendition         string  `json:"rendition"`
	ChannelID         string  `json:"channel_id,omitempty"`
	ObservedAt        string  `json:"observed_at,omitempty"`
	At                string  `json:"at,omitempty"`
	From              string  `json:"from,omitempty"`
	To                string  `json:"to,omitempty"`
	ResumeFrom        string  `json:"resume_from,omitempty"`
	RecoveryDeadline  string  `json:"recovery_deadline,omitempty"`
	AfterGap          *bool   `json:"after_gap,omitempty"`
	Reason            string  `json:"reason,omitempty"`
	CDN               string  `json:"cdn,omitempty"`
	Mode              string  `json:"mode,omitempty"`
	State             string  `json:"state,omitempty"`
	IndependentCDN    *bool   `json:"independent_cdn,omitempty"`
	Stage             string  `json:"stage,omitempty"`
	Role              string  `json:"role,omitempty"`
	Category          string  `json:"category,omitempty"`
	Status            int     `json:"status,omitempty"`
	Sequence          *uint64 `json:"sequence,omitempty"`
	Playlist          string  `json:"playlist,omitempty"`
	RequestedSeconds  *int     `json:"requested_seconds,omitempty"`
	AvailableSeconds  *float64 `json:"available_seconds,omitempty"`
	TimeMachineActive *bool    `json:"time_machine_active,omitempty"`
	FileName          string   `json:"file_name,omitempty"`
	Bytes             *int64   `json:"bytes,omitempty"`
	Attempt           *int     `json:"attempt,omitempty"`
	InputCount        *int     `json:"input_count,omitempty"`
	DurationSeconds   *float64 `json:"duration_seconds,omitempty"`
}

// Writer appends validated JSONL continuity events to disk.
type Writer struct {
	mu     sync.Mutex
	file   *os.File
	failed bool
}

// Open creates or appends to a continuity JSONL report file.
func Open(path string) (*Writer, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &Writer{file: f}, nil
}

// Write serializes one event as a single JSON line.
func (w *Writer) Write(ev Event) {
	if w == nil {
		return
	}
	ev.Version = 1
	if ev.ObservedAt == "" {
		ev.ObservedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return
	}
	line = append(line, '\n')
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil || w.failed {
		return
	}
	if _, err := w.file.Write(line); err != nil {
		w.failed = true
	}
}

// Close closes the underlying report file.
func (w *Writer) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}
