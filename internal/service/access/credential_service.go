package access

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	auditcontract "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

// CreateCredentialRequest represents a request to create a standard API credential.
// Every standard credential belongs to one credential. Scopes are normalized into
// canonical read/read-write sets.
type CreateCredentialRequest struct {
	Name              string     `json:"name"`
	RateLimit         int        `json:"rate_limit"`
	ExpiresAt         *time.Time `json:"expires_at"`
	Scopes            []string   `json:"scopes"`
	Role              string     `json:"role"`
	OwnerIdentityID   *uuid.UUID `json:"-"`
	OwnerMembershipID uuid.UUID  `json:"-"`
	ReadOwnerNotes    bool       `json:"-"`
}

const (
	CredentialScopeRead   = "read"
	CredentialScopeWrite  = "write"
	CredentialRoleManager = "manager"
	CredentialRoleMember  = "member"
)

var standardCredentialScopes = []string{CredentialScopeRead, CredentialScopeWrite}

const credentialScopeValidationMessage = "api credential scopes must be [read] or [read, write]"

// StandardCredentialScopes returns the default read/write scope set.
func StandardCredentialScopes() []string {
	return append([]string(nil), standardCredentialScopes...)
}

// CredentialScopeValidationMessage returns the user-facing validation message for
// supported API-credential scope sets.
func CredentialScopeValidationMessage() string {
	return credentialScopeValidationMessage
}

// NormalizeCredentialScopes returns the canonical scope set for a credential creation
// request. Empty input preserves the historical default: read/write.
func NormalizeCredentialScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return StandardCredentialScopes(), nil
	}

	var hasRead, hasWrite bool
	for _, raw := range scopes {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case CredentialScopeRead:
			hasRead = true
		case CredentialScopeWrite:
			hasWrite = true
		default:
			return nil, httperr.New(httperr.VALIDATION_ERROR, credentialScopeValidationMessage)
		}
	}

	if !hasRead {
		return nil, httperr.New(httperr.VALIDATION_ERROR, credentialScopeValidationMessage)
	}

	normalized := []string{CredentialScopeRead}
	if hasWrite {
		normalized = append(normalized, CredentialScopeWrite)
	}
	return normalized, nil
}

func hasCredentialScope(scopes []string, target string) bool {
	for _, scope := range scopes {
		if scope == target {
			return true
		}
	}
	return false
}

func NormalizeCredentialRole(role string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "":
		return "", nil
	case CredentialRoleManager:
		return CredentialRoleManager, nil
	case CredentialRoleMember:
		return CredentialRoleMember, nil
	default:
		return "", httperr.New(httperr.VALIDATION_ERROR, "api credential role must be either manager or member")
	}
}

func normalizeCredentialName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", httperr.New(httperr.VALIDATION_ERROR, "credential name is required")
	}
	if len([]rune(trimmed)) > 100 {
		return "", httperr.New(httperr.VALIDATION_ERROR, "credential name must be at most 100 characters")
	}
	return trimmed, nil
}

func credentialConflict(message, reasonCode, nextAction, remediation string, retryable bool) error {
	return httperr.WithGuidance(
		httperr.New(httperr.CONFLICT, message), reasonCode, nextAction, remediation, retryable, nil, "",
	)
}

func credentialNameConflict(err error, name string) error {
	if errors.Is(err, accesscontract.ErrCredentialNameConflict) {
		return credentialConflict(fmt.Sprintf("credential with name '%s' already exists for this team", name), "credential_name_conflict", "correct_and_resubmit", "Choose a different credential name and submit the request again.", false)
	}
	return nil
}

func credentialCreateConflict(err error, name string) error {
	if errors.Is(err, accesscontract.ErrCredentialOwnerConflict) {
		return credentialConflict("api credential already exists for this owner and team", "credential_exists", "correct_and_resubmit", "Use the existing credential or choose a different credential owner and name, then submit again.", false)
	}
	return credentialNameConflict(err, name)
}

