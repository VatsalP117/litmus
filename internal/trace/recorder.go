package trace

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Event represents one step in a Litmus flight-recorder trace (.litmus/trace.json).
type Event struct {
	Timestamp time.Time      `json:"timestamp"`
	Stage     string         `json:"stage"` // setup | analyzer | llm | skeptic | publish
	Component string         `json:"component"`
	Message   string         `json:"message"`
	Duration  time.Duration  `json:"duration_ns,omitempty"`
	Meta      map[string]any `json:"meta,omitempty"`
}

// Recorder safely accumulates structured execution traces across concurrent plugins.
type Recorder struct {
	mu        sync.Mutex
	StartedAt time.Time `json:"started_at"`
	Events    []Event   `json:"events"`
}

func NewRecorder() *Recorder {
	return &Recorder{
		StartedAt: time.Now().UTC(),
		Events:    make([]Event, 0, 32),
	}
}

func (r *Recorder) Record(stage, component, message string, dur time.Duration, meta map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Events = append(r.Events, Event{
		Timestamp: time.Now().UTC(),
		Stage:     stage,
		Component: component,
		Message:   message,
		Duration:  dur,
		Meta:      meta,
	})
}

func (r *Recorder) WriteFile(path string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("trace: mkdir %s: %w", filepath.Dir(path), err)
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("trace: marshal: %w", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("trace: write %s: %w", path, err)
	}
	return nil
}
