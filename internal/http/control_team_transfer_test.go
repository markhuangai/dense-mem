package http

import (
	"context"
	"encoding/json"
	"log/slog"
	nethttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/markhuangai/dense-mem/internal/config"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/observability"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"github.com/stretchr/testify/require"
)

func TestControlTeamTransferRequiresCookieAndCSRFWithoutHeaderFallback(t *testing.T) {
	repo := &tokenSessionHTTPRepository{controlIdentityHTTPRepository: newControlIdentityHTTPRepository(), sessions: make(map[string]struct {
		csrfHash string
		expires  time.Time
	})}
	identity := accessservice.NewControlIdentityService(repo, nil, accessservice.ControlIdentityConfig{ControlToken: "transfer-test-control"})
	session, err := identity.CreateTokenSession(context.Background(), "transfer-test-control")
	require.NoError(t, err)
	server := echo.New()
	server.HTTPErrorHandler = httperr.ErrorHandler
	var actors []transfer.Actor
	server.POST("/transfer", func(c *echo.Context) error {
		actors = append(actors, transferActor(c))
		return c.NoContent(nethttp.StatusNoContent)
	}, transferNoStore, controlTransferSession(identity, nil))
	for _, tc := range []struct {
		name   string
		cookie bool
		csrf   string
		header string
		want   int
	}{
		{"cookie and CSRF", true, session.CSRFToken, "", nethttp.StatusNoContent},
		{"no cookie", false, session.CSRFToken, "", nethttp.StatusUnauthorized},
		{"missing CSRF", true, "", "", nethttp.StatusUnauthorized},
		{"wrong CSRF", true, "different", "", nethttp.StatusUnauthorized},
		{"bearer plus cookie", true, session.CSRFToken, "Authorization", nethttp.StatusUnauthorized},
		{"control token plus cookie", true, session.CSRFToken, "X-Control-Portal-Token", nethttp.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(nethttp.MethodPost, "/transfer", strings.NewReader("{}"))
			if tc.cookie {
				request.AddCookie(&nethttp.Cookie{Name: accessservice.ControlSessionCookieName, Value: session.SessionToken})
			}
			request.Header.Set(accessservice.ControlCSRFHeaderName, tc.csrf)
			if tc.header != "" {
				request.Header[tc.header] = []string{""}
			}
			result := httptest.NewRecorder()
			server.ServeHTTP(result, request)
			require.Equal(t, tc.want, result.Code, result.Body.String())
			require.Equal(t, "no-store", result.Header().Get("Cache-Control"))
		})
	}
	require.Len(t, actors, 1)
	second, err := identity.CreateTokenSession(context.Background(), "transfer-test-control")
	require.NoError(t, err)
	actor, err := identity.ControlTransferActor(context.Background(), second.SessionToken, second.CSRFToken)
	require.NoError(t, err)
	require.NotEqual(t, actors[0].Reference, actor.Reference)
	for key, value := range repo.sessions {
		value.expires = time.Now().Add(-time.Minute)
		repo.sessions[key] = value
	}
	_, err = identity.ControlTransferActor(context.Background(), session.SessionToken, session.CSRFToken)
	require.Error(t, err)
}

type transferAdmissionLogs struct {
	console lockedBuffer
	records []observability.LogRecord
}

func (l *transferAdmissionLogs) WriteLog(_ context.Context, record observability.LogRecord) error {
	l.records = append(l.records, record)
	return nil
}

func (l *transferAdmissionLogs) logger(t *testing.T) *observability.Logger {
	t.Helper()
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, observability.NewCredentialProtector(), &l.console)
	require.NoError(t, logger.AttachSink(l))
	return logger
}