// CredentialService is the companion interface for API credential business logic.
// Consumers and tests depend on this abstraction rather than the concrete struct.
type CredentialService interface {
	CreateCredential(ctx context.Context, teamID uuid.UUID, req CreateCredentialRequest, actorCredentialID *string, actorRole, clientIP, correlationID string) (*domain.Credential, string, error)
	ListByTeam(ctx context.Context, teamID uuid.UUID, limit, offset int) ([]*domain.Credential, error)
	CountByTeam(ctx context.Context, teamID uuid.UUID) (int64, error)
	// GetByIDForTeam returns the credential only when it belongs to teamID; NOT_FOUND otherwise (no existence oracle).
	GetByIDForTeam(ctx context.Context, teamID, id uuid.UUID) (*domain.Credential, error)
	// ListSSOOwnedCredentials returns active credentials owned by one SSO identity in one team.
	ListSSOOwnedCredentials(ctx context.Context, teamID, identityID uuid.UUID) ([]*domain.Credential, error)
	// GetSSOOwnedCredentialByID returns one active credential only when its team, owner, and ID match.
	GetSSOOwnedCredentialByID(ctx context.Context, teamID, identityID, credentialID uuid.UUID) (*domain.Credential, error)
	// RevokeForTeam revokes the credential only when it belongs to teamID; NOT_FOUND otherwise.
	RevokeForTeam(ctx context.Context, teamID, id uuid.UUID, actorCredentialID *string, actorRole, clientIP, correlationID string) error
	// DeleteForTeam retires the credential only when it belongs to teamID; NOT_FOUND otherwise.
	DeleteForTeam(ctx context.Context, teamID, id uuid.UUID, actorCredentialID *string, actorRole, clientIP, correlationID string) error
	// UpdateNameForTeam renames the credential without changing credential material.
	UpdateNameForTeam(ctx context.Context, teamID, id uuid.UUID, name string, actorCredentialID *string, actorRole, clientIP, correlationID string) (*domain.Credential, error)
	// UpdateRoleForTeam changes the credential role without changing credential material.
	// Manager targets persist read/write scopes.
	UpdateRoleForTeam(ctx context.Context, teamID, id uuid.UUID, role string, actorCredentialID *string, actorRole, clientIP, correlationID string) (*domain.Credential, error)
	// UpdateScopesForTeam changes the credential scopes without changing credential material.
	UpdateScopesForTeam(ctx context.Context, teamID, id uuid.UUID, scopes []string, actorCredentialID *string, actorRole, clientIP, correlationID string) (*domain.Credential, error)
	// RotateForTeam rotates credential material in place for a named credential.
	RotateForTeam(ctx context.Context, teamID, id uuid.UUID, req CreateCredentialRequest, actorCredentialID *string, actorRole, clientIP, correlationID string) (*domain.Credential, string, error)
}

// SSOOwnedCredentialService provides owner-scoped lifecycle operations for
// credentials created from an SSO session. Team-manager APIs continue to use
// the broader team-scoped methods above.
type SSOOwnedCredentialService interface {
	RotateSSOOwnedCredential(ctx context.Context, teamID, identityID, credentialID uuid.UUID, req CreateCredentialRequest, actorCredentialID *string, actorRole, clientIP, correlationID string) (*domain.Credential, string, error)
	RevokeSSOOwnedCredential(ctx context.Context, teamID, identityID, credentialID uuid.UUID, actorCredentialID *string, actorRole, clientIP, correlationID string) error
}

// CredentialServiceImpl implements the CredentialService interface.
type CredentialServiceImpl struct {
	repo               CredentialStore
	teamService        TeamService
	auditService       AuditService
	sessionInvalidator CredentialSessionInvalidator
	logger             *slog.Logger
}

// Ensure CredentialServiceImpl implements CredentialService
var _ CredentialService = (*CredentialServiceImpl)(nil)

