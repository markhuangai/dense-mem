package http

import (
	"context"
	"errors"
	nethttp "net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/markhuangai/dense-mem/internal/correlation"
	httpcontract "github.com/markhuangai/dense-mem/internal/http/contract"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/http/response"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/transfer"
)

const (
	teamTransferBodyKey      = "control_team_transfer"
	controlTransferPrefix    = "/control/api/team-transfers/"
	transferCSRFRejectionKey = "team_transfer_csrf_rejected"
)

type transferActorContextKey struct{}

type controlTeamTransferHandler struct {
	service *transfer.Service
}

type transferConnectRequest struct {
	SourceBase string `json:"source_base" validate:"required,max=2048"`
}

type transferAllowRequest struct {
	Request transfer.PairingRequest `json:"request" validate:"required"`
	TeamIDs []uuid.UUID             `json:"team_ids" validate:"max=100,dive,required"`
}

type transferPairingIDRequest struct {
	PairingID uuid.UUID `json:"pairing_id" validate:"required"`
}

type transferPinRequest struct {
	PairingID uuid.UUID         `json:"pairing_id" validate:"required"`
	Source    transfer.Identity `json:"source" validate:"required"`
}

type transferPreviewRequest struct {
	PairingID       uuid.UUID `json:"pairing_id" validate:"required"`
	Choice          string    `json:"choice" validate:"required,max=128"`
	DestinationName string    `json:"destination_name" validate:"required,max=100"`
}

type transferConfirmRequest struct {
	ReviewID              uuid.UUID `json:"review_id" validate:"required"`
	Version               string    `json:"version" validate:"required,max=128"`
	OperationID           uuid.UUID `json:"operation_id" validate:"required"`
	CompatibilityAccepted bool      `json:"compatibility_accepted"`
	ScopeAccepted         bool      `json:"scope_accepted"`
	Warnings              []string  `json:"warnings" validate:"max=100,dive,max=128"`
}

type transferJobRequest struct {
	JobID uuid.UUID `json:"job_id" validate:"required"`
}

type transferHistoryRequest struct {
	JobID  uuid.UUID `json:"job_id" validate:"required"`
	Limit  int       `json:"limit" validate:"min=1,max=100"`
	Offset int       `json:"offset" validate:"min=0,max=500000"`
}

type transferPrivacyListRequest struct {
	JobID  uuid.UUID `json:"job_id" validate:"required"`
	Limit  int       `json:"limit" validate:"min=0,max=100"`
	Offset int       `json:"offset" validate:"min=0,max=500000"`
}

type transferPrivacyReviewRequest struct {
	PrivacyID uuid.UUID `json:"privacy_id" validate:"required"`
}

type transferPrivacyApprovalRequest struct {
	PrivacyID uuid.UUID `json:"privacy_id" validate:"required"`
	Version   string    `json:"version" validate:"required,max=128"`
}

type transferPrivacyHoldRequest struct {
	PrivacyID uuid.UUID `json:"privacy_id" validate:"required"`
	Version   string    `json:"version" validate:"required,max=128"`
	Place     *bool     `json:"place" validate:"required"`
}

type transferReviewRequest struct {
	ReviewID uuid.UUID `json:"review_id" validate:"required"`
}

type transferDecisionRequest struct {
	JobID   uuid.UUID `json:"job_id" validate:"required"`
	Version string    `json:"version" validate:"required,max=128"`
}

type transferListRequest struct {
	Limit  int `json:"limit" validate:"min=0,max=100"`
	Offset int `json:"offset" validate:"min=0,max=500000"`
}

type transferWireRequest struct {
	PairingID uuid.UUID `json:"pairing_id" validate:"required"`
	Envelope  string    `json:"envelope" validate:"required,max=1048400"`
}

type transferPairingSummary struct {
	Request   transfer.PairingRequest `json:"request"`
	Source    *transfer.Identity      `json:"source,omitempty"`
	Direction string                  `json:"direction"`
	Choices   []transfer.Choice       `json:"choices"`
	Verified  bool                    `json:"verified"`
	Revoked   bool                    `json:"revoked"`
	ExpiresAt time.Time               `json:"expires_at"`
}

type transferCategorySummary struct {
	Name  string `json:"name"`
	Rows  int64  `json:"rows"`
	Bytes int64  `json:"bytes"`
}

type transferInventorySummary struct {
	TeamName               string                    `json:"team_name"`
	Categories             []transferCategorySummary `json:"categories"`
	Rows                   int64                     `json:"rows"`
	Bytes                  int64                     `json:"bytes"`
	SourceStagingBytes     int64                     `json:"source_staging_bytes"`
	Search                 transferSearchSummary     `json:"search"`
	RetentionDays          int                       `json:"retention_days"`
	MaintenanceConcurrency *int                      `json:"maintenance_concurrency"`
	Summary                []transfer.Counter        `json:"summary"`
	Exclusions             []string                  `json:"exclusions"`
}

