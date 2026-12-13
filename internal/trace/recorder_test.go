package trace

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestRecorderConcurrentAndWrite(t *testing.T) {
	r := NewRecorder()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Record("analyzer", "x", "msg", 0, map[string]any{"k": 1})
		}()
	}
	wg.Wait()
	r.SetSummary("kept", 1)
	r.Finish()

	path := filepath.Join(t.TempDir(), ".litmus", "trace.json")
	if err := r.WriteFile(path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Version    int            `json:"version"`
		FinishedAt string         `json:"finished_at"`
		Summary    map[string]any `json:"summary"`
		Events     []Event        `json:"events"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Version != SchemaVersion || len(got.Events) != 50 || got.Summary["kept"] != 1.0 || got.FinishedAt == "" {
		t.Fatalf("trace = %+v", got)
	}
}
