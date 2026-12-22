package http

import (
	"encoding/json"
	"errors"
	"github.com/markhuangai/dense-mem/internal/config"
	search "github.com/markhuangai/dense-mem/internal/search"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHeadingUnitStatus(t *testing.T) {
	status := &search.SearchConvergence{}
	raw, err := json.Marshal(toControlSearchConvergence(status))
	require.NoError(t, err)
	require.NotContains(t, string(raw), "headings")
	status.Headings = &search.HeadingStatus{Remaining: 3, Retrying: 1, Vectors: 7}
	raw, err = json.Marshal(toControlSearchConvergence(status))
	require.NoError(t, err)
	require.Contains(t, string(raw), `"remaining":3`)
	require.Contains(t, string(raw), `"vectors":7`)
}

func TestHeadingUnitStatusAccess(t *testing.T) {
	for _, tc := range []struct {
		name, token string
		failure     error
		code        int
	}{
		{"owner", "secret", nil, http.StatusOK},
		{"absent", "", nil, http.StatusUnauthorized},
		{"unavailable", "secret", errors.New("private text"), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := controlSearchConvergenceReader{value: &search.SearchConvergence{Headings: &search.HeadingStatus{Discovered: true, Completed: 7}}, err: tc.failure}
			portal, err := NewControlPortalServerWithServices(&config.Config{ControlPortalToken: "secret"}, &controlProfileSvc{}, &controlKeySvc{}, nil, ControlPortalServices{Convergence: reader}, HealthConfig{}, &controlSearchLogger{})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodGet, "/control/api/search/convergence", nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			rec := httptest.NewRecorder()
			portal.ServeHTTP(rec, req)
			require.Equal(t, tc.code, rec.Code)
			require.NotContains(t, rec.Body.String(), "private text")
			require.Equal(t, tc.code == http.StatusOK, strings.Contains(rec.Body.String(), `"completed":7`))
		})
	}
}