type transferSearchSummary struct {
	Provider            string   `json:"provider"`
	Model               string   `json:"model"`
	Dimensions          int      `json:"dimensions"`
	RequiresRebuild     bool     `json:"requires_rebuild"`
	SharedDocuments     int64    `json:"shared_documents"`
	PrivateDocuments    int64    `json:"private_documents"`
	TopicDocuments      int64    `json:"topic_documents"`
	InputBytes          int64    `json:"input_bytes"`
	InputTokens         int64    `json:"input_tokens"`
	TokenEstimateMethod string   `json:"token_estimate_method"`
	UnpricedReason      string   `json:"unpriced_reason,omitempty"`
	EstimatedCost       *float64 `json:"estimated_cost"`
	CostCurrency        string   `json:"cost_currency"`
	Disclosure          string   `json:"disclosure"`
}

type transferProviderSummary struct {
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	Issuer        string `json:"issuer"`
	Tenant        string `json:"tenant"`
	ClientID      string `json:"client_id"`
	IdentityClaim string `json:"identity_claim"`
	Disabled      bool   `json:"disabled"`
}

type transferReviewSummary struct {
	ID                      uuid.UUID                 `json:"id"`
	PairingID               uuid.UUID                 `json:"pairing_id"`
	Choice                  string                    `json:"choice"`
	Source                  transfer.Identity         `json:"source"`
	Destination             transfer.Identity         `json:"destination"`
	Inventory               transferInventorySummary  `json:"inventory"`
	DestinationName         string                    `json:"destination_name"`
	DestinationStagingBytes int64                     `json:"destination_staging_bytes"`
	DestinationSearch       *transferSearchSummary    `json:"destination_search,omitempty"`
	Mappings                []transferProviderSummary `json:"mappings"`
	Findings                []transfer.Finding        `json:"findings"`
	Status                  string                    `json:"status"`
	Version                 string                    `json:"version"`
	ExpiresAt               time.Time                 `json:"expires_at"`
}

type transferJobSummary struct {
	ID            uuid.UUID               `json:"id"`
	PairingID     uuid.UUID               `json:"pairing_id"`
	Direction     string                  `json:"direction"`
	Review        transferReviewSummary   `json:"review"`
	Phase         transfer.Phase          `json:"phase"`
	VerifiedParts int                     `json:"verified_parts"`
	VerifiedBytes int64                   `json:"verified_bytes"`
	Attempts      int                     `json:"attempts"`
	NextAttemptAt *time.Time              `json:"next_attempt_at,omitempty"`
	ExpiresAt     time.Time               `json:"expires_at"`
	LastReason    string                  `json:"last_reason,omitempty"`
	RebuildReview *transferRebuildSummary `json:"rebuild_review,omitempty"`
	Prepared      bool                    `json:"prepared"`
	Activated     bool                    `json:"activated"`
	CreatedAt     time.Time               `json:"created_at"`
	UpdatedAt     time.Time               `json:"updated_at"`
}

type transferRebuildSummary struct {
	Version                   string                `json:"version"`
	Search                    transferSearchSummary `json:"search"`
	UnpricedReason            string                `json:"unpriced_reason"`
	UnknownBatches            int                   `json:"unknown_batches"`
	CompletedResultsToRebuild int64                 `json:"completed_results_to_rebuild"`
	ContractChanged           bool                  `json:"contract_changed"`
}

func publicTransferPairing(pairing transfer.Pairing) transferPairingSummary {
	return transferPairingSummary{Request: pairing.Request, Source: pairing.Source, Direction: pairing.Direction,
		Choices: append([]transfer.Choice{}, pairing.Choices...), Verified: pairing.Verified, Revoked: pairing.Revoked, ExpiresAt: pairing.ExpiresAt}
}

func publicTransferHost(check transfer.HostCheck) transfer.HostCheck {
	check.Choices = append([]transfer.Choice{}, check.Choices...)
	check.Findings = append([]transfer.Finding{}, check.Findings...)
	return check
}