func (l *transferAdmissionLogs) requireRejection(t *testing.T, response *httptest.ResponseRecorder, stage, reason string, verified bool) {
	t.Helper()
	var payload httperr.APIError
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &payload))
	require.NoError(t, uuid.Validate(payload.CorrelationID))
	require.Equal(t, payload.CorrelationID, response.Header().Get(httpmw.CorrelationIDHeader))
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	const event = "transfer_admission_rejected"
	var warnings []observability.LogRecord
	for _, record := range l.records {
		if record.Message == event && record.CorrelationID == payload.CorrelationID {
			warnings = append(warnings, record)
		}
	}
	require.Len(t, warnings, 1)
	require.Equal(t, "WARN", warnings[0].Severity)
	require.Equal(t, stage, warnings[0].Attrs["stage"])
	require.Equal(t, reason, warnings[0].Attrs["reason"])
	require.NotContains(t, warnings[0].Attrs, "operator_identity_id")
	if verified {
		require.Equal(t, "token_session", warnings[0].Attrs["actor_class"])
	} else {
		require.NotContains(t, warnings[0].Attrs, "actor_class")
	}
	requireLogRecord(t, l.console.records(t, event), map[string]any{
		"level": "WARN", "correlation_id": payload.CorrelationID, "stage": stage, "reason": reason,
	})
}

func (l *transferAdmissionLogs) requireProtected(t *testing.T, canaries ...string) {
	t.Helper()
	operations, err := json.Marshal(l.records)
	require.NoError(t, err)
	for _, canary := range canaries {
		require.False(t, strings.Contains(string(operations), canary), "operation log contains request data")
		require.False(t, strings.Contains(l.console.buf.String(), canary), "console contains request data")
	}
}

func TestControlTeamTransferAdmissionWarnsWithoutUnverifiedAttribution(t *testing.T) {
	const token = "transfer-authentication-canary"
	repo := &tokenSessionHTTPRepository{controlIdentityHTTPRepository: newControlIdentityHTTPRepository(), sessions: make(map[string]struct {
		csrfHash string
		expires  time.Time
	})}
	identity := accessservice.NewControlIdentityService(repo, nil, accessservice.ControlIdentityConfig{ControlToken: token})
	session, err := identity.CreateTokenSession(t.Context(), token)
	require.NoError(t, err)
	rotated := accessservice.NewControlIdentityService(repo, nil, accessservice.ControlIdentityConfig{ControlToken: "rotated-control"})
	logs := &transferAdmissionLogs{}
	server, err := NewControlPortalServerWithServices(&config.Config{ControlPortalToken: token, HTTPMaxBodyBytes: 256},
		&controlProfileSvc{}, &controlKeySvc{}, nil, ControlPortalServices{
			ControlIdentity: identity, TeamTransfer: transfer.NewService(nil, nil, rotated, nil, nil),
		}, HealthConfig{}, logs.logger(t))
	require.NoError(t, err)
	pairingID := uuid.NewString()
	body := `{"pairing_id":"` + pairingID + `","choice":"opaque-choice-canary","destination_name":"private-team-canary"}`
	for _, tc := range []struct {
		name, cookie, csrf, header, query, body string
		status                                  int
		stage, reason                           string
		verified                                bool
	}{
		{"missing session", "", session.CSRFToken, "", "", body, 401, "control_session", "invalid_session", false},
		{"unknown session", "token.session-canary", session.CSRFToken, "", "", body, 401, "control_session", "invalid_session", false},
		{"missing CSRF", session.SessionToken, "", "", "", body, 401, "control_session", "invalid_csrf", false},
		{"bad CSRF", session.SessionToken, "wrong-csrf-canary", "", "", body, 401, "control_session", "invalid_csrf", false},
		{"raw credentials", session.SessionToken, session.CSRFToken, "X-Control-Portal-Token", "", body, 401, "control_session", "raw_credentials", false},
		{"invalid bearer", "", "", "Authorization", "", body, 401, "control_session", "raw_credentials", false},
		{"query", session.SessionToken, session.CSRFToken, "", "?value=query-canary", body, 422, "control_request", "query_not_allowed", true},
		{"oversized", "", "", "", "", strings.Repeat(body, 4), 413, "request_body", "body_too_large", false},
		{"malformed", session.SessionToken, session.CSRFToken, "", "", body + " {}", 422, "control_body", "invalid_body", true},
		{"shape", session.SessionToken, session.CSRFToken, "", "", `{"choice":"opaque-choice-canary"}`, 422, "control_body", "invalid_shape", true},
		{"revoked authority", session.SessionToken, session.CSRFToken, "", "", body, 401, "control_selection", "selection_denied", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(nethttp.MethodPost, controlTransferPrefix+"preview"+tc.query, strings.NewReader(tc.body))
			req.Header.Set(httpmw.CorrelationIDHeader, "correlation-canary")
			req.Header.Set(accessservice.ControlCSRFHeaderName, tc.csrf)
			if tc.cookie != "" {
				req.AddCookie(&nethttp.Cookie{Name: accessservice.ControlSessionCookieName, Value: tc.cookie})
			}
			if tc.header == "Authorization" {
				req.Header.Set(tc.header, "Bearer bearer-canary")
			} else if tc.header != "" {
				req.Header.Set(tc.header, token)
			}
			response := httptest.NewRecorder()
			server.ServeHTTP(response, req)
			require.Equal(t, tc.status, response.Code)
			logs.requireRejection(t, response, tc.stage, tc.reason, tc.verified)
		})
	}
	logs.requireProtected(t, token, session.SessionToken, session.CSRFToken, pairingID, "canary")
}

