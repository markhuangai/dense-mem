package middleware

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

type refreshAuthenticatedActor func(context.Context) (*domain.AuthenticatedActor, error)

func withRecallReadRefresh(ctx context.Context, method string, refresh refreshAuthenticatedActor) context.Context {
	return requestctx.WithRecallReadAuthority(ctx, func(live context.Context) (requestctx.Actor, error) {
		actor, err := refresh(accessservice.WithRecallSSORecheck(live))
		if err != nil {
			var api *httperr.APIError
			if errors.As(err, &api) && (httperr.HTTPStatusCode(api.Code) == http.StatusUnauthorized || httperr.HTTPStatusCode(api.Code) == http.StatusForbidden) {
				return requestctx.Actor{}, requestctx.ErrRecallReadDenied
			}
			return requestctx.Actor{}, err
		}
		_, projected, err := principalAndActorContext(actor, method, "")
		if err != nil {
			return requestctx.Actor{}, requestctx.ErrRecallReadDenied
		}
		return projected, nil
	})
}

// recallRefreshError preserves only a definite interruption of the refresh
// request. Keep the existing public error and never publish an I/O failure's
// raw cause. The refresh projection still gives confirmed denial priority.
func recallRefreshError(ctx context.Context, cause, public error) error {
	if interrupted := ctx.Err(); interrupted != nil && errors.Is(cause, interrupted) {
		return fmt.Errorf("%w: %w", public, interrupted)
	}
	return public
}

func credentialReadRefresh(repo accessservice.CredentialStore, entitlement SSOEntitlementValidator, prefix, verifiedHash string) refreshAuthenticatedActor {
	return func(ctx context.Context) (*domain.AuthenticatedActor, error) {
		key, err := repo.GetActiveByPrefix(ctx, prefix)
		if err != nil {
			return nil, recallRefreshError(ctx, err, httperr.New(httperr.SERVICE_UNAVAILABLE, "credential lookup unavailable"))
		}
		if key == nil || key.RevokedAt != nil || (key.ExpiresAt != nil && !key.ExpiresAt.After(time.Now())) ||
			verifiedHash == "" || subtle.ConstantTimeCompare([]byte(verifiedHash), []byte(key.KeyHash)) != 1 {
			return nil, requestctx.ErrRecallReadDenied
		}
		return validateRecallCredential(ctx, entitlement, key)
	}
}

func validateRecallCredential(ctx context.Context, entitlement SSOEntitlementValidator, key *domain.Credential) (*domain.AuthenticatedActor, error) {
	if entitlement != nil {
		validated, err := entitlement.ValidateCredential(ctx, key)
		if err != nil {
			return nil, recallRefreshError(ctx, err, ssoAuthError(err))
		}
		if validated == nil {
			return nil, httperr.New(httperr.FORBIDDEN, "sso access denied")
		}
		key = validated
	}
	return domain.AuthenticatedActorFromCredential(key), nil
}