func publicTransferReview(review transfer.Review) transferReviewSummary {
	inventory := review.Inventory
	categories := make([]transferCategorySummary, 0, len(inventory.Categories))
	for _, category := range inventory.Categories {
		categories = append(categories, transferCategorySummary{Name: category.Name, Rows: category.Rows, Bytes: category.Bytes})
	}
	mappings := make([]transferProviderSummary, 0, len(review.Mappings))
	for _, provider := range review.Mappings {
		mappings = append(mappings, transferProviderSummary{Name: provider.Name, Kind: provider.Kind, Issuer: provider.Issuer, Tenant: provider.Tenant, ClientID: provider.ClientID, IdentityClaim: provider.IdentityClaim, Disabled: provider.Disabled})
	}
	var destinationSearch *transferSearchSummary
	if review.DestinationSearch.Contract.Model != "" {
		value := publicTransferSearch(review.DestinationSearch)
		destinationSearch = &value
	}
	return transferReviewSummary{ID: review.ID, PairingID: review.PairingID, Choice: review.Choice, Source: review.Source, Destination: review.Destination,
		Inventory: transferInventorySummary{TeamName: inventory.TeamName, Categories: categories, Rows: inventory.Rows, Bytes: inventory.Bytes, RetentionDays: inventory.RetentionDays, MaintenanceConcurrency: inventory.MaintenanceConcurrency, Summary: inventory.Summary, Exclusions: inventory.Exclusions,
			SourceStagingBytes: inventory.SourceStagingBytes, Search: publicTransferSearch(inventory.Search)},
		DestinationStagingBytes: review.DestinationStagingBytes,
		DestinationName:         review.DestinationName, DestinationSearch: destinationSearch, Mappings: mappings, Findings: review.Findings, Status: review.Status, Version: review.Version, ExpiresAt: review.ExpiresAt}
}

func publicTransferSearch(search transfer.SearchImpact) transferSearchSummary {
	return transferSearchSummary{Provider: search.Contract.Provider, Model: search.Contract.Model, Dimensions: search.Contract.Dimensions, RequiresRebuild: search.RequiresRebuild,
		SharedDocuments: search.SharedDocuments, PrivateDocuments: search.PrivateDocuments, TopicDocuments: search.TopicDocuments, InputBytes: search.InputBytes,
		InputTokens: search.InputTokens, TokenEstimateMethod: search.TokenEstimateMethod, UnpricedReason: search.UnpricedReason,
		EstimatedCost: search.EstimatedCost, CostCurrency: search.CostCurrency, Disclosure: search.Disclosure}
}

func publicTransferJob(job transfer.Job) transferJobSummary {
	var rebuild *transferRebuildSummary
	if plan := job.RebuildReview; plan != nil {
		rebuild = &transferRebuildSummary{Version: plan.Version, UnpricedReason: plan.UnpricedReason, UnknownBatches: plan.UnknownBatches,
			CompletedResultsToRebuild: plan.CompletedResultsToRebuild, ContractChanged: plan.ContractChanged,
			Search: transferSearchSummary{Provider: plan.Contract.Provider, Model: plan.Contract.Model, Dimensions: plan.Contract.Dimensions, RequiresRebuild: true,
				SharedDocuments: plan.SharedDocuments, PrivateDocuments: plan.PrivateDocuments, TopicDocuments: plan.TopicDocuments, InputBytes: plan.InputBytes,
				InputTokens: plan.InputTokens, TokenEstimateMethod: plan.TokenEstimateMethod, UnpricedReason: plan.UnpricedReason,
				EstimatedCost: plan.EstimatedCost, CostCurrency: plan.CostCurrency, Disclosure: plan.Disclosure}}
	}
	return transferJobSummary{ID: job.ID, PairingID: job.PairingID, Direction: job.Direction, Review: publicTransferReview(job.Review), Phase: job.Phase,
		VerifiedParts: job.VerifiedParts, VerifiedBytes: job.VerifiedBytes, Attempts: job.Attempts, NextAttemptAt: job.NextAttemptAt, ExpiresAt: job.ExpiresAt,
		LastReason: job.LastReason, RebuildReview: rebuild, Prepared: job.PreparedReceipt != "", Activated: job.Activated, CreatedAt: job.CreatedAt, UpdatedAt: job.UpdatedAt}
}

func transferCorrelation(c *echo.Context) {
	ctx := c.Request().Context()
	if correlation.IsClientProvided(ctx) || correlation.FromContext(ctx) == "" {
		id := uuid.NewString()
		c.SetRequest(c.Request().WithContext(correlation.WithID(ctx, id)))
		c.Response().Header().Set(httpmw.CorrelationIDHeader, id)
	}
}

func transferNoStore(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		transferCorrelation(c)
		c.Response().Header().Set("Cache-Control", "no-store")
		c.Response().Header().Set("Pragma", "no-cache")
		return next(c)
	}
}

type transferRejection string

func warnTransferRejection(c *echo.Context, logger httpcontract.LogProvider, stage string, reason transferRejection) {
	transferCorrelation(c)
	httpcontract.LogWarnContext(TransportLogContext(c), logger, "transfer_admission_rejected",
		httpcontract.String("stage", stage), httpcontract.String("reason", string(reason)))
}