type transferAdmissionPairings struct {
	transfer.Repository
	entries map[uuid.UUID]transfer.Pairing
}

func (s transferAdmissionPairings) GetPairing(_ context.Context, id uuid.UUID) (*transfer.Pairing, error) {
	pairing, ok := s.entries[id]
	if !ok {
		return nil, transfer.ErrNotFound
	}
	return &pairing, nil
}

func TestTeamTransferPeerAdmissionProtectsDenialsAndRateSubjects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &transferAdmissionLogs{}
		logger := logs.logger(t)
		cfg := &config.Config{HTTPMaxBodyBytes: 256, RateLimitPerMinute: 1}
		server := NewServer(cfg, logger, HealthConfig{})
		server.Use(httpmw.CorrelationIDMiddleware())
		limiter := accessservice.NewRateLimitService(&teamTransferCounter{values: map[string]int64{}})
		RegisterTeamTransferRoutes(server, transfer.NewService(transferAdmissionPairings{}, nil, nil, nil, nil), limiter, cfg, logger)
		pairingID := uuid.NewString()
		body := `{"pairing_id":"` + pairingID + `","envelope":"envelope-canary"}`
		untrustedID := uuid.NewString()
		for _, tc := range []struct {
			addr, header, query, body string
			status                    int
			stage, reason             string
		}{
			{"192.0.2.1", "Cookie", "", body, 401, "peer_request", "raw_credentials"},
			{"192.0.2.1", "", "", body, 429, "peer_ip_rate", "rate_limited"},
			{"192.0.2.2", "", "?value=query-canary", body, 401, "peer_request", "query_not_allowed"},
			{"192.0.2.3", "Content-Encoding", "", body, 401, "peer_request", "unsupported_encoding"},
			{"192.0.2.4", "", "", strings.Repeat(body, 5), 413, "request_body", "body_too_large"},
			{"192.0.2.5", "", "", body + " {}", 401, "peer_body", "invalid_body"},
			{"192.0.2.6", "", "", `{"envelope":"envelope-canary"}`, 401, "peer_body", "invalid_shape"},
			{"192.0.2.7", "", "", body, 401, "peer_authorization", "peer_denied"},
			{"192.0.2.8", "", "", body, 429, "peer_pairing_rate", "rate_limited"},
		} {
			req := httptest.NewRequest(nethttp.MethodPost, transfer.Route+tc.query, strings.NewReader(tc.body))
			req.RemoteAddr = tc.addr + ":65500"
			req.Header.Set(httpmw.CorrelationIDHeader, untrustedID)
			if tc.header != "" {
				req.Header.Set(tc.header, "header-canary")
			}
			response := httptest.NewRecorder()
			server.ServeHTTP(response, req)
			require.Equal(t, tc.status, response.Code, tc.reason)
			logs.requireRejection(t, response, tc.stage, tc.reason, false)
		}
		logs.requireProtected(t, untrustedID, pairingID, "canary")
	})
}

