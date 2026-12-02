package sse

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
)

var (
	ErrFlusherNotSupported = errors.New("http.Flusher not supported by ResponseWriter")
	ErrStreamClosed        = errors.New("SSE stream is closed")
)

type SSEWriter interface {
	WriteTimeout() error
	WriteComment(text string) error
}

type sseWriter struct {
	writer  http.ResponseWriter
	flusher http.Flusher
	closed  bool
	mu      sync.Mutex
}

func NewSSEWriter(writer http.ResponseWriter) (SSEWriter, error) {
	flusher, ok := writer.(http.Flusher)
	if !ok {
		return nil, ErrFlusherNotSupported
	}
	writer.Header().Set("Content-Type", "text/event-stream")
	writer.Header().Set("Cache-Control", "no-cache")
	writer.Header().Set("Connection", "keep-alive")

	return &sseWriter{writer: writer, flusher: flusher}, nil
}

func (writer *sseWriter) WriteTimeout() error {
	return writer.writeFrame("event: done\ndata: {\"reason\":\"max_duration_exceeded\"}\n\n", true)
}

func (writer *sseWriter) WriteComment(text string) error {
	return writer.writeFrame(": "+text+"\n\n", false)
}

func (writer *sseWriter) writeFrame(frame string, terminal bool) error {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if writer.closed {
		return ErrStreamClosed
	}
	writer.closed = terminal
	if _, err := io.WriteString(writer.writer, frame); err != nil {
		return fmt.Errorf("write SSE frame: %w", err)
	}
	writer.flusher.Flush()
	return nil
}