func markTransferCSRFRejection(c *echo.Context) {
	if strings.HasPrefix(c.Path(), controlTransferPrefix) {
		c.Set(transferCSRFRejectionKey, true)
	}
}

func transferSessionRejection(c *echo.Context, err error) transferRejection {
	switch {
	case presentedTransferHeader(c.Request(), "Authorization", "X-Control-Portal-Token"):
		return "raw_credentials"
	case errors.Is(err, accessservice.ErrControlCSRFInvalid) || c.Get(transferCSRFRejectionKey) == true:
		return "invalid_csrf"
	case errors.Is(err, accessservice.ErrControlAccessDenied):
		return "ineligible_operator"
	default:
		return "invalid_session"
	}
}

// Body limits, IP bans and the shared portal authenticator run before route middleware.
func transferAdmission(logger httpcontract.LogProvider) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		handle := transferNoStore(next)
		return func(c *echo.Context) error {
			control := strings.HasPrefix(c.Path(), controlTransferPrefix)
			if !control && c.Path() != transfer.Route {
				return next(c)
			}
			err := handle(c)
			if err == nil {
				return nil
			}
			var apiErr *httperr.APIError
			if echo.StatusCode(err) == nethttp.StatusRequestEntityTooLarge {
				warnTransferRejection(c, logger, "request_body", "body_too_large")
			} else if errors.As(err, &apiErr) && !requestctx.AuthenticationVerifiedFromContext(c.Request().Context()) {
				switch {
				case apiErr.Code == httperr.FORBIDDEN:
					warnTransferRejection(c, logger, "security", "client_blocked")
				case control && apiErr.Code == httperr.AUTH_INVALID:
					warnTransferRejection(c, logger, "control_session", transferSessionRejection(c, nil))
				case control && apiErr.Code == httperr.SERVICE_UNAVAILABLE:
					warnTransferRejection(c, logger, "control_session", "session_unavailable")
				}
			}
			return err
		}
	}
}

func transferBodyRejection(err *httperr.APIError) transferRejection {
	if len(err.Details) > 0 {
		return "invalid_shape"
	}
	return "invalid_body"
}

func presentedTransferHeader(req *nethttp.Request, names ...string) bool {
	for key := range req.Header {
		for _, name := range names {
			if strings.EqualFold(key, name) {
				return true
			}
		}
	}
	return false
}

func controlTransferSession(identity *accessservice.ControlIdentityService, logger httpcontract.LogProvider) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			cookie, err := c.Cookie(accessservice.ControlSessionCookieName)
			if err != nil || identity == nil || presentedTransferHeader(c.Request(), "Authorization", "X-Control-Portal-Token") {
				warnTransferRejection(c, logger, "control_session", transferSessionRejection(c, err))
				return httperr.New(httperr.AUTH_INVALID, "a control portal session is required for team transfers")
			}
			httpmw.AddAuthenticationSecrets(c, cookie.Value, c.Request().Header.Get(accessservice.ControlCSRFHeaderName))
			actor, err := identity.ControlTransferActor(c.Request().Context(), cookie.Value, c.Request().Header.Get(accessservice.ControlCSRFHeaderName))
			if err != nil || actor == nil {
				warnTransferRejection(c, logger, "control_session", transferSessionRejection(c, err))
				if errors.Is(err, accessservice.ErrControlAccessDenied) {
					return httperr.New(httperr.FORBIDDEN, "current administrator eligibility is required; configure background SSO group verification or use a control-token browser session")
				}
				return httperr.New(httperr.AUTH_INVALID, "current control authority and CSRF are required for team transfers")
			}
			ctx := context.WithValue(c.Request().Context(), transferActorContextKey{}, *actor)
			ctx = observability.WithControlOperator(ctx, observability.ControlOperatorContext{IdentityID: actor.IdentityID, Class: actor.Class})
			c.SetRequest(c.Request().WithContext(ctx))
			if c.Request().URL.RawQuery != "" {
				warnTransferRejection(c, logger, "control_request", "query_not_allowed")
				return httperr.New(httperr.VALIDATION_ERROR, "transfer requests do not accept query parameters")
			}
			err = next(c)
			var apiErr *httperr.APIError
			if errors.As(err, &apiErr) {
				switch apiErr.Code {
				case httperr.VALIDATION_ERROR:
					warnTransferRejection(c, logger, "control_body", transferBodyRejection(apiErr))
				case httperr.AUTH_INVALID, httperr.FORBIDDEN:
					if c.Path() == controlTransferPrefix+"preview" || c.Path() == controlTransferPrefix+"allow-preview" {
						warnTransferRejection(c, logger, "control_selection", "selection_denied")
					} else {
						warnTransferRejection(c, logger, "control_authorization", "authority_denied")
					}
				}
			}
			return err
		}
	}
}

