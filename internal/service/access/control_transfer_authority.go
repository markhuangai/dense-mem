package access

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strings"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
)

func (s *ControlIdentityService) transferTokenVersion(reference string) string {
	if s == nil || s.controlToken == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(s.controlToken))
	_, _ = mac.Write([]byte("dense-mem/control-transfer-authority/v1/" + reference))
	return hex.EncodeToString(mac.Sum(nil))
}

func transferSSOBinding(identity domain.SSOIdentity, provider domain.SSOProvider) string {
	return HashSSOToken(strings.Join([]string{"dense-mem/control-transfer-identity/v1", identity.ID.String(), identity.ProviderID.String(), identity.Subject, identity.ExternalID,
		string(provider.Kind), provider.IssuerURL, provider.TenantID, provider.ClientID, provider.IdentityClaim}, "\x00"))
}

func (s *ControlIdentityService) ControlTransferActor(ctx context.Context, cookie, csrf string) (*domain.ControlAuthorityGrant, error) {
	if s == nil {
		return nil, ErrControlAccessDenied
	}
	if strings.HasPrefix(cookie, controlTokenSessionPrefix) {
		if s.controlToken == "" {
			return nil, ErrControlAccessDenied
		}
		if err := s.AuthenticateTokenSession(ctx, cookie, s.controlToken, csrf, true); err != nil {
			return nil, err
		}
		reference := HashSSOToken("dense-mem/control-transfer-session/v1/" + controlTokenSessionHash(cookie, s.controlToken))
		return &domain.ControlAuthorityGrant{Reference: reference, Class: "token_session", AuthorityVersion: s.transferTokenVersion(reference)}, nil
	}
	identity, err := s.AuthenticateSession(ctx, cookie, csrf, true)
	if err != nil {
		return nil, err
	}
	provider, err := s.ssoRepo.GetProvider(ctx, identity.ProviderID)
	if err != nil || provider == nil {
		return nil, ErrControlAccessDenied
	}
	actor := domain.ControlAuthorityGrant{Reference: HashSSOToken("dense-mem/control-transfer-operator/v1/" + identity.ID.String()), IdentityID: identity.ID, Class: "sso", AuthorityVersion: transferSSOBinding(*identity, *provider)}
	if err := s.CheckControlAuthority(ctx, actor); err != nil {
		return nil, err
	}
	return &actor, nil
}

func (s *ControlIdentityService) CheckControlAuthority(ctx context.Context, actor domain.ControlAuthorityGrant) error {
	if s == nil || actor.Reference == "" || len(actor.AuthorityVersion) != 64 {
		return ErrControlAccessDenied
	}
	if actor.Class == "token_session" {
		expected := s.transferTokenVersion(actor.Reference)
		if expected == "" || actor.IdentityID != uuid.Nil || subtle.ConstantTimeCompare([]byte(expected), []byte(actor.AuthorityVersion)) != 1 {
			return ErrControlAccessDenied
		}
		return nil
	}
	if actor.Class != "sso" || actor.IdentityID == uuid.Nil || s.ssoRepo == nil {
		return ErrControlAccessDenied
	}
	identity, err := s.ssoRepo.GetIdentity(ctx, actor.IdentityID)
	if err != nil || identity == nil || !identity.Active {
		return ErrControlAccessDenied
	}
	provider, err := s.ssoRepo.GetProvider(ctx, identity.ProviderID)
	if err != nil || provider == nil || !provider.Enabled || provider.RetiredAt != nil || strings.TrimSpace(provider.GroupsEndpoint) == "" {
		return ErrControlAccessDenied
	}
	if actor.Reference != HashSSOToken("dense-mem/control-transfer-operator/v1/"+identity.ID.String()) || actor.AuthorityVersion != transferSSOBinding(*identity, *provider) {
		return ErrControlAccessDenied
	}
	current, err := s.currentSessionGroups(ctx, *identity, nil)
	if err != nil {
		return ErrControlAccessDenied
	}
	groups, err := s.activeAdminGroups(ctx, identity.ProviderID)
	if err != nil || !controlGroupsMatch(groups, current) {
		return ErrControlAccessDenied
	}
	return nil
}
