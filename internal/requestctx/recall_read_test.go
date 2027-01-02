package requestctx

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
)

func TestRecallHopRechecksAdmittedAndLiveReader(t *testing.T) {
	private := domain.MemorySpaceAccess{ID: uuid.New(), Kind: domain.MemorySpacePrivate, Generation: 2}
	shared := domain.MemorySpaceAccess{ID: uuid.New(), Kind: domain.MemorySpaceTeamShared, Generation: 1}
	credential := uuid.New()
	actor := Actor{TeamID: uuid.New(), MembershipID: uuid.New(), IdentityID: uuid.New(), OwnerID: uuid.New(), CredentialID: &credential,
		AuthMethod: "api_key", Grants: []string{"read", "write"}, AllowedSpaces: []domain.MemorySpaceAccess{private, shared}}
	admitted := WithAuthenticationVerified(WithActor(t.Context(), actor))
	calls := 0
	outage := errors.New("read authority unavailable")
	var refreshErr error
	live := actor
	ctx := WithRecallReadAuthority(admitted, func(context.Context) (Actor, error) {
		calls++
		return live, refreshErr
	})
	require.NoError(t, RecheckRecallRead(ctx, private))
	require.NoError(t, RecheckRecallRead(ctx, shared))
	require.Equal(t, 2, calls)
	live.Grants = []string{"read"}
	require.NoError(t, RecheckRecallRead(ctx, shared), "losing write access does not withdraw read access")
	require.ErrorIs(t, RecheckRecallRead(WithActor(ctx, live), shared), ErrRecallReadDenied)
	for _, tc := range []struct {
		name   string
		change func(*Actor)
	}{
		{"other team", func(a *Actor) { a.TeamID = uuid.New() }},
		{"other identity", func(a *Actor) { a.IdentityID = uuid.New() }},
		{"other owner", func(a *Actor) { a.OwnerID = uuid.New() }},
		{"other membership", func(a *Actor) { a.MembershipID = uuid.New() }},
		{"other credential", func(a *Actor) { id := uuid.New(); a.CredentialID = &id }},
		{"other method", func(a *Actor) { a.AuthMethod = "oauth" }},
		{"read removed", func(a *Actor) { a.Grants = []string{"write"} }},
		{"sealed space", func(a *Actor) { a.AllowedSpaces = []domain.MemorySpaceAccess{shared} }},
		{"new generation", func(a *Actor) { sp := private; sp.Generation++; a.AllowedSpaces = []domain.MemorySpaceAccess{sp} }},
		{"wrong kind", func(a *Actor) {
			sp := private
			sp.Kind = domain.MemorySpaceTeamShared
			a.AllowedSpaces = []domain.MemorySpaceAccess{sp}
		}},
		{"ambiguous scope", func(a *Actor) { a.AllowedSpaces = []domain.MemorySpaceAccess{private, private} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live = actor
			tc.change(&live)
			err := RecheckRecallRead(ctx, private)
			require.ErrorIs(t, err, ErrRecallReadDenied)
			require.ErrorIs(t, err, ErrRecallReadRecheck)
			before := calls
			require.ErrorIs(t, RecheckRecallRead(WithActor(ctx, live), private), ErrRecallReadDenied)
			require.Equal(t, before, calls, "a narrowed or different caller must not invoke another admission")
		})
	}
	live = actor
	refreshErr = outage
	err := RecheckRecallRead(ctx, shared)
	require.ErrorIs(t, err, ErrRecallReadRecheck)
	require.ErrorIs(t, err, outage)
	require.NotErrorIs(t, err, ErrRecallReadDenied)
	before := calls
	for _, untrusted := range []context.Context{admitted, WithAuthenticationSecrets(t.Context(), "redaction-only"),
		WithRecallReadAuthority(WithActor(t.Context(), actor), func(context.Context) (Actor, error) { return actor, nil })} {
		require.ErrorIs(t, RecheckRecallRead(untrusted, private), ErrRecallReadDenied)
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, RecheckRecallRead(ctx, shared), context.Canceled)
	require.Equal(t, before, calls)
}

func TestRecallReadRefreshChecksRequestedSpaces(t *testing.T) {
	private := domain.MemorySpaceAccess{ID: uuid.New(), Kind: domain.MemorySpacePrivate, Generation: 1}
	shared := domain.MemorySpaceAccess{ID: uuid.New(), Kind: domain.MemorySpaceTeamShared, Generation: 1}
	employee := domain.MemorySpaceAccess{ID: uuid.New(), Kind: domain.MemorySpacePrivate, Generation: 1}
	key := uuid.New()
	actor := Actor{
		TeamID: uuid.New(), MembershipID: uuid.New(), IdentityID: uuid.New(), OwnerID: uuid.New(),
		CredentialID: &key, AuthMethod: "api_key", KeyRevision: 1, ReadRevision: 2,
		Grants: []string{"read"}, AllowedSpaces: []domain.MemorySpaceAccess{shared, private},
		OwnerRead: domain.OwnerRead{MembershipID: uuid.New(), Space: employee},
	}
	live := actor
	ctx := WithRecallReadAuthority(WithAuthenticationVerified(WithActor(t.Context(), actor)),
		func(context.Context) (Actor, error) { return live, nil })
	require.NoError(t, RecheckDelegatedRead(ctx))

	// A private reset invalidates the mixed result. A shared-only read
	// still has its original authority.
	next := private
	next.Generation++
	live.AllowedSpaces = []domain.MemorySpaceAccess{shared, next}
	require.NoError(t, RecheckRecallRead(ctx, shared))
	require.ErrorIs(t, RecheckRecallRead(ctx, private), ErrRecallReadDenied)
	require.ErrorIs(t, RecheckRecallRead(ctx, next), ErrRecallReadDenied)
	require.ErrorIs(t, RecheckDelegatedRead(ctx), ErrRecallReadDenied)
	require.ErrorIs(t, RecheckRecallRead(WithActor(ctx, live), shared), ErrRecallReadDenied)

	live = actor
	live.ReadRevision += 2 // Withdrawn and re-enabled with the same space.
	require.ErrorIs(t, RecheckRecallRead(ctx, employee), ErrRecallReadDenied)
	require.ErrorIs(t, RecheckDelegatedRead(ctx), ErrRecallReadDenied)
	live = actor
	live.OwnerRead.Space.Generation++
	require.ErrorIs(t, RecheckRecallRead(ctx, employee), ErrRecallReadDenied)

	live = actor
	live.KeyRevision++
	for _, space := range actor.ReadableSpaces() {
		require.ErrorIs(t, RecheckRecallRead(ctx, space), ErrRecallReadDenied)
	}
	live = actor
	live.Grants = nil
	require.ErrorIs(t, RecheckRecallRead(ctx, shared), ErrRecallReadDenied)
	require.ErrorIs(t, RecheckDelegatedRead(ctx), ErrRecallReadDenied)
}