func transferActor(c *echo.Context) transfer.Actor {
	return c.Request().Context().Value(transferActorContextKey{}).(transfer.Actor)
}

func registerControlTeamTransferRoutes(api *echo.Group, svc *transfer.Service, identity *accessservice.ControlIdentityService, logger httpcontract.LogProvider) {
	if svc == nil || identity == nil {
		return
	}
	h := &controlTeamTransferHandler{service: svc}
	group := api.Group("/team-transfers", transferNoStore, controlTransferSession(identity, logger))
	group.POST("/connect", h.connect, httpmw.BindAndValidateStrict[transferConnectRequest](teamTransferBodyKey))
	group.POST("/allow-preview", h.allowPreview, httpmw.BindAndValidateStrict[transferAllowRequest](teamTransferBodyKey))
	group.POST("/check-host", h.checkHost, httpmw.BindAndValidateStrict[transferPairingIDRequest](teamTransferBodyKey))
	group.POST("/pin-source", h.pinSource, httpmw.BindAndValidateStrict[transferPinRequest](teamTransferBodyKey))
	group.POST("/preview", h.preview, httpmw.BindAndValidateStrict[transferPreviewRequest](teamTransferBodyKey))
	group.POST("/review", h.review, httpmw.BindAndValidateStrict[transferReviewRequest](teamTransferBodyKey))
	group.POST("/refresh-review", h.refreshReview, httpmw.BindAndValidateStrict[transferJobRequest](teamTransferBodyKey))
	group.POST("/revoke-pairing", h.revokePairing, httpmw.BindAndValidateStrict[transferPairingIDRequest](teamTransferBodyKey))
	group.POST("/confirm", h.confirm, httpmw.BindAndValidateStrict[transferConfirmRequest](teamTransferBodyKey))
	group.POST("/list", h.list, httpmw.BindAndValidateStrict[transferListRequest](teamTransferBodyKey))
	group.POST("/job", h.job, httpmw.BindAndValidateStrict[transferJobRequest](teamTransferBodyKey))
	group.POST("/history", h.history, httpmw.BindAndValidateStrict[transferHistoryRequest](teamTransferBodyKey))
	group.POST("/privacy-list", h.listPrivacy, httpmw.BindAndValidateStrict[transferPrivacyListRequest](teamTransferBodyKey))
	group.POST("/privacy-review", h.reviewPrivacy, httpmw.BindAndValidateStrict[transferPrivacyReviewRequest](teamTransferBodyKey))
	group.POST("/privacy-approve", h.approvePrivacy, httpmw.BindAndValidateStrict[transferPrivacyApprovalRequest](teamTransferBodyKey))
	group.POST("/privacy-hold", h.setPrivacyHold, httpmw.BindAndValidateStrict[transferPrivacyHoldRequest](teamTransferBodyKey))
	group.POST("/pause", h.pause, httpmw.BindAndValidateStrict[transferDecisionRequest](teamTransferBodyKey))
	group.POST("/rebuild", h.rebuild, httpmw.BindAndValidateStrict[transferDecisionRequest](teamTransferBodyKey))
	group.POST("/refresh-rebuild-review", h.refreshRebuildReview, httpmw.BindAndValidateStrict[transferJobRequest](teamTransferBodyKey))
	group.POST("/release", h.release, httpmw.BindAndValidateStrict[transferDecisionRequest](teamTransferBodyKey))
	group.POST("/resume", h.resume, httpmw.BindAndValidateStrict[transferJobRequest](teamTransferBodyKey))
	group.POST("/renew", h.renew, httpmw.BindAndValidateStrict[transferJobRequest](teamTransferBodyKey))
	group.POST("/cancel", h.cancel, httpmw.BindAndValidateStrict[transferJobRequest](teamTransferBodyKey))
}

func (h *controlTeamTransferHandler) connect(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferConnectRequest](c.Request().Context(), teamTransferBodyKey)
	pairing, err := h.service.Connect(c.Request().Context(), transferActor(c), body.SourceBase)
	if err != nil {
		return transferHTTPError(err)
	}
	return response.SuccessCreated(c, publicTransferPairing(*pairing))
}

func (h *controlTeamTransferHandler) allowPreview(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferAllowRequest](c.Request().Context(), teamTransferBodyKey)
	pairing, err := h.service.AllowPreview(c.Request().Context(), transferActor(c), body.Request, body.TeamIDs)
	if err != nil {
		return transferHTTPError(err)
	}
	return response.SuccessOK(c, publicTransferPairing(*pairing))
}