func TestTeamTransferAdmissionCoversEarlyBanAndUnavailableLimiterOnlyOnTransferRoutes(t *testing.T) {
	logs := &transferAdmissionLogs{}
	logger := logs.logger(t)
	service := transfer.NewService(nil, nil, nil, nil, nil)
	server := NewServer(nil, logger, HealthConfig{})
	server.Use(httpmw.CorrelationIDMiddleware(), httpmw.SecurityBanMiddleware(bannedControlSecurity{newControlSecuritySvc(time.Now())}))
	RegisterTeamTransferRoutes(server, service, nil, nil, logger)
	server.POST("/unrelated", func(c *echo.Context) error { return c.NoContent(nethttp.StatusNoContent) })
	post := func(e *echo.Echo, path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(nethttp.MethodPost, path, strings.NewReader(`{"envelope":"envelope-canary"}`))
		request.Header.Set(httpmw.CorrelationIDHeader, "correlation-canary")
		response := httptest.NewRecorder()
		e.ServeHTTP(response, request)
		return response
	}
	blocked := post(server, transfer.Route)
	require.Equal(t, nethttp.StatusForbidden, blocked.Code)
	logs.requireRejection(t, blocked, "security", "client_blocked", false)
	unrelated := post(server, "/unrelated")
	require.Equal(t, nethttp.StatusForbidden, unrelated.Code)
	require.Equal(t, "correlation-canary", unrelated.Header().Get(httpmw.CorrelationIDHeader))
	require.Len(t, logs.console.records(t, "transfer_admission_rejected"), 1)

	unavailable := NewServer(nil, logger, HealthConfig{})
	RegisterTeamTransferRoutes(unavailable, service, nil, nil, logger)
	failed := post(unavailable, transfer.Route)
	require.Equal(t, nethttp.StatusServiceUnavailable, failed.Code)
	logs.requireRejection(t, failed, "peer_ip_rate", "rate_check_unavailable", false)
	logs.requireProtected(t, "canary")
}

func TestControlTeamTransferEmptyPreviewCollectionsSerializeAsArrays(t *testing.T) {
	identity, err := transfer.GenerateIdentity()
	require.NoError(t, err)
	choice := transfer.Choice{Reference: "opaque-choice", Name: "Approved team"}
	for _, choices := range [][]transfer.Choice{nil, {}, {choice}} {
		for _, summary := range []any{
			publicTransferPairing(transfer.Pairing{Request: transfer.PairingRequest{Destination: identity.Public}, Choices: choices}),
			publicTransferHost(transfer.HostCheck{Identity: identity.Public, Choices: choices}),
		} {
			encoded, err := json.Marshal(summary)
			require.NoError(t, err)
			var body map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(encoded, &body))
			require.NotEqual(t, "null", string(body["choices"]))
			var decoded []transfer.Choice
			require.NoError(t, json.Unmarshal(body["choices"], &decoded))
			require.Equal(t, append([]transfer.Choice{}, choices...), decoded)
			if findings, ok := body["findings"]; ok {
				require.JSONEq(t, "[]", string(findings))
			}
		}
	}
}

