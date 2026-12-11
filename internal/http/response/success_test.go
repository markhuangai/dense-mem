package response_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/markhuangai/dense-mem/internal/http/response"
	"github.com/stretchr/testify/require"
)

func TestSuccessHelpers(t *testing.T) {
	e := echo.New()

	t.Run("SuccessOK", func(t *testing.T) {
		rec := httptest.NewRecorder()
		ctx := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)

		err := response.SuccessOK(ctx, map[string]string{"id": "ok"})

		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, `{"data":{"id":"ok"}}`, rec.Body.String())
	})

	t.Run("SuccessCreated", func(t *testing.T) {
		rec := httptest.NewRecorder()
		ctx := e.NewContext(httptest.NewRequest(http.MethodPost, "/", nil), rec)

		err := response.SuccessCreated(ctx, "created")

		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, rec.Code)
		require.JSONEq(t, `{"data":"created"}`, rec.Body.String())
	})

	t.Run("PaginatedOK", func(t *testing.T) {
		rec := httptest.NewRecorder()
		ctx := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)

		err := response.PaginatedOK(ctx, []string{"first"}, response.Pagination{Limit: 25, Offset: 50, Total: 76})

		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, `{"data":["first"],"pagination":{"limit":25,"offset":50,"total":76}}`, rec.Body.String())
	})

	t.Run("SuccessNoContent", func(t *testing.T) {
		rec := httptest.NewRecorder()
		ctx := e.NewContext(httptest.NewRequest(http.MethodDelete, "/", nil), rec)

		err := response.SuccessNoContent(ctx)

		require.NoError(t, err)
		require.Equal(t, http.StatusNoContent, rec.Code)
		require.Empty(t, rec.Body.String())
	})
}

func TestRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delay time.Duration
		want  string
	}{
		{"subsecond", 200 * time.Millisecond, "1"},
		{"fractional", 10800 * time.Millisecond, "11"},
		{"exact", 10 * time.Second, "10"},
		{"now", 0, "0"},
		{"expired", -200 * time.Millisecond, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				require.Equal(t, tc.want, response.RetryAfter(time.Now().Add(tc.delay)))
			})
		})
	}
}