func (h *controlTeamTransferHandler) checkHost(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferPairingIDRequest](c.Request().Context(), teamTransferBodyKey)
	check, err := h.service.CheckHost(c.Request().Context(), transferActor(c), body.PairingID)
	if err != nil {
		return transferHTTPError(err)
	}
	return response.SuccessOK(c, publicTransferHost(*check))
}

func (h *controlTeamTransferHandler) pinSource(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferPinRequest](c.Request().Context(), teamTransferBodyKey)
	check, err := h.service.PinSource(c.Request().Context(), transferActor(c), body.PairingID, body.Source)
	if err != nil {
		return transferHTTPError(err)
	}
	return response.SuccessOK(c, publicTransferHost(*check))
}

func (h *controlTeamTransferHandler) preview(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferPreviewRequest](c.Request().Context(), teamTransferBodyKey)
	review, err := h.service.Preview(c.Request().Context(), transferActor(c), body.PairingID, transfer.Selection{Choice: body.Choice, DestinationName: body.DestinationName})
	if err != nil {
		return transferHTTPError(err)
	}
	return response.SuccessOK(c, publicTransferReview(*review))
}

func (h *controlTeamTransferHandler) confirm(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferConfirmRequest](c.Request().Context(), teamTransferBodyKey)
	job, err := h.service.Confirm(c.Request().Context(), transferActor(c), transfer.Confirmation{ReviewID: body.ReviewID, Version: body.Version, OperationID: body.OperationID,
		CompatibilityAccepted: body.CompatibilityAccepted, ScopeAccepted: body.ScopeAccepted, Warnings: body.Warnings})
	return transferJobResponse(c, job, err)
}

func (h *controlTeamTransferHandler) review(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferReviewRequest](c.Request().Context(), teamTransferBodyKey)
	review, err := h.service.Review(c.Request().Context(), transferActor(c), body.ReviewID)
	if err != nil {
		return transferHTTPError(err)
	}
	return response.SuccessOK(c, publicTransferReview(*review))
}

func (h *controlTeamTransferHandler) refreshReview(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferJobRequest](c.Request().Context(), teamTransferBodyKey)
	review, err := h.service.RefreshReview(c.Request().Context(), transferActor(c), body.JobID)
	if err != nil {
		return transferHTTPError(err)
	}
	return response.SuccessOK(c, publicTransferReview(*review))
}

func (h *controlTeamTransferHandler) revokePairing(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferPairingIDRequest](c.Request().Context(), teamTransferBodyKey)
	if err := h.service.RevokePairing(c.Request().Context(), transferActor(c), body.PairingID); err != nil {
		return transferHTTPError(err)
	}
	return response.SuccessOK(c, struct {
		Revoked bool `json:"revoked"`
	}{Revoked: true})
}

func (h *controlTeamTransferHandler) list(c *echo.Context) error {
	ctx := c.Request().Context()
	body := httpmw.MustGetValidatedBody[transferListRequest](ctx, teamTransferBodyKey)
	jobs, err := h.service.List(ctx, transferActor(c), body.Limit, body.Offset)
	if err != nil {
		return transferHTTPError(err)
	}
	result := make([]transferJobSummary, 0, len(jobs))
	for _, job := range jobs {
		result = append(result, publicTransferJob(job))
	}
	return response.SuccessOK(c, result)
}

func (h *controlTeamTransferHandler) job(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferJobRequest](c.Request().Context(), teamTransferBodyKey)
	job, err := h.service.Job(c.Request().Context(), transferActor(c), body.JobID)
	return transferJobResponse(c, job, err)
}

func (h *controlTeamTransferHandler) history(c *echo.Context) error {
	ctx := c.Request().Context()
	body := httpmw.MustGetValidatedBody[transferHistoryRequest](ctx, teamTransferBodyKey)
	history, err := h.service.History(ctx, transferActor(c), body.JobID, body.Limit, body.Offset)
	if err != nil {
		return transferHTTPError(err)
	}
	return response.SuccessOK(c, history)
}

func (h *controlTeamTransferHandler) listPrivacy(c *echo.Context) error {
	ctx := c.Request().Context()
	body := httpmw.MustGetValidatedBody[transferPrivacyListRequest](ctx, teamTransferBodyKey)
	operations, err := h.service.ListPrivacy(ctx, transferActor(c), body.JobID, body.Limit, body.Offset)
	if err != nil {
		return transferPrivacyHTTPError(err)
	}
	return response.SuccessOK(c, operations)
}