func TestControlTeamTransferPublicProjectionOmitsPayloadAndPrivateAuthority(t *testing.T) {
	source, err := transfer.GenerateIdentity()
	require.NoError(t, err)
	destination, err := transfer.GenerateIdentity()
	require.NoError(t, err)
	job := transfer.Job{ID: uuid.New(), Actor: transfer.Actor{Reference: "operator-proof", AuthorityVersion: "private-authority"},
		Manifest:        &transfer.Manifest{Fingerprint: "manifest-secret", Parts: []transfer.PartDescriptor{{Digest: "part-secret"}}},
		PreparedReceipt: "prepared-secret", Decision: "decision-secret", Review: transfer.Review{Version: "opaque-consent-version",
			Source: source.Public, Destination: destination.Public, Actor: transfer.Actor{Reference: "review-operator-secret"}, DestinationFingerprint: "destination-comparison-secret", ScopeFingerprint: "scope-comparison-secret",
			Inventory: transfer.Inventory{Fingerprint: "inventory-comparison-secret", Categories: []transfer.Category{{Name: "canonical_evidence", Rows: 2, Bytes: 45, Fingerprint: "category-secret"}}}}}
	encoded, err := json.Marshal(publicTransferJob(job))
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"prepared":true`)
	job.PreparedReceipt = ""
	require.False(t, publicTransferJob(job).Prepared)
	for _, private := range []string{"operator-proof", "private-authority", "manifest-secret", "part-secret", "prepared-secret", "decision-secret", "review-operator-secret", "destination-comparison-secret", "scope-comparison-secret", "inventory-comparison-secret", "category-secret", "\"manifest\"", "\"actor\""} {
		require.NotContains(t, string(encoded), private)
	}
	require.Contains(t, string(encoded), "opaque-consent-version")
	require.Contains(t, string(encoded), "canonical_evidence")
}

func TestControlTeamTransferStagingAndRebuildDisclosures(t *testing.T) {
	source, err := transfer.GenerateIdentity()
	require.NoError(t, err)
	destination, err := transfer.GenerateIdentity()
	require.NoError(t, err)
	contract := transfer.SearchContract{Provider: "fixture", Model: "destination-model", Dimensions: 64,
		Fingerprint: "contract-private", DeploymentFingerprint: "deployment-private"}
	job := transfer.Job{
		Review: transfer.Review{
			Source: source.Public, Destination: destination.Public,
			Inventory:               transfer.Inventory{SourceStagingBytes: 2000},
			DestinationStagingBytes: 3000,
			DestinationSearch:       transfer.SearchImpact{Contract: contract, InputTokens: 300, TokenEstimateMethod: "cl100k_base", UnpricedReason: "Missing rate"},
		},
		RebuildReview: &transfer.RebuildReview{
			Contract: contract, ProviderFingerprint: "provider-private", ContractChanged: true,
			InputTokens: 250, TokenEstimateMethod: "cl100k_base",
			UnknownBatches: 2, CompletedResultsToRebuild: 8, Version: "rebuild-review",
		},
	}
	summary := publicTransferJob(job)
	require.EqualValues(t, 2000, summary.Review.Inventory.SourceStagingBytes)
	require.EqualValues(t, 3000, summary.Review.DestinationStagingBytes)
	require.NotNil(t, summary.Review.DestinationSearch)
	require.Equal(t, "destination-model", summary.Review.DestinationSearch.Model)
	require.EqualValues(t, 300, summary.Review.DestinationSearch.InputTokens)
	require.Equal(t, "cl100k_base", summary.Review.DestinationSearch.TokenEstimateMethod)
	require.Equal(t, "Missing rate", summary.Review.DestinationSearch.UnpricedReason)
	require.NotNil(t, summary.RebuildReview)
	require.EqualValues(t, 250, summary.RebuildReview.Search.InputTokens)
	require.Equal(t, "cl100k_base", summary.RebuildReview.Search.TokenEstimateMethod)
	require.True(t, summary.RebuildReview.ContractChanged)
	require.EqualValues(t, 8, summary.RebuildReview.CompletedResultsToRebuild)
	require.Equal(t, 2, summary.RebuildReview.UnknownBatches)
	encoded, err := json.Marshal(summary)
	require.NoError(t, err)
	for _, private := range []string{"contract-private", "provider-private", "deployment-private"} {
		require.NotContains(t, string(encoded), private)
	}
}

func TestControlTeamTransferRoutesRequireCurrentAuthorityAndStrictInputs(t *testing.T) {
	repo := &tokenSessionHTTPRepository{controlIdentityHTTPRepository: newControlIdentityHTTPRepository(), sessions: make(map[string]struct {
		csrfHash string
		expires  time.Time
	})}
	identity := accessservice.NewControlIdentityService(repo, nil, accessservice.ControlIdentityConfig{ControlToken: "test-admission"})
	session, err := identity.CreateTokenSession(t.Context(), "test-admission")
	require.NoError(t, err)
	rotated := accessservice.NewControlIdentityService(repo, nil, accessservice.ControlIdentityConfig{ControlToken: "test-rotated"})
	server := echo.New()
	server.HTTPErrorHandler = httperr.ErrorHandler
	registerControlTeamTransferRoutes(server.Group("/control/api"), transfer.NewService(nil, nil, rotated, nil, nil), identity, nil)
	post := func(t *testing.T, path, body string, cookie, csrf, rawHeader bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(nethttp.MethodPost, "/control/api/team-transfers/"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if cookie {
			req.AddCookie(&nethttp.Cookie{Name: accessservice.ControlSessionCookieName, Value: session.SessionToken})
		}
		if csrf {
			req.Header.Set(accessservice.ControlCSRFHeaderName, session.CSRFToken)
		}
		if rawHeader {
			req.Header.Set("X-Control-Portal-Token", "test-admission")
		}
		result := httptest.NewRecorder()
		server.ServeHTTP(result, req)
		require.Equal(t, "no-store", result.Header().Get("Cache-Control"))
		return result
	}
	job := `{"job_id":"` + uuid.NewString() + `"`
	privacy := `{"privacy_id":"` + uuid.NewString() + `"`
	reviewed := privacy + `,"version":"review-version"`
	pairing := `{"pairing_id":"` + uuid.NewString() + `"`
	review := `{"review_id":"` + uuid.NewString() + `"`
	decision := job + `,"version":"review-version"}`
	for _, tc := range []struct{ path, body string }{
		{"connect", `{"source_base":"https://source.example.test"}`},
		{"allow-preview", `{"request":{"id":"` + uuid.NewString() + `"},"team_ids":[]}`},
		{"check-host", pairing + "}"},
		{"pin-source", pairing + `,"source":{"id":"` + uuid.NewString() + `"}}`},
		{"preview", pairing + `,"choice":"selected","destination_name":"Engineering"}`},
		{"review", review + "}"},
		{"refresh-review", job + "}"},
		{"revoke-pairing", pairing + "}"},
		{"confirm", review + `,"version":"review-version","operation_id":"` + uuid.NewString() + `"}`},
		{"job", job + "}"},
		{"pause", decision},
		{"rebuild", decision},
		{"release", decision},
		{"refresh-rebuild-review", job + "}"},
		{"resume", job + "}"},
		{"renew", job + "}"},
		{"cancel", job + "}"},
		{"list", "{}"},
		{"list", `{"limit":100,"offset":500000}`},
		{"history", job + `,"limit":100,"offset":0}`},
		{"privacy-list", job + "}"},
		{"privacy-list", job + `,"limit":100,"offset":500000}`},
		{"privacy-review", privacy + "}"},
		{"privacy-approve", reviewed + "}"},
		{"privacy-hold", reviewed + `,"place":true}`},
		{"privacy-hold", reviewed + `,"place":false}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			for _, auth := range []struct{ cookie, csrf, rawHeader bool }{{false, true, false}, {true, false, false}, {true, true, true}} {
				result := post(t, tc.path, tc.body, auth.cookie, auth.csrf, auth.rawHeader)
				require.Equal(t, nethttp.StatusUnauthorized, result.Code)
				require.NotContains(t, result.Body.String(), "transfer authorization denied")
			}
			result := post(t, tc.path, tc.body, true, true, false)
			require.Equal(t, nethttp.StatusUnauthorized, result.Code)
			require.Contains(t, result.Body.String(), "transfer authorization denied")
		})
	}
	for _, tc := range []struct{ path, body string }{
		{"list", `{"limit":-1}`},
		{"list", `{"limit":101}`},
		{"list", `{"offset":-1}`},
		{"list", `{"offset":500001}`},
		{"list", job + "}"},
		{"history", job + `,"limit":0,"offset":0}`},
		{"history", job + `,"limit":101,"offset":0}`},
		{"history", job + `,"limit":1,"offset":-1}`},
		{"history", job + `,"limit":1,"offset":500001}`},
		{"history", job + `,"limit":1,"activated":true}`},
		{"privacy-list", privacy + "}"},
		{"privacy-list", job + `,"limit":-1}`},
		{"privacy-list", job + `,"limit":101}`},
		{"privacy-list", job + `,"offset":-1}`},
		{"privacy-list", job + `,"offset":500001}`},
		{"privacy-list", job + `,"limit":1,"peer_approved":true}`},
		{"privacy-review", reviewed + "}"},
		{"privacy-approve", privacy + "}"},
		{"privacy-approve", reviewed + `,"peer_approved":true}`},
		{"privacy-hold", reviewed + "}"},
		{"privacy-hold", reviewed + `,"place":null}`},
		{"privacy-hold", reviewed + `,"place":true,"place":false}`},
		{"privacy-hold", privacy + `,"place":false}`},
	} {
		result := post(t, tc.path, tc.body, true, true, false)
		require.Equal(t, nethttp.StatusUnprocessableEntity, result.Code, tc.path)
	}
}

