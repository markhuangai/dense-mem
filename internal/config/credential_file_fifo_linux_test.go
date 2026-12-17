package config

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCredentialFileFIFO(t *testing.T) {
	const marker = "DENSE_MEM_TEST_CREDENTIAL_FIFO"
	if path := os.Getenv(marker); path != "" {
		t.Setenv(configFileKey, path)
		_, err := Load()
		require.ErrorContains(t, err, "regular YAML file")
		for _, field := range []string{"AI_API_KEY", "AI_VERIFIER_API_KEY", "AI_DECISION_API_KEY"} {
			t.Setenv(field+"_FILE", path)
			_, err := inputs(nil).loadCredentialFile(field, "")
			var typed *ValidationError
			require.ErrorAs(t, err, &typed)
			require.Equal(t, field+"_FILE", typed.Field)
			require.Contains(t, typed.Message, "mount a readable regular credential file")
			require.NotContains(t, err.Error(), path)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "synthetic-fifo")
	require.NoError(t, syscall.Mkfifo(path, 0600))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCredentialFileFIFO$")
	command.Env = append(os.Environ(), marker+"="+path)
	output, err := command.CombinedOutput()
	require.NoError(t, ctx.Err(), "FIFO rejection must not block")
	require.NoError(t, err, "%s", output)
}
