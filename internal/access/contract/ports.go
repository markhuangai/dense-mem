// Package contract contains the dependency-safe contracts shared by the
// Access application and its PostgreSQL adapter.
package contract

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/markhuangai/dense-mem/internal/domain"
	knowledgecontract "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
)

var (
	ErrTeamProvisioned                 = errors.New("directory provisioning is active")
	ErrTeamTransferBusy                = errors.New("incomplete team transfer or privacy decision")
	ErrTeamCopyHeld                    = errors.New("local transfer copy hold")
	ErrTeamOwnership                   = errors.New("cannot separate private owners")
	ErrMembershipEndedAfterCheck       = errors.New("membership ended after entitlement check")
	ErrSSOEntitlementSuperseded        = errors.New("sso entitlement check superseded")
	ErrTeamInactive                    = knowledgecontract.ErrTeamInactive
	ErrImportedMembershipDenied        = errors.New("imported membership access remains denied")
	ErrCredentialNameConflict          = errors.New("credential name is already in use")
	ErrCredentialOwnerConflict         = errors.New("credential owner is already in use")
	ErrTeamNotFound                    = errors.New("team not found")
	ErrTeamNameConflict                = errors.New("team name already exists")
	ErrDirectoryResourceNotFound       = errors.New("directory resource not found")
	ErrControlIdentityNotFound         = errors.New("control identity resource not found")
	ErrControlIdentityInvalid          = errors.New("control identity resource is invalid")
	ErrDirectoryIdentityNotProvisioned = errors.New("directory identity is not provisioned and active")
	ErrDirectoryManagedMapping         = errors.New("directory-managed sso mappings are read-only")
	ErrDirectoryResourceConflict       = errors.New("directory resource conflict")
	ErrDirectoryInvalidValue           = errors.New("directory resource is invalid")
	ErrDirectoryReconcileStale         = errors.New("directory reconcile plan is stale")
	ErrSSOIdentityConflict             = errors.New("sso identity conflicts with a different external identity")
)

type SSOLookupError struct {
	Reason string
	Denied bool
}

func (e *SSOLookupError) Error() string { return e.Reason }

type mappingActorKey struct{}
type MappingActor struct{ Method, Identity, CorrelationID string }

func WithMappingActor(ctx context.Context, actor MappingActor) context.Context {
	return context.WithValue(ctx, mappingActorKey{}, actor)
}
func MappingActorFromContext(ctx context.Context) MappingActor {
	actor, _ := ctx.Value(mappingActorKey{}).(MappingActor)
	return actor
}

// The Control confirmation refers to one selected mapping revision.
type mappingRevisionKey struct{}
type MappingRevision struct {
	TeamID    uuid.UUID
	UpdatedAt time.Time
}

var ErrStaleMapping = errors.New("mapping changed since it was reviewed")

func WithMappingRevision(ctx context.Context, revision MappingRevision) context.Context {
	return context.WithValue(ctx, mappingRevisionKey{}, revision)
}
func MappingRevisionFromContext(ctx context.Context) (MappingRevision, bool) {
	revision, ok := ctx.Value(mappingRevisionKey{}).(MappingRevision)
	return revision, ok
}

type entitlementCheckContextKey struct{}

func WithSSOEntitlementCheck(ctx context.Context, check domain.SSOEntitlementCheck) context.Context {
	return context.WithValue(ctx, entitlementCheckContextKey{}, check)
}

func SSOEntitlementCheckFromContext(ctx context.Context) (domain.SSOEntitlementCheck, bool) {
	check, ok := ctx.Value(entitlementCheckContextKey{}).(domain.SSOEntitlementCheck)
	return check, ok
}

// LastUsedUpdate is one admitted API-key activity timestamp.
type LastUsedUpdate struct {
	ID uuid.UUID
	At time.Time
}

// CredentialDeletionAuditInput carries actor metadata for the atomic
// credential-delete and audit transaction. Privacy owns this value because it
// is consumed by the privacy-owned transaction boundary.
type CredentialDeletionAuditInput = privacycontract.CredentialDeletionAuditInput

// CredentialDeletionStore is retained as an Access-facing alias while the
// Privacy contract owns the retirement transaction boundary.
type CredentialDeletionStore = privacycontract.CredentialDeletionStore

func NormalizeDirectoryUserPageRequest(request domain.DirectoryPageRequest) (domain.DirectoryPageRequest, error) {
	return normalizeDirectoryPageRequest(request, "user", "userName")
}

func NormalizeDirectoryGroupPageRequest(request domain.DirectoryPageRequest) (domain.DirectoryPageRequest, error) {
	return normalizeDirectoryPageRequest(request, "group", "displayName")
}

func normalizeDirectoryPageRequest(request domain.DirectoryPageRequest, resource, nameField string) (domain.DirectoryPageRequest, error) {
	if request.Offset < 0 || request.Limit < 0 || request.Limit > domain.DirectoryPageMaxResults {
		return domain.DirectoryPageRequest{}, fmt.Errorf("%w: directory page bounds are invalid", ErrDirectoryInvalidValue)
	}
	request.FilterField = strings.TrimSpace(request.FilterField)
	request.FilterValue = strings.TrimSpace(request.FilterValue)
	switch request.FilterField {
	case "", nameField, "externalId":
	case "id":
		id, err := uuid.Parse(request.FilterValue)
		if err != nil {
			return domain.DirectoryPageRequest{}, fmt.Errorf("%w: directory %s id filter is invalid", ErrDirectoryInvalidValue, resource)
		}
		request.FilterValue = id.String()
	default:
		return domain.DirectoryPageRequest{}, fmt.Errorf("%w: directory %s filter is invalid", ErrDirectoryInvalidValue, resource)
	}
	return request, nil
}