func TestControlTeamTransferPrivacySummaryOmitsPrivateLineageAndProofs(t *testing.T) {
	credential := uuid.New()
	record := transfer.PrivacyRecord{
		Scope: privacycontract.TransferPrivacyScope{
			ID: uuid.New(), JobID: uuid.New(), Kind: privacycontract.TransferErasure,
			RetireSpace: true, TargetCredentialID: &credential, RequestHash: "private-request",
		},
		LocalInventory: &privacycontract.TransferPrivacyInventory{
			Fingerprint: "private-inventory", HoldFingerprint: "private-holds", CopyFingerprint: "private-copies",
			CanonicalRows: 7, Copies: 4, Generation: 3,
		},
		PeerInventory: &privacycontract.TransferPrivacyInventory{Fingerprint: "private-peer", Held: true},
		LocalActor:    transfer.Actor{Reference: "private-operator", AuthorityVersion: "private-authority"},
		LocalPrepared: "private-preparation", PeerReceipt: "private-receipt", Decision: "private-decision",
	}
	summary := transfer.PublicPrivacy(record)
	require.True(t, summary.Held)
	require.True(t, summary.PeerHeld)
	require.False(t, summary.LocalHeld)
	require.False(t, summary.LocalCopyHeld)
	require.True(t, summary.RetireSpace)
	require.True(t, summary.RetireCredential)
	require.EqualValues(t, 4, summary.Copies)
	require.EqualValues(t, 7, summary.CanonicalRows)
	encoded, err := json.Marshal(summary)
	require.NoError(t, err)
	for _, private := range []string{"private-", credential.String(), "request_hash", "fingerprint", "target_credential_id", "proof", "receipt", "local_actor"} {
		require.NotContains(t, string(encoded), private)
	}
}