func (h *controlTeamTransferHandler) reviewPrivacy(c *echo.Context) error {
	ctx := c.Request().Context()
	body := httpmw.MustGetValidatedBody[transferPrivacyReviewRequest](ctx, teamTransferBodyKey)
	operation, err := h.service.ReviewPrivacy(ctx, transferActor(c), body.PrivacyID)
	if err != nil {
		return transferPrivacyHTTPError(err)
	}
	return response.SuccessOK(c, operation)
}

func (h *controlTeamTransferHandler) approvePrivacy(c *echo.Context) error {
	ctx := c.Request().Context()
	body := httpmw.MustGetValidatedBody[transferPrivacyApprovalRequest](ctx, teamTransferBodyKey)
	operation, err := h.service.ApprovePrivacy(ctx, transferActor(c), body.PrivacyID, body.Version)
	if err != nil {
		return transferPrivacyHTTPError(err)
	}
	return response.SuccessOK(c, operation)
}

func (h *controlTeamTransferHandler) setPrivacyHold(c *echo.Context) error {
	ctx := c.Request().Context()
	body := httpmw.MustGetValidatedBody[transferPrivacyHoldRequest](ctx, teamTransferBodyKey)
	operation, err := h.service.SetPrivacyHold(ctx, transferActor(c), body.PrivacyID, *body.Place, body.Version)
	if err != nil {
		return transferPrivacyHTTPError(err)
	}
	return response.SuccessOK(c, operation)
}

func transferPrivacyHTTPError(err error) error {
	switch {
	case errors.Is(err, transfer.ErrStale):
		return httperr.New(httperr.CONFLICT, "privacy review changed or expired. Review this operation again")
	case errors.Is(err, transfer.ErrBlocked):
		return httperr.New(httperr.CONFLICT, "privacy action blocked. Review holds and readiness on both hosts")
	case errors.Is(err, transfer.ErrConflict):
		return httperr.New(httperr.CONFLICT, "privacy action unavailable in the current phase. Refresh the operation")
	default:
		return transferHTTPError(err)
	}
}

func (h *controlTeamTransferHandler) pause(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferDecisionRequest](c.Request().Context(), teamTransferBodyKey)
	job, err := h.service.Pause(c.Request().Context(), transferActor(c), body.JobID, body.Version)
	return transferJobResponse(c, job, err)
}

func (h *controlTeamTransferHandler) rebuild(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferDecisionRequest](c.Request().Context(), teamTransferBodyKey)
	job, err := h.service.Rebuild(c.Request().Context(), transferActor(c), body.JobID, body.Version)
	return transferJobResponse(c, job, err)
}

func (h *controlTeamTransferHandler) release(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferDecisionRequest](c.Request().Context(), teamTransferBodyKey)
	job, err := h.service.Release(c.Request().Context(), transferActor(c), body.JobID, body.Version)
	return transferJobResponse(c, job, err)
}

func (h *controlTeamTransferHandler) refreshRebuildReview(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferJobRequest](c.Request().Context(), teamTransferBodyKey)
	job, err := h.service.RefreshRebuildReview(c.Request().Context(), transferActor(c), body.JobID)
	return transferJobResponse(c, job, err)
}

func (h *controlTeamTransferHandler) resume(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferJobRequest](c.Request().Context(), teamTransferBodyKey)
	job, err := h.service.Resume(c.Request().Context(), transferActor(c), body.JobID)
	return transferJobResponse(c, job, err)
}

func (h *controlTeamTransferHandler) renew(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferJobRequest](c.Request().Context(), teamTransferBodyKey)
	job, err := h.service.Renew(c.Request().Context(), transferActor(c), body.JobID)
	return transferJobResponse(c, job, err)
}

func (h *controlTeamTransferHandler) cancel(c *echo.Context) error {
	body := httpmw.MustGetValidatedBody[transferJobRequest](c.Request().Context(), teamTransferBodyKey)
	job, err := h.service.Cancel(c.Request().Context(), transferActor(c), body.JobID)
	return transferJobResponse(c, job, err)
}

func transferJobResponse(c *echo.Context, job *transfer.Job, err error) error {
	if err != nil {
		return transferHTTPError(err)
	}
	return response.SuccessOK(c, publicTransferJob(*job))
}

func transferHTTPError(err error) error {
	switch {
	case errors.Is(err, transfer.ErrDenied):
		return httperr.New(httperr.AUTH_INVALID, "transfer authorization denied")
	case errors.Is(err, transfer.ErrInvalid):
		return httperr.New(httperr.VALIDATION_ERROR, "invalid transfer request")
	case errors.Is(err, transfer.ErrStale):
		return httperr.New(httperr.CONFLICT, "transfer review changed or expired; check compatibility again")
	case errors.Is(err, transfer.ErrBlocked):
		return httperr.New(httperr.CONFLICT, "transfer compatibility checks are blocked")
	case errors.Is(err, transfer.ErrConflict):
		return httperr.New(httperr.CONFLICT, "transfer action is unavailable in its current phase")
	case errors.Is(err, transfer.ErrIntegrity):
		return httperr.New(httperr.CONFLICT, "transfer integrity check failed; operator attention is required")
	case errors.Is(err, transfer.ErrNotFound):
		return httperr.New(httperr.NOT_FOUND, "transfer unavailable")
	default:
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "transfer unavailable; check the job status before retrying")
	}
}

