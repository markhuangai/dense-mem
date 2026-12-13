package observability

import (
	"bytes"
	"encoding/json"
	"github.com/stretchr/testify/require"
	"log/slog"
	"net/url"
	"testing"
)

func TestSSOZITADELCredentialProtectionAcrossLevelsAndSinks(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelInfo, LevelTrace} {
		t.Run(level.String(), func(t *testing.T) {
			const serviceSecret, accessToken = "zitadel-service-credential/+canary", "zitadel-machine-access/+canary"
			var console bytes.Buffer
			logger := NewConsoleWithProtector(level, NewCredentialProtector(serviceSecret), &console)
			sink := &recordingLogSink{}
			require.NoError(t, logger.AttachSink(sink))
			ctx := WithAuthenticationSecrets(t.Context(), accessToken)
			logger.InfoContext(ctx, "sso_entitlement_checked", String("state", "unavailable"), String("serialized_secret", url.QueryEscape(serviceSecret)), String("serialized_access", url.QueryEscape(accessToken)), String("password", "ordinary admitted value"))
			logger.TraceContext(ctx, "sso_lookup_step", String("state", "checking"))
			LogDiagnosticBody(ctx, logger.ContextSlog(), NewCredentialProtector(serviceSecret, accessToken), "sso_lookup_diagnostic", []byte(`{"password":"ordinary admitted text","authentication":"`+serviceSecret+`","access":"`+accessToken+`"}`), 1<<20)
			persisted, err := json.Marshal(sink.records)
			require.NoError(t, err)
			for _, value := range []string{serviceSecret, accessToken, url.QueryEscape(serviceSecret), url.QueryEscape(accessToken)} {
				require.NotContains(t, console.String(), value)
				require.NotContains(t, string(persisted), value)
			}
			require.Contains(t, console.String(), "ordinary admitted value")
			require.NotContains(t, string(persisted), "sso_lookup_diagnostic")
			if level == slog.LevelInfo {
				require.NotContains(t, console.String(), "sso_lookup_step")
				require.NotContains(t, console.String(), "sso_lookup_diagnostic")
			} else {
				require.Contains(t, console.String(), "sso_lookup_step")
				require.Contains(t, console.String(), "ordinary admitted text")
			}
		})
	}
}
