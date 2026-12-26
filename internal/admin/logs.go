package admin

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Line is one log entry.
type Line struct {
	Time    time.Time `json:"time"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
	Details string    `json:"details,omitempty"`
}

// LogBuffer keeps the newest log lines in memory for the panel.
type LogBuffer struct {
	mu    sync.Mutex
	lines []Line
	next  int
}

const logLines = 2000

// Handler passes every record on and keeps a copy.
func (b *LogBuffer) Handler(next slog.Handler) slog.Handler {
	return &logHandler{Handler: next, buffer: b}
}

func (b *LogBuffer) add(line Line) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.lines) < logLines {
		b.lines = append(b.lines, line)
		return
	}
	b.lines[b.next] = line
	b.next = (b.next + 1) % logLines
}

// Lines returns the newest matching lines first.
func (b *LogBuffer) Lines(minimum slog.Level, search string, limit int) []Line {
	b.mu.Lock()
	defer b.mu.Unlock()
	search = strings.ToLower(search)
	found := []Line{}
	for i := len(b.lines) - 1; i >= 0 && len(found) < limit; i-- {
		line := b.lines[(b.next+i)%len(b.lines)]
		var level slog.Level
		_ = level.UnmarshalText([]byte(line.Level))
		if level >= minimum && strings.Contains(strings.ToLower(line.Message+" "+line.Details), search) {
			found = append(found, line)
		}
	}
	return found
}

type logHandler struct {
	slog.Handler
	buffer *LogBuffer
	attrs  []slog.Attr
}

func (h *logHandler) Handle(ctx context.Context, record slog.Record) error {
	details := map[string]any{}
	add := func(attr slog.Attr) bool {
		value := attr.Value.Resolve().Any()
		if err, ok := value.(error); ok {
			value = err.Error()
		} else if duration, ok := value.(time.Duration); ok {
			value = duration.String()
		}
		details[attr.Key] = value
		return true
	}
	for _, attr := range h.attrs {
		add(attr)
	}
	record.Attrs(add)
	line := Line{Time: record.Time, Level: record.Level.String(), Message: record.Message}
	if len(details) > 0 {
		if encoded, err := json.Marshal(details); err == nil {
			line.Details = string(encoded)
		}
	}
	h.buffer.add(line)
	return h.Handler.Handle(ctx, record)
}

func (h *logHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &logHandler{Handler: h.Handler.WithAttrs(attrs), buffer: h.buffer, attrs: append(h.attrs[:len(h.attrs):len(h.attrs)], attrs...)}
}

func (h *logHandler) WithGroup(name string) slog.Handler {
	return &logHandler{Handler: h.Handler.WithGroup(name), buffer: h.buffer, attrs: h.attrs}
}
