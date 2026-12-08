package trace

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestLogAtPreservesDeferredEventTimestamp(t *testing.T) {
	sink, err := NewSink(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := sink.Open("t-deferred")
	if err != nil {
		t.Fatal(err)
	}
	w.LogAt(123, "turn_start", "t-deferred", "c1", map[string]any{"evidence_order": "fuse_desc"})
	w.Log("retrieve", "t-deferred", "c1", map[string]any{"n": 1})
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(sink.Path("t-deferred"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("trace 行数=%d, want 2", len(lines))
	}
	var first, second Line
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatal(err)
	}
	if first.Ts != 123 || first.Kind != "turn_start" || second.Kind != "retrieve" || second.Ts < first.Ts {
		t.Fatalf("暂存事件时间/顺序错误: first=%+v second=%+v", first, second)
	}
}
