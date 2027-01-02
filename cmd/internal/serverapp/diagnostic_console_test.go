package serverapp

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func captureDiagnosticConsole(t *testing.T, run func()) (string, []map[string]any) {
	t.Helper()
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	previous := os.Stdout
	os.Stdout = writer
	done := make(chan []byte, 1)
	go func() { body, _ := io.ReadAll(reader); done <- body }()
	defer func() { os.Stdout = previous; _ = writer.Close(); _ = reader.Close() }()
	run()
	require.NoError(t, writer.Close())
	os.Stdout = previous
	body := <-done
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record), line)
		records = append(records, record)
	}
	return string(body), records
}
