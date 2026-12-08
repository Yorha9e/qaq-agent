// Package trace 是运行记录的 JSONL sink（对应设计 §6.1 / 硬约束 7）：
// 每轮一份 traces/<trace_id>.jsonl，append-only；与 log/slog 日志分离。
// 记录 prompt 版本 / hits / credit 分解 / 动作 / token usage / correlation_id。
package trace

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Sink 管理 trace 目录。
type Sink struct {
	dir string
}

// NewSink 建 sink。目录**延迟创建**（首次 Open 时才建）——
// 不写 trace 的命令（如 ingest/feedback）不会在当前工作目录/语料目录留下空目录。
func NewSink(dir string) (*Sink, error) {
	if dir == "" {
		dir = "traces"
	}
	return &Sink{dir: dir}, nil
}

// Writer 是单轮 trace 的写入器（打开→多行→关闭）。
type Writer struct {
	f   *os.File
	buf *bufio.Writer
}

// Open 打开（追加）某轮的 trace 文件（首次调用时创建目录）。
func (s *Sink) Open(traceID string) (*Writer, error) {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return nil, fmt.Errorf("trace: mkdir %s: %w", s.dir, err)
	}
	path := filepath.Join(s.dir, traceID+".jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("trace: open %s: %w", path, err)
	}
	return &Writer{f: f, buf: bufio.NewWriter(f)}, nil
}

// Line 是一条 trace 记录。
type Line struct {
	Ts            int64          `json:"ts"`
	Kind          string         `json:"kind"`
	TraceID       string         `json:"trace_id"`
	CorrelationID string         `json:"correlation_id,omitempty"`
	Fields        map[string]any `json:"fields,omitempty"`
}

// Log 追加一行（kind + 字段）。
func (w *Writer) Log(kind, traceID, corrID string, fields map[string]any) {
	w.LogAt(time.Now().UnixMilli(), kind, traceID, corrID, fields)
}

// LogAt 追加一行并保留调用方记录的事件时间；用于暂存后回放的 trace 事件，
// 避免 turn_start 因等待检索元数据而丢失原始阶段耗时。
func (w *Writer) LogAt(ts int64, kind, traceID, corrID string, fields map[string]any) {
	line := Line{
		Ts: ts, Kind: kind, TraceID: traceID,
		CorrelationID: corrID, Fields: fields,
	}
	b, err := json.Marshal(line)
	if err != nil {
		return
	}
	_, _ = w.buf.Write(b)
	_ = w.buf.WriteByte('\n')
}

// Close flush + fsync + 关闭（防泄漏句柄）。
func (w *Writer) Close() error {
	if err := w.buf.Flush(); err != nil {
		_ = w.f.Close()
		return err
	}
	if err := w.f.Sync(); err != nil {
		_ = w.f.Close()
		return err
	}
	return w.f.Close()
}

// Path 返回某轮 trace 文件路径。
func (s *Sink) Path(traceID string) string { return filepath.Join(s.dir, traceID+".jsonl") }