// NewCredentialService creates a new API credential service instance.
func NewCredentialService(
	repo CredentialStore,
	teamService TeamService,
	auditService AuditService,
	sessionInvalidator CredentialSessionInvalidator,
) *CredentialServiceImpl {
	return &CredentialServiceImpl{
		repo:               repo,
		teamService:        teamService,
		auditService:       auditService,
		sessionInvalidator: sessionInvalidator,
		logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// NewCredentialServiceWithLogger creates a new API credential service instance with a custom logger.
func NewCredentialServiceWithLogger(
	repo CredentialStore,
	teamService TeamService,
	auditService AuditService,
	sessionInvalidator CredentialSessionInvalidator,
	logger *slog.Logger,
) *CredentialServiceImpl {
	return &CredentialServiceImpl{
		repo:               repo,
		teamService:        teamService,
		auditService:       auditService,
		sessionInvalidator: sessionInvalidator,
		logger:             logger,
	}
}

// logAuditError logs an audit service error with structured logging.
func (s *CredentialServiceImpl) logAuditError(err error, operation, credentialID, correlationID string) {
	if s.logger == nil {
		return
	}
	s.logger.Error("audit_log_write_failed",
		slog.String("error", err.Error()),
		slog.String("operation", operation),
		slog.String("key_id", credentialID),
		slog.String("correlation_id", correlationID),
	)
}

// CreateCredential creates a new standard API credential for a team.
// Returns the created credential and the plaintext raw credential (returned exactly once).
func (s *CredentialServiceImpl) CreateCredential(ctx context.Context, teamID uuid.UUID, req CreateCredentialRequest, actorCredentialID *string, actorRole, clientIP, correlationID string) (*domain.Credential, string, error) {
	// Verify team exists
	_, err := s.teamService.Get(ctx, teamID)
	if err != nil {
		return nil, "", fmt.Errorf("failed to verify team: %w", err)
	}

	scopes, err := NormalizeCredentialScopes(req.Scopes)
	if err != nil {
		return nil, "", err
	}

	role, err := NormalizeCredentialRole(req.Role)
	if err != nil {
		return nil, "", err
	}
	class := domain.TeamCredential
	if req.OwnerIdentityID != nil {
		if req.OwnerMembershipID == uuid.Nil || *req.OwnerIdentityID == uuid.Nil || role == CredentialRoleManager || (len(req.Scopes) > 0 && slices.Contains(scopes, CredentialScopeWrite)) {
			return nil, "", httperr.New(httperr.FORBIDDEN, "personal keys require a current owner and read-only team access")
		}
		class, role, scopes = domain.PersonalCredential, CredentialRoleMember, []string{CredentialScopeRead}
	} else if req.ReadOwnerNotes || req.OwnerMembershipID != uuid.Nil {
		return nil, "", httperr.New(httperr.FORBIDDEN, "team credentials cannot access SSO notes")
	}
	if role == "" {
		count, err := s.repo.CountByTeam(ctx, teamID)
		if err != nil {
			return nil, "", fmt.Errorf("failed to count credentials: %w", err)
		}
		if count == 0 {
			role = CredentialRoleManager
		} else {
			role = CredentialRoleMember
		}
	}
	if role == CredentialRoleManager {
		scopes = StandardCredentialScopes()
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "default credential"
	}

	// Generate raw credential
	rawKey, err := crypto.GenerateRawKeyForCredential(name)
	if err != nil {
		return nil, "", fmt.Errorf("failed to generate raw credential: %w", err)
	}

	// Hash the credential
	keyHash, err := crypto.HashKey(rawKey)
	if err != nil {
		return nil, "", fmt.Errorf("failed to hash credential: %w", err)
	}

	// Create the credential record
	credential := &domain.Credential{
		TeamID:            teamID,
		Name:              name,
		KeyHash:           keyHash,
		KeyPrefix:         crypto.GetKeyPrefix(rawKey),
		KeySuffix:         crypto.GetKeySuffix(rawKey),
		Scopes:            scopes,
		Role:              role,
		RateLimit:         req.RateLimit,
		ExpiresAt:         req.ExpiresAt,
		OwnerIdentityID:   req.OwnerIdentityID,
		OwnerMembershipID: req.OwnerMembershipID,
		Class:             class,
		ReadOwnerNotes:    req.ReadOwnerNotes,
	}

	if err := s.repo.CreateCredential(ctx, credential); err != nil {
		if errors.Is(err, accesscontract.ErrSSOEntitlementSuperseded) {
			return nil, "", httperr.New(httperr.FORBIDDEN, "credential issuer no longer authorized")
		}
		if conflict := credentialCreateConflict(err, name); conflict != nil {
			return nil, "", conflict
		}
		if errors.Is(err, accesscontract.ErrTeamInactive) {
			return nil, "", httperr.New(httperr.NOT_FOUND, fmt.Sprintf("team with id '%s' not found", teamID.String()))
		}
		return nil, "", fmt.Errorf("failed to create api credential: %w", err)
	}

	// Audit the creation (without the raw credential or hash)
	afterPayload := map[string]interface{}{
		"id":               credential.ID.String(),
		"team_id":          credential.TeamID.String(),
		"credential_name":  credential.Name,
		"scopes":           credential.Scopes,
		"rate_limit":       credential.RateLimit,
		"role":             credential.GetRole(),
		"memory_access":    credential.MemoryCapabilities(),
		"management":       class,
		"read_owner_notes": req.ReadOwnerNotes,
	}
	if credential.ExpiresAt != nil {
		afterPayload["expires_at"] = credential.ExpiresAt.Format(time.RFC3339)
	}

	teamIDStr := teamID.String()
	if err := s.auditService.CredentialCreated(ctx, &teamIDStr, credential.ID.String(), afterPayload, actorCredentialID, actorRole, clientIP, correlationID); err != nil {
		// Log the audit failure but don't fail the operation
		s.logAuditError(err, "CREATE", credential.ID.String(), correlationID)
	}

	// Return the credential (without hash) and the raw credential (shown exactly once)
	credential.KeyHash = ""
	return credential, rawKey, nil
}

// UpdateRoleForTeam changes a credential's administrative role without
// changing credential material. Manager teams always keep read/write access.
func (s *CredentialServiceImpl) UpdateRoleForTeam(ctx context.Context, teamID, id uuid.UUID, role string, actorCredentialID *string, actorRole, clientIP, correlationID string) (*domain.Credential, error) {
	normalizedRole, err := NormalizeCredentialRole(role)
	if err != nil {
		return nil, err
	}
	if normalizedRole == "" {
		return nil, httperr.New(httperr.VALIDATION_ERROR, "api credential role is required")
	}

	credential, err := s.repo.GetByIDForTeam(ctx, teamID, id)
	if err != nil {
		return nil, fmt.Errorf("failed to get credential: %w", err)
	}
	if credential == nil {
		return nil, httperr.New(httperr.NOT_FOUND, fmt.Sprintf("credential with id '%s' not found", id.String()))
	}
	if credential.Class == domain.PersonalCredential || credential.OwnerIdentityID != nil {
		return nil, httperr.New(httperr.FORBIDDEN, "this credential cannot be changed through team administration")
	}
	currentRole := credential.GetRole()
	nextScopes := append([]string(nil), credential.Scopes...)
	if normalizedRole == CredentialRoleManager {
		nextScopes = StandardCredentialScopes()
	}
	if currentRole == normalizedRole && slices.Equal(credential.Scopes, nextScopes) {
		credential.KeyHash = ""
		credential.Role = normalizedRole
		credential.Scopes = nextScopes
		return credential, nil
	}

	beforePayload := map[string]interface{}{
		"team_id":    teamID.String(),
		"profile_id": credential.ID.String(),
		"role":       currentRole,
		"scopes":     append([]string(nil), credential.Scopes...),
	}

	rows, err := s.repo.UpdateRoleForTeam(ctx, teamID, id, normalizedRole, nextScopes)
	if err != nil {
		return nil, fmt.Errorf("failed to update credential role: %w", err)
	}
	if rows == 0 {
		return nil, httperr.New(httperr.NOT_FOUND, fmt.Sprintf("credential with id '%s' not found", id.String()))
	}

	credential.KeyHash = ""
	credential.Role = normalizedRole
	credential.Scopes = nextScopes

	teamIDStr := teamID.String()
	if err := s.auditService.Append(ctx, AuditLogEntry{
		ProfileID:     &teamIDStr,
		Operation:     "UPDATE",
		EntityType:    "api_key",
		EntityID:      credential.ID.String(),
		BeforePayload: beforePayload,
		AfterPayload: map[string]interface{}{
			"team_id":    teamID.String(),
			"profile_id": credential.ID.String(),
			"role":       normalizedRole,
			"scopes":     nextScopes,
		},
		ActorKeyID:    actorCredentialID,
		ActorRole:     actorRole,
		ClientIP:      clientIP,
		CorrelationID: correlationID,
	}); err != nil {
		s.logAuditError(err, "UPDATE_ROLE", credential.ID.String(), correlationID)
	}

	return s.GetByIDForTeam(ctx, teamID, id)
}

// UpdateScopesForTeam changes a credential's data scopes without rotating
// its credential. Manager teams always keep read/write.
func (s *CredentialServiceImpl) UpdateScopesForTeam(ctx context.Context, teamID, id uuid.UUID, scopes []string, actorCredentialID *string, actorRole, clientIP, correlationID string) (*domain.Credential, error) {
	if len(scopes) == 0 {
		return nil, httperr.New(httperr.VALIDATION_ERROR, credentialScopeValidationMessage)
	}
	normalizedScopes, err := NormalizeCredentialScopes(scopes)
	if err != nil {
		return nil, err
	}

	credential, err := s.repo.GetByIDForTeam(ctx, teamID, id)
	if err != nil {
		return nil, fmt.Errorf("failed to get credential: %w", err)
	}
	if credential == nil {
		return nil, httperr.New(httperr.NOT_FOUND, fmt.Sprintf("credential with id '%s' not found", id.String()))
	}
	if credential.Class == domain.PersonalCredential || credential.OwnerIdentityID != nil {
		return nil, httperr.New(httperr.FORBIDDEN, "this credential cannot be changed through team administration")
	}
	if credential.GetRole() == CredentialRoleManager {
		normalizedScopes = StandardCredentialScopes()
	}
	if slices.Equal(credential.Scopes, normalizedScopes) {
		credential.KeyHash = ""
		credential.Scopes = normalizedScopes
		return credential, nil
	}

	beforePayload := map[string]interface{}{
		"team_id":    teamID.String(),
		"profile_id": credential.ID.String(),
		"scopes":     append([]string{}, credential.Scopes...),
	}

	rows, err := s.repo.UpdateScopesForTeam(ctx, teamID, id, normalizedScopes)
	if errors.Is(err, accesscontract.ErrSSOEntitlementSuperseded) {
		return nil, httperr.New(httperr.CONFLICT, "access changed, reload credentials")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to update credential scopes: %w", err)
	}
	if rows == 0 {
		return nil, httperr.New(httperr.NOT_FOUND, fmt.Sprintf("credential with id '%s' not found", id.String()))
	}

	credential.KeyHash = ""
	credential.Scopes = normalizedScopes

	teamIDStr := teamID.String()
	if err := s.auditService.Append(ctx, AuditLogEntry{
		ProfileID:     &teamIDStr,
		Operation:     "UPDATE",
		EntityType:    "api_key",
		EntityID:      credential.ID.String(),
		BeforePayload: beforePayload,
		AfterPayload: map[string]interface{}{
			"team_id":    teamID.String(),
			"profile_id": credential.ID.String(),
			"scopes":     normalizedScopes,
		},
		ActorKeyID:    actorCredentialID,
		ActorRole:     actorRole,
		ClientIP:      clientIP,
		CorrelationID: correlationID,
	}); err != nil {
		s.logAuditError(err, "UPDATE_SCOPES", credential.ID.String(), correlationID)
	}

	return s.GetByIDForTeam(ctx, teamID, id)
}

// UpdateNameForTeam renames a credential without rotating its credential.
func (s *CredentialServiceImpl) UpdateNameForTeam(ctx context.Context, teamID, id uuid.UUID, name string, actorCredentialID *string, actorRole, clientIP, correlationID string) (*domain.Credential, error) {
	normalizedName, err := normalizeCredentialName(name)
	if err != nil {
		return nil, err
	}

	credential, err := s.repo.GetByIDForTeam(ctx, teamID, id)
	if err != nil {
		return nil, fmt.Errorf("failed to get credential: %w", err)
	}
	if credential == nil {
		return nil, httperr.New(httperr.NOT_FOUND, fmt.Sprintf("credential with id '%s' not found", id.String()))
	}
	if credential.Class == domain.PersonalCredential || credential.OwnerIdentityID != nil {
		return nil, httperr.New(httperr.FORBIDDEN, "this credential cannot be changed through team administration")
	}

	currentName := credential.Name
	if currentName == normalizedName {
		credential.KeyHash = ""
		credential.Name = normalizedName
		return credential, nil
	}

	beforePayload := map[string]interface{}{
		"team_id":      teamID.String(),
		"profile_id":   credential.ID.String(),
		"profile_name": currentName,
	}

	rows, err := s.repo.UpdateNameForTeam(ctx, teamID, id, normalizedName)
	if errors.Is(err, accesscontract.ErrSSOEntitlementSuperseded) {
		return nil, httperr.New(httperr.CONFLICT, "access changed, reload credentials")
	}
	if err != nil {
		if conflict := credentialNameConflict(err, normalizedName); conflict != nil {
			return nil, conflict
		}
		return nil, fmt.Errorf("failed to update credential name: %w", err)
	}
	if rows == 0 {
		return nil, httperr.New(httperr.NOT_FOUND, fmt.Sprintf("credential with id '%s' not found", id.String()))
	}

	credential.KeyHash = ""
	credential.Name = normalizedName

	teamIDStr := teamID.String()
	if err := s.auditService.Append(ctx, AuditLogEntry{
		ProfileID:     &teamIDStr,
		Operation:     "UPDATE",
		EntityType:    "api_key",
		EntityID:      credential.ID.String(),
		BeforePayload: beforePayload,
		AfterPayload: map[string]interface{}{
			"team_id":      teamID.String(),
			"profile_id":   credential.ID.String(),
			"profile_name": normalizedName,
		},
		ActorKeyID:    actorCredentialID,
		ActorRole:     actorRole,
		ClientIP:      clientIP,
		CorrelationID: correlationID,
	}); err != nil {
		s.logAuditError(err, "UPDATE", credential.ID.String(), correlationID)
	}

	return credential, nil
}

// RotateForTeam rotates a credential's API credential in place.
func (s *CredentialServiceImpl) RotateForTeam(ctx context.Context, teamID, id uuid.UUID, req CreateCredentialRequest, actorCredentialID *string, actorRole, clientIP, correlationID string) (*domain.Credential, string, error) {
	return s.rotateCredential(ctx, teamID, id, req, actorCredentialID, actorRole, clientIP, correlationID, uuid.Nil)
}

func (s *CredentialServiceImpl) rotateCredential(ctx context.Context, teamID, id uuid.UUID, req CreateCredentialRequest, actorCredentialID *string, actorRole, clientIP, correlationID string, owner uuid.UUID) (*domain.Credential, string, error) {
	credential, err := s.repo.GetByIDForTeam(ctx, teamID, id)
	if err != nil {
		return nil, "", fmt.Errorf("failed to get credential: %w", err)
	}
	if credential == nil {
		return nil, "", httperr.New(httperr.NOT_FOUND, fmt.Sprintf("credential with id '%s' not found", id.String()))
	}
	actor, employee := requestctx.ActorFromContext(ctx)
	rotation := accesscontract.Rotation{Revision: credential.KeyRevision}
	if credential.Class == domain.PersonalCredential || credential.OwnerIdentityID != nil || owner != uuid.Nil {
		if !employee || actor.AuthMethod != "sso_session" || actor.TeamID != teamID || actor.CredentialID != nil ||
			owner == uuid.Nil || actor.IdentityID != owner || credential.OwnerIdentityID == nil || *credential.OwnerIdentityID != owner ||
			actor.MembershipID != credential.OwnerMembershipID || credential.Class != domain.PersonalCredential {
			return nil, "", httperr.New(httperr.FORBIDDEN, "only the personal key owner can rotate it")
		}
		rotation.OwnerMembershipID = actor.MembershipID
	}
	if actor.CredentialID != nil && *actor.CredentialID == id {
		rotation.Revision = actor.KeyRevision
	}
	if credential.RevokedAt != nil {
		return nil, "", credentialConflict("api credential is revoked and cannot rotate", "credential_revoked", "stop", "Stop the rotation and use an active credential.", false)
	}

	name := credential.Name
	rawKey, err := crypto.GenerateRawKeyForCredential(name)
	if err != nil {
		return nil, "", fmt.Errorf("failed to generate raw credential: %w", err)
	}
	keyHash, err := crypto.HashKey(rawKey)
	if err != nil {
		return nil, "", fmt.Errorf("failed to hash credential: %w", err)
	}

	writer, ok := s.auditService.(interface {
		Prepare(context.Context, AuditLogEntry) (auditcontract.Entry, error)
	})
	if !ok {
		return nil, "", httperr.New(httperr.SERVICE_UNAVAILABLE, "rotation audit unavailable")
	}
	team := teamID.String()
	rotation.Audit, err = writer.Prepare(ctx, AuditLogEntry{
		ProfileID: &team, Operation: "ROTATE_KEY", EntityType: "api_key", EntityID: id.String(),
		ActorKeyID: actorCredentialID, ActorRole: actorRole, ClientIP: clientIP, CorrelationID: correlationID,
		AfterPayload: map[string]any{"team_id": team, "profile_id": id.String(), "credential_name": credential.Name, "key_revision": rotation.Revision + 1},
	})
	if err != nil {
		return nil, "", err
	}
	credential, err = s.repo.RotateForTeam(ctx, teamID, id, keyHash, crypto.GetKeyPrefix(rawKey), crypto.GetKeySuffix(rawKey), req.ExpiresAt, rotation)
	if errors.Is(err, accesscontract.ErrSSOEntitlementSuperseded) {
		return nil, "", httperr.New(httperr.CONFLICT, "access changed, reload credentials")
	}
	if err != nil {
		return nil, "", fmt.Errorf("failed to rotate credential credential: %w", err)
	}
	if credential == nil {
		return nil, "", httperr.New(httperr.NOT_FOUND, fmt.Sprintf("credential with id '%s' not found", id.String()))
	}
	if s.sessionInvalidator != nil {
		if err := s.sessionInvalidator.InvalidateCredentialSessions(ctx, teamID.String(), id.String()); err != nil {
			s.logger.Warn("session_invalidation_failed", slog.String("error", err.Error()), slog.String("team_id", id.String()))
		}
	}

	credential.KeyHash = ""

	return credential, rawKey, nil
}

// SetOwnerReading changes only the right to read the employee's notes.
// The selected membership comes from authentication, never from the form.
func (s *CredentialServiceImpl) SetOwnerReading(ctx context.Context, team, key uuid.UUID, revision int64, enabled bool, ip, correlation string) (*domain.Credential, error) {
	actor, ok := requestctx.ActorFromContext(ctx)
	if !ok || actor.AuthMethod != "sso_session" || actor.TeamID != team || actor.CredentialID != nil || revision < 1 {
		return nil, httperr.New(httperr.FORBIDDEN, "verified employee session required")
	}
	store, ok := s.repo.(interface {
		SetOwnerReading(context.Context, uuid.UUID, uuid.UUID, int64, bool, auditcontract.Entry) (*domain.Credential, error)
	})
	writer, canAudit := s.auditService.(interface {
		Prepare(context.Context, AuditLogEntry) (auditcontract.Entry, error)
	})
	if !ok || !canAudit {
		return nil, httperr.New(httperr.SERVICE_UNAVAILABLE, "private reading settings unavailable")
	}
	teamID := team.String()
	record, err := writer.Prepare(ctx, AuditLogEntry{ProfileID: &teamID, Operation: "UPDATE", EntityType: "api_key", EntityID: key.String(),
		ActorRole: actor.Role, ClientIP: ip, CorrelationID: correlation,
		AfterPayload: map[string]any{"read_owner_notes": enabled, "read_revision": revision + 1},
		Metadata:     map[string]any{"issuer_membership_id": actor.MembershipID}})
	if err != nil {
		return nil, err
	}
	updated, err := store.SetOwnerReading(ctx, team, key, revision, enabled, record)
	if errors.Is(err, accesscontract.ErrSSOEntitlementSuperseded) {
		return nil, httperr.New(httperr.CONFLICT, "access changed, reload My credentials")
	}
	return updated, err
}

// ListByTeam retrieves API credentials for a team.
// Never returns the key_hash field.
func (s *CredentialServiceImpl) ListByTeam(ctx context.Context, teamID uuid.UUID, limit, offset int) ([]*domain.Credential, error) {
	return s.repo.ListByTeam(ctx, teamID, limit, offset)
}

// CountByTeam returns the total number of API credentials for a team (used for pagination totals).
func (s *CredentialServiceImpl) CountByTeam(ctx context.Context, teamID uuid.UUID) (int64, error) {
	return s.repo.CountByTeam(ctx, teamID)
}

// GetByIDForTeam retrieves an API credential by ID scoped to the caller's team.
// Returns NOT_FOUND when the id/team combination does not match (prevents existence oracle).
func (s *CredentialServiceImpl) GetByIDForTeam(ctx context.Context, teamID, id uuid.UUID) (*domain.Credential, error) {
	credential, err := s.repo.GetByIDForTeam(ctx, teamID, id)
	if err != nil {
		return nil, fmt.Errorf("failed to get api credential for team: %w", err)
	}
	if credential == nil {
		return nil, httperr.New(httperr.NOT_FOUND, fmt.Sprintf("api credential with id '%s' not found", id.String()))
	}
	return credential, nil
}

func (s *CredentialServiceImpl) ListSSOOwnedCredentials(ctx context.Context, teamID, identityID uuid.UUID) ([]*domain.Credential, error) {
	credentials, err := s.repo.ListSSOOwnedCredentials(ctx, teamID, identityID)
	if err != nil {
		return nil, fmt.Errorf("failed to list sso-owned api credentials for team: %w", err)
	}
	return credentials, nil
}

func (s *CredentialServiceImpl) GetSSOOwnedCredentialByID(ctx context.Context, teamID, identityID, credentialID uuid.UUID) (*domain.Credential, error) {
	credential, err := s.repo.GetSSOOwnedCredentialByID(ctx, teamID, identityID, credentialID)
	if err != nil {
		return nil, fmt.Errorf("failed to get sso-owned api credential for team: %w", err)
	}
	if credential == nil {
		return nil, httperr.New(httperr.NOT_FOUND, fmt.Sprintf("api credential with id '%s' not found", credentialID.String()))
	}
	return credential, nil
}

// RotateSSOOwnedCredential verifies the SSO owner and credential ID in the
// service layer before rotating the stable credential record in place.
func (s *CredentialServiceImpl) RotateSSOOwnedCredential(ctx context.Context, teamID, identityID, credentialID uuid.UUID, req CreateCredentialRequest, actorCredentialID *string, actorRole, clientIP, correlationID string) (*domain.Credential, string, error) {
	if _, err := s.GetSSOOwnedCredentialByID(ctx, teamID, identityID, credentialID); err != nil {
		return nil, "", err
	}
	return s.rotateCredential(ctx, teamID, credentialID, req, actorCredentialID, actorRole, clientIP, correlationID, identityID)
}

// RevokeSSOOwnedCredential verifies the SSO owner and credential ID in the
// service layer before revoking only the selected credential.
func (s *CredentialServiceImpl) RevokeSSOOwnedCredential(ctx context.Context, teamID, identityID, credentialID uuid.UUID, actorCredentialID *string, actorRole, clientIP, correlationID string) error {
	if _, err := s.GetSSOOwnedCredentialByID(ctx, teamID, identityID, credentialID); err != nil {
		return err
	}
	return s.RevokeForTeam(ctx, teamID, credentialID, actorCredentialID, actorRole, clientIP, correlationID)
}

// RevokeForTeam revokes an API credential scoped to the caller's team.
// Returns NOT_FOUND when the id/team combination does not match.
// Invalidates active sessions and writes audit.
func (s *CredentialServiceImpl) RevokeForTeam(ctx context.Context, teamID, id uuid.UUID, actorCredentialID *string, actorRole, clientIP, correlationID string) error {
	// Fetch under team scope for audit before-payload and to verify ownership.
	credential, err := s.repo.GetRevocationTarget(ctx, teamID, id)
	if err != nil {
		return fmt.Errorf("failed to get api credential for team: %w", err)
	}
	if credential == nil {
		return httperr.New(httperr.NOT_FOUND, fmt.Sprintf("api credential with id '%s' not found", id.String()))
	}
	if credential.RevokedAt != nil {
		return credentialConflict("api credential is already revoked", "credential_revoked", "stop", "Stop the revoke request; this credential is already revoked.", false)
	}

	beforePayload := map[string]interface{}{
		"id":         credential.ID.String(),
		"team_id":    credential.TeamID.String(),
		"name":       credential.Name,
		"scopes":     credential.Scopes,
		"rate_limit": credential.RateLimit,
		"revoked_at": nil,
	}

	rows, err := s.repo.RevokeForTeam(ctx, teamID, id)
	if err != nil {
		return fmt.Errorf("failed to revoke api credential for team: %w", err)
	}
	if rows == 0 {
		// Race: credential was revoked or reassigned between check and update.
		return httperr.New(httperr.NOT_FOUND, fmt.Sprintf("api credential with id '%s' not found", id.String()))
	}

	if s.sessionInvalidator != nil {
		if err := s.sessionInvalidator.InvalidateCredentialSessions(ctx, teamID.String(), id.String()); err != nil {
			s.logger.Warn("session_invalidation_failed", slog.String("error", err.Error()), slog.String("key_id", id.String()))
		}
	}

	teamIDStr := teamID.String()
	if err := s.auditService.CredentialRevoked(ctx, &teamIDStr, credential.ID.String(), beforePayload, actorCredentialID, actorRole, clientIP, correlationID); err != nil {
		s.logAuditError(err, "REVOKE", credential.ID.String(), correlationID)
	}

	return nil
}

// DeleteForTeam retires the credential and records its audit in one transaction.
// Invalidate sessions only after retirement and actor reconciliation succeed.
func (s *CredentialServiceImpl) DeleteForTeam(ctx context.Context, teamID, id uuid.UUID, actorCredentialID *string, actorRole, clientIP, correlationID string) error {
	if actorRole == "control" {
		target, err := s.repo.GetRevocationTarget(ctx, teamID, id)
		if err != nil {
			return fmt.Errorf("lookup credential for retirement: %w", err)
		}
		if target == nil {
			return httperr.New(httperr.NOT_FOUND, "api credential not found")
		}
	} else if _, err := s.GetByIDForTeam(ctx, teamID, id); err != nil {
		return err
	}
	rows, err := s.repo.DeleteForTeamWithAudit(ctx, teamID, id, CredentialDeletionAuditInput{
		ActorCredentialID: actorCredentialID,
		ActorRole:         actorRole,
		ClientIP:          clientIP,
		CorrelationID:     correlationID,
	})
	if errors.Is(err, accesscontract.ErrSSOEntitlementSuperseded) {
		return httperr.New(httperr.CONFLICT, "access changed, reload credentials")
	}
	if err != nil {
		return fmt.Errorf("failed to delete api credential for team: %w", err)
	}
	if rows == 0 {
		return httperr.New(httperr.NOT_FOUND, fmt.Sprintf("api credential with id '%s' not found", id.String()))
	}

	if s.sessionInvalidator != nil {
		if err := s.sessionInvalidator.InvalidateCredentialSessions(ctx, teamID.String(), id.String()); err != nil {
			s.logger.Warn("session_invalidation_failed", slog.String("key_id", id.String()))
		}
	}

	return nil
}