func checkTeamTransferRate(c *echo.Context, svc accessservice.RateLimitServiceInterface, cfg httpcontract.ConfigProvider, subject string) error {
	if svc == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "transfer unavailable")
	}
	limit := 100
	if cfg != nil && cfg.GetRateLimitPerMinute() > 0 {
		limit = cfg.GetRateLimitPerMinute()
	}
	allowed, remaining, reset, err := svc.Check(c.Request().Context(), subject, transfer.Route, limit)
	if err != nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "transfer unavailable")
	}
	if previous, err := strconv.Atoi(c.Response().Header().Get("X-RateLimit-Remaining")); err == nil && previous < remaining {
		remaining = previous
	}
	c.Response().Header().Set("X-RateLimit-Limit", strconv.Itoa(limit))
	c.Response().Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
	c.Response().Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
	if !allowed {
		c.Response().Header().Set("Retry-After", response.RetryAfter(reset))
		return httperr.New(httperr.RATE_LIMITED, "rate limit exceeded")
	}
	return nil
}

func RegisterTeamTransferRoutes(e *echo.Echo, svc *transfer.Service, rateLimit accessservice.RateLimitServiceInterface, cfg httpcontract.ConfigProvider, logger httpcontract.LogProvider) {
	if e == nil || svc == nil {
		return
	}
	deny := func(c *echo.Context, stage string, reason transferRejection) error {
		warnTransferRejection(c, logger, stage, reason)
		return httperr.New(httperr.AUTH_INVALID, "transfer authorization denied")
	}
	checkRate := func(c *echo.Context, stage, subject string) error {
		err := checkTeamTransferRate(c, rateLimit, cfg, subject)
		if err != nil {
			var apiErr *httperr.APIError
			if errors.As(err, &apiErr) && apiErr.Code == httperr.RATE_LIMITED {
				warnTransferRejection(c, logger, stage, "rate_limited")
			} else {
				warnTransferRejection(c, logger, stage, "rate_check_unavailable")
			}
		}
		return err
	}
	peerBoundary := func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if err := checkRate(c, "peer_ip_rate", "team-transfer:ip:"+c.RealIP()); err != nil {
				return err
			}
			switch {
			case presentedTransferHeader(c.Request(), "Authorization", "Proxy-Authorization", "Cookie", "X-Control-Portal-Token", "X-Api-Key", "Api-Key"):
				return deny(c, "peer_request", "raw_credentials")
			case c.Request().URL.RawQuery != "":
				return deny(c, "peer_request", "query_not_allowed")
			case c.Request().Header.Get("Content-Encoding") != "":
				return deny(c, "peer_request", "unsupported_encoding")
			}
			err := next(c)
			var apiErr *httperr.APIError
			if errors.As(err, &apiErr) {
				switch apiErr.Code {
				case httperr.RATE_LIMITED, httperr.SERVICE_UNAVAILABLE:
					return err
				case httperr.VALIDATION_ERROR:
					return deny(c, "peer_body", transferBodyRejection(apiErr))
				case httperr.INTERNAL_ERROR:
					return httperr.New(httperr.SERVICE_UNAVAILABLE, "transfer unavailable")
				default:
					return deny(c, "peer_authorization", "peer_denied")
				}
			}
			if err != nil {
				if transfer.IsPolicyError(err) {
					return deny(c, "peer_authorization", "peer_denied")
				}
				return httperr.New(httperr.SERVICE_UNAVAILABLE, "transfer unavailable")
			}
			return nil
		}
	}
	e.POST(transfer.Route, func(c *echo.Context) error {
		body := httpmw.MustGetValidatedBody[transferWireRequest](c.Request().Context(), teamTransferBodyKey)
		if err := checkRate(c, "peer_pairing_rate", "team-transfer:pairing:"+body.PairingID.String()); err != nil {
			return err
		}
		reply, err := svc.HandlePeer(c.Request().Context(), transfer.WireRequest{PairingID: body.PairingID, Envelope: body.Envelope})
		if err != nil {
			return err
		}
		return response.SuccessOK(c, reply)
	}, transferNoStore, peerBoundary, httpmw.BindAndValidateStrict[transferWireRequest](teamTransferBodyKey))
}