func TestControlTeamTransferStrictSelectionDTO(t *testing.T) {
	server := echo.New()
	server.HTTPErrorHandler = httperr.ErrorHandler
	server.POST("/preview", func(c *echo.Context) error { return c.NoContent(nethttp.StatusNoContent) }, httpmw.BindAndValidateStrict[transferPreviewRequest](teamTransferBodyKey))
	id := uuid.NewString()
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"pairing_id":"` + id + `","choice":"opaque-choice","destination_name":"Separate team"}`, nethttp.StatusNoContent},
		{`{"pairing_id":"` + id + `","choice":"","destination_name":"Separate team"}`, nethttp.StatusUnprocessableEntity},
		{`{"pairing_id":"` + id + `","choice":"opaque-choice","destination_name":"Separate team","team_id":"forged"}`, nethttp.StatusUnprocessableEntity},
		{`{"pairing_id":"` + id + `","choice":"opaque-choice","destination_name":"Separate team"} {}`, nethttp.StatusUnprocessableEntity},
	} {
		request := httptest.NewRequest(nethttp.MethodPost, "/preview", strings.NewReader(tc.body))
		request.Header.Set("Content-Type", "application/json")
		result := httptest.NewRecorder()
		server.ServeHTTP(result, request)
		require.Equal(t, tc.want, result.Code, result.Body.String())
	}
}

func TestTeamTransferPeerRouteRejectsOtherAuthenticationAndMalformedBodiesUniformly(t *testing.T) {
	server := echo.New()
	server.HTTPErrorHandler = httperr.ErrorHandler
	RegisterTeamTransferRoutes(server, transfer.NewService(nil, nil, nil, nil, nil), accessservice.NewRateLimitService(&teamTransferCounter{values: map[string]int64{}}), nil, nil)
	var denial map[string]any
	for _, header := range []string{"Authorization", "Cookie", "X-Control-Portal-Token", "X-Api-Key", "Proxy-Authorization", ""} {
		request := httptest.NewRequest(nethttp.MethodPost, transfer.Route, strings.NewReader(`{"unknown":"value"}`))
		if header != "" {
			request.Header.Set(header, "presented-authentication")
		}
		request.Header.Set("Content-Type", "application/json")
		result := httptest.NewRecorder()
		server.ServeHTTP(result, request)
		require.Equal(t, nethttp.StatusUnauthorized, result.Code)
		require.Equal(t, "no-store", result.Header().Get("Cache-Control"))
		var payload map[string]any
		require.NoError(t, json.Unmarshal(result.Body.Bytes(), &payload))
		id := result.Header().Get(httpmw.CorrelationIDHeader)
		require.NoError(t, uuid.Validate(id))
		require.Equal(t, id, payload["correlation_id"])
		delete(payload, "correlation_id")
		if denial == nil {
			denial = payload
		} else {
			require.Equal(t, denial, payload)
		}
	}
	omitted := echo.New()
	RegisterTeamTransferRoutes(omitted, nil, nil, nil, nil)
	result := httptest.NewRecorder()
	omitted.ServeHTTP(result, httptest.NewRequest(nethttp.MethodPost, transfer.Route, nil))
	require.Equal(t, nethttp.StatusNotFound, result.Code)
}

type teamTransferCounter struct{ values map[string]int64 }

func (s *teamTransferCounter) IncrWithExpire(_ context.Context, key string, _ int64) (int64, error) {
	s.values[key]++
	return s.values[key], nil
}

func TestTeamTransferRateLimitBoundsIPAndPairingWithAdvertisedPacing(t *testing.T) {
	server := echo.New()
	store := &teamTransferCounter{values: map[string]int64{}}
	limiter := accessservice.NewRateLimitService(store)
	cfg := oauthTestConfig{limit: 2}
	for index := 0; index < 3; index++ {
		request := httptest.NewRequest(nethttp.MethodPost, transfer.Route, nil)
		result := httptest.NewRecorder()
		c := server.NewContext(request, result)
		err := checkTeamTransferRate(c, limiter, cfg, "team-transfer:ip:192.0.2.1")
		if index < 2 {
			require.NoError(t, err)
		} else {
			require.Error(t, err)
			require.NotEmpty(t, result.Header().Get("Retry-After"))
		}
		require.Equal(t, "2", result.Header().Get("X-RateLimit-Limit"))
		require.NotEmpty(t, result.Header().Get("X-RateLimit-Reset"))
	}
	result := httptest.NewRecorder()
	c := server.NewContext(httptest.NewRequest(nethttp.MethodPost, transfer.Route, nil), result)
	require.NoError(t, checkTeamTransferRate(c, limiter, cfg, "team-transfer:pairing:"+uuid.NewString()))
	require.Len(t, store.values, 2)
}

func TestTeamTransferBanCaptureOmitsPayloadEvenBeforeAdmission(t *testing.T) {
	server := echo.New()
	request := httptest.NewRequest(nethttp.MethodPost, transfer.Route, strings.NewReader(`{"envelope":"private-transfer-envelope"}`))
	request.Header.Set("Content-Type", "application/json")
	c := server.NewContext(request, httptest.NewRecorder())
	capture := httpmw.CaptureAuthFailureRequest(c, "transfer denied")
	require.Empty(t, capture.Body)
	require.Equal(t, "unavailable", capture.BodyCapture.State)
	require.Equal(t, "team_transfer_payload", capture.BodyCapture.Reason)
	remaining := make([]byte, 64)
	n, err := request.Body.Read(remaining)
	require.NoError(t, err)
	require.Contains(t, string(remaining[:n]), "private-transfer-envelope")
}

func TestControlTeamTransferRecoveryErrors(t *testing.T) {
	for _, tc := range []struct {
		cause   error
		code    httperr.ErrorCode
		message string
	}{
		{transfer.ErrInvalid, httperr.VALIDATION_ERROR, "invalid transfer request"},
		{transfer.ErrStale, httperr.CONFLICT, "check compatibility again"},
		{transfer.ErrBlocked, httperr.CONFLICT, "compatibility checks are blocked"},
		{transfer.ErrConflict, httperr.CONFLICT, "current phase"},
		{transfer.ErrIntegrity, httperr.CONFLICT, "operator attention"},
		{transfer.ErrNotFound, httperr.NOT_FOUND, "transfer unavailable"},
		{context.DeadlineExceeded, httperr.SERVICE_UNAVAILABLE, "check the job status"},
	} {
		var api *httperr.APIError
		require.ErrorAs(t, transferHTTPError(tc.cause), &api)
		require.Equal(t, tc.code, api.Code)
		require.Contains(t, api.Message, tc.message)
	}
	for cause, action := range map[error]string{transfer.ErrStale: "Review this operation again", transfer.ErrBlocked: "Review holds", transfer.ErrConflict: "Refresh the operation"} {
		var api *httperr.APIError
		require.ErrorAs(t, transferPrivacyHTTPError(cause), &api)
		require.Equal(t, httperr.CONFLICT, api.Code)
		require.Contains(t, api.Message, action)
	}
}
