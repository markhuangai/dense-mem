package requestctx

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/markhuangai/dense-mem/internal/domain"
)

// ErrRecallReadRecheck marks a required authorization failure, never optional
// provider degradation.
var ErrRecallReadRecheck = errors.New("live Recall authorization failed")

// ErrRecallReadDenied identifies a confirmed loss of the originally admitted read.
var ErrRecallReadDenied = fmt.Errorf("%w: read permission is no longer available", ErrRecallReadRecheck)

type recallReadKey struct{}
type recallReadAuthority struct {
	admitted Actor
	refresh  func(context.Context) (Actor, error)
}

// WithRecallReadAuthority binds the authenticated request to its original
// authenticator; neither tool arguments nor diagnostic credentials supply it.
func WithRecallReadAuthority(ctx context.Context, refresh func(context.Context) (Actor, error)) context.Context {
	if !AuthenticationVerifiedFromContext(ctx) || refresh == nil {
		return ctx
	}
	actor, ok := ActorFromContext(ctx)
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, recallReadKey{}, recallReadAuthority{admitted: actor, refresh: refresh})
}

// RecheckRecallRead requires the original reader and exact space generation
// to remain authorized at the point sensitive material is reused.
func RecheckRecallRead(ctx context.Context, space domain.MemorySpaceAccess) error {
	if ctx == nil {
		return ErrRecallReadDenied
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	authority, ok := ctx.Value(recallReadKey{}).(recallReadAuthority)
	current, hasCurrent := ActorFromContext(ctx)
	if !ok || !hasCurrent || !AuthenticationVerifiedFromContext(ctx) ||
		!sameRecallReader(authority.admitted, current) || !permitsRecallRead(authority.admitted, space) || !permitsRecallRead(current, space) {
		return ErrRecallReadDenied
	}
	live, err := authority.refresh(ctx)
	if err != nil {
		if errors.Is(err, ErrRecallReadRecheck) {
			return err
		}
		// A matching interruption is not an authorization verdict. Recall
		// ends optional work at its child deadline and rechecks under the
		// outer request. An unrelated failure must still fail closed.
		if interrupted := ctx.Err(); interrupted != nil && errors.Is(err, interrupted) {
			return interrupted
		}
		return fmt.Errorf("%w: %w", ErrRecallReadRecheck, err)
	}
	if !sameRecallReader(authority.admitted, live) || !permitsRecallRead(live, space) {
		return ErrRecallReadDenied
	}
	return ctx.Err()
}

func sameRecallReader(a, b Actor) bool {
	if a.TeamID == uuid.Nil || a.IdentityID == uuid.Nil || a.MembershipID == uuid.Nil || a.OwnerID == uuid.Nil ||
		a.TeamID != b.TeamID || a.IdentityID != b.IdentityID || a.MembershipID != b.MembershipID || a.OwnerID != b.OwnerID ||
		a.AuthMethod == "" || a.AuthMethod != b.AuthMethod ||
		a.KeyRevision != b.KeyRevision || a.ReadRevision != b.ReadRevision || a.OwnerRead != b.OwnerRead ||
		!slices.Equal(a.Grants, b.Grants) || !slices.Equal(a.AllowedSpaces, b.AllowedSpaces) {
		return false
	}
	if a.CredentialID == nil || b.CredentialID == nil {
		return a.CredentialID == nil && b.CredentialID == nil
	}
	return *a.CredentialID != uuid.Nil && *a.CredentialID == *b.CredentialID
}

func permitsRecallRead(a Actor, space domain.MemorySpaceAccess) bool {
	if owner, ok := a.DelegatedSpace(); ok && owner == space {
		return true
	}
	if !slices.Contains(a.AllowedSpaces, space) {
		return false
	}
	permissions := domain.MemoryCapabilities(a.Grants, a.AllowedSpaces)
	switch space.Kind {
	case domain.MemorySpaceTeamShared:
		return permissions.TeamShared.Read
	case domain.MemorySpacePrivate:
		return permissions.Private.Read
	default:
		return false
	}
}

// DelegatedSpace exposes only a fully bound private read. Write authorization
// always uses AllowedSpaces directly, including when the key's own space is sealed.
func (a Actor) DelegatedSpace() (domain.MemorySpaceAccess, bool) {
	ref := a.OwnerRead
	if a.CredentialID == nil || *a.CredentialID == uuid.Nil || a.KeyRevision < 1 || a.ReadRevision < 1 ||
		a.TeamID == uuid.Nil || a.MembershipID == uuid.Nil || a.OwnerID == uuid.Nil ||
		ref.MembershipID == uuid.Nil || ref.MembershipID == a.MembershipID ||
		ref.Space.ID == uuid.Nil || ref.Space.Generation < 1 || ref.Space.Kind != domain.MemorySpacePrivate ||
		!slices.Contains(a.Grants, "read") || slices.ContainsFunc(a.AllowedSpaces, func(s domain.MemorySpaceAccess) bool { return s.ID == ref.Space.ID }) {
		return domain.MemorySpaceAccess{}, false
	}
	return ref.Space, true
}

func (a Actor) ReadableSpaces() []domain.MemorySpaceAccess {
	spaces := slices.Clone(a.AllowedSpaces)
	if extra, ok := a.DelegatedSpace(); ok {
		spaces = append(spaces, extra)
	}
	return spaces
}

// RecheckDelegatedRead uses the original authenticator outside the retrieval
// snapshot. Re-enabling after withdrawal cannot authorize an old result.
func RecheckDelegatedRead(ctx context.Context) error {
	actor, ok := ActorFromContext(ctx)
	if !ok || actor.OwnerRead == (domain.OwnerRead{}) {
		return nil
	}
	extra, ok := actor.DelegatedSpace()
	if !ok {
		return ErrRecallReadDenied
	}
	return RecheckRecallRead(ctx, extra)
}
