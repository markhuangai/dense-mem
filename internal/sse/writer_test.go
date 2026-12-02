package sse

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

type responseWithoutFlush struct{ http.ResponseWriter }

type failingResponse struct{ *httptest.ResponseRecorder }

func (failingResponse) Write([]byte) (int, error)       { return 0, http.ErrHandlerTimeout }
func (failingResponse) WriteString(string) (int, error) { return 0, http.ErrHandlerTimeout }

func TestSSEWriterFlushesCommentsAndOneTerminalFrame(t *testing.T) {
	response := httptest.NewRecorder()
	writer, err := NewSSEWriter(response)
	require.NoError(t, err)
	require.Equal(t, "text/event-stream", response.Header().Get("Content-Type"))
	require.Equal(t, "no-cache", response.Header().Get("Cache-Control"))
	require.Equal(t, "keep-alive", response.Header().Get("Connection"))
	require.NoError(t, writer.WriteComment("keepalive"))
	require.True(t, response.Flushed)
	response.Flushed = false
	require.NoError(t, writer.WriteTimeout())
	require.True(t, response.Flushed)
	require.ErrorIs(t, writer.WriteComment("keepalive"), ErrStreamClosed)
	require.ErrorIs(t, writer.WriteTimeout(), ErrStreamClosed)
	require.Equal(t, ": keepalive\n\nevent: done\ndata: {\"reason\":\"max_duration_exceeded\"}\n\n", response.Body.String())
}

func TestSSEWriterReportsWriteAndFlushSupportErrors(t *testing.T) {
	response := httptest.NewRecorder()
	_, err := NewSSEWriter(responseWithoutFlush{response})
	require.ErrorIs(t, err, ErrFlusherNotSupported)
	writer, err := NewSSEWriter(failingResponse{response})
	require.NoError(t, err)
	require.ErrorIs(t, writer.WriteComment("keepalive"), http.ErrHandlerTimeout)
	require.ErrorIs(t, writer.WriteTimeout(), http.ErrHandlerTimeout)
	require.ErrorIs(t, writer.WriteTimeout(), ErrStreamClosed)
	require.False(t, response.Flushed)
}
