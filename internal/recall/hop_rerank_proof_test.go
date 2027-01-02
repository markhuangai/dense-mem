package recall

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/markhuangai/dense-mem/internal/domain"
	equivalence "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	"github.com/stretchr/testify/require"
)

type hopProofStore struct {
	*hopPolicyStore
	groups              []equivalence.RecallEvidenceGroup
	bridges             []rc.EvidenceBridge
	resolved            []string
	missingCurrent      string
	hydrateErr          error
	beginErr, endErr    error
	bridgeErr, knownErr error
	organizationState   string
	insideSnapshot      bool
	onHydrate           func()
}

func (f *hopProofStore) WithEvidenceSnapshot(_ context.Context, _ string, read func(rc.SearchRepository) error) error {
	if f.beginErr != nil {
		return f.beginErr
	}
	f.insideSnapshot = true
	defer func() { f.insideSnapshot = false }()
	if err := read(f); err != nil {
		return err
	}
	return f.endErr
}

func (f *hopProofStore) HydrateEvidence(ctx context.Context, in rc.RecallEvidenceInput, c *search.ActiveSearchContract, ids []string) (map[string]rc.RecallEvidenceHit, error) {
	if f.onHydrate != nil {
		f.onHydrate()
	}
	if f.hydrateErr != nil {
		return nil, f.hydrateErr
	}
	hits, err := f.hopPolicyStore.HydrateEvidence(ctx, in, c, ids)
	if in.KnownAt == nil {
		delete(hits, f.missingCurrent)
	}
	return hits, err
}

func (f *hopProofStore) HydrateOrganizedEvidence(ctx context.Context, in rc.RecallEvidenceInput, c *search.ActiveSearchContract, ids []string) (*rc.EvidenceHydration, error) {
	hits, err := f.HydrateEvidence(ctx, in, c, ids)
	return &rc.EvidenceHydration{Hits: hits, Groups: f.groups, OrganizationDegradation: f.organizationState}, err
}

func (f *hopProofStore) ResolveHopKnownEvidence(context.Context, string, string, []string) ([]string, error) {
	return f.resolved, f.knownErr
}

func (f *hopProofStore) ReadEvidenceBridges(context.Context, rc.RecallEvidenceInput, *search.ActiveSearchContract, []string) ([]rc.EvidenceBridge, error) {
	return f.bridges, f.bridgeErr
}

func admitHopRerank(t *testing.T, ctx context.Context, f *hopProofStore, in rc.RecallEvidenceInput, hits ...rc.RecallEvidenceHit) error {
	t.Helper()
	r := Retrieval{repository: f}
	ctx, guard := r.guardHopRerank(ctx, in, &rc.RecallEvidenceResult{Results: hits})
	require.NotNil(t, guard)
	require.True(t, modelprovider.AdmissionPayloadProtection(ctx))
	err := modelprovider.NotifyAdmission(ctx)
	require.Equal(t, err, guard.failure())
	require.False(t, f.insideSnapshot, "shortlist proof must end before dispatch")
	return err
}

func TestRecallHopRerankReprovesTemporalRowsAndTheirBridges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*hopProofStore, *rc.EvidenceBridge)
		want   error
	}{
		{"current history and bridge", nil, nil},
		{"historical row no longer current", func(f *hopProofStore, b *rc.EvidenceBridge) { f.missingCurrent = b.EvidenceID }, errStaleHopEvidence},
		{"bridge term changed", func(f *hopProofStore, _ *rc.EvidenceBridge) { f.bridges[0].Term = "different" }, errStaleHopEvidence},
		{"bridge seed excerpt changed", func(_ *hopProofStore, b *rc.EvidenceBridge) { b.SeedExcerpt = "no longer present" }, errStaleHopEvidence},
		{"bridge read lost connection", func(f *hopProofStore, _ *rc.EvidenceBridge) { f.bridgeErr = driver.ErrBadConn }, errHopSearch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			space := hopFixtureSpace(domain.MemorySpaceTeamShared)
			a := hopFixtureActor(space)
			ctx, _ := beginHop(hopFixtureContext(t.Context(), a, nil), a, RecallRequest{})
			ctx = withRecallBranch(ctx, space)
			seed, hit := hopFixtureHit("Raven harbor"), hopFixtureHit("Old port records")
			b := rc.EvidenceBridge{SeedID: seed.EvidenceID, SeedExcerpt: "Raven", EvidenceID: hit.EvidenceID, Term: "harbor", Fanout: 2}
			f := &hopProofStore{
				hopPolicyStore: &hopPolicyStore{base: map[string][]rc.RecallEvidenceHit{space.ID.String(): {seed, hit}}},
				bridges:        []rc.EvidenceBridge{b},
			}
			if tc.change != nil {
				tc.change(f, &b)
			}
			hit.Bridge = &b
			past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
			in := rc.RecallEvidenceInput{TeamID: a.TeamID.String(), SpaceID: space.ID.String(), SpaceKind: string(space.Kind), KnownAt: &past}
			require.ErrorIs(t, admitHopRerank(t, ctx, f, in, hit), tc.want)
		})
	}
}

func TestRecallHopRerankReprovesEquivalenceAndKnownAliases(t *testing.T) {
	space := hopFixtureSpace(domain.MemorySpaceTeamShared)
	a := hopFixtureActor(space)
	ctx, _ := beginHop(hopFixtureContext(t.Context(), a, nil), a, RecallRequest{})
	ctx = withRecallBranch(ctx, space)
	hit, alternate := hopFixtureHit("Project Laurel"), hopFixtureHit("Laurel access road")
	hit.EquivalentEvidenceIDs = []string{alternate.EvidenceID}
	f := &hopProofStore{
		hopPolicyStore: &hopPolicyStore{base: map[string][]rc.RecallEvidenceHit{space.ID.String(): {hit, alternate}}},
		groups:         []equivalence.RecallEvidenceGroup{{ID: "laurel", Members: []string{hit.EvidenceID, alternate.EvidenceID}}},
	}
	in := rc.RecallEvidenceInput{TeamID: a.TeamID.String(), SpaceID: space.ID.String(), SpaceKind: string(space.Kind), OrganizationEnabled: true}
	require.NoError(t, admitHopRerank(t, ctx, f, in, hit))
	in.KnownEvidenceIDs = []string{uuid.NewString()}
	f.resolved = []string{alternate.EvidenceID}
	require.ErrorIs(t, admitHopRerank(t, ctx, f, in, hit), errStaleHopEvidence, "a newly resolved exclusion suppresses its whole eligible group")
	f.resolved = nil
	f.groups[0].Members = []string{hit.EvidenceID}
	require.ErrorIs(t, admitHopRerank(t, ctx, f, in, hit), errStaleHopEvidence, "an alternate no longer belongs to the group")
	f.organizationState = "equivalence_stale"
	require.ErrorIs(t, admitHopRerank(t, ctx, f, in, hit), errStaleHopEvidence)
	f.hydrateErr = driver.ErrBadConn
	require.ErrorIs(t, admitHopRerank(t, ctx, f, in, hit), errHopSearch)
}

func TestRecallHopPrivateRerankFallbackRequiresHealthySharedAndLocalProofFailure(t *testing.T) {
	local := errors.New("synthetic proof statement unavailable")
	for _, tc := range []struct {
		name      string
		degraded  bool
		loseGrant bool
		change    func(*hopProofStore)
		want      error
	}{
		{"isolated private hydration failure", false, false, func(f *hopProofStore) { f.hydrateErr = local }, errHopPrivateShortlist},
		{"unhealthy shared basis cannot protect private fallback", true, false, func(f *hopProofStore) { f.hydrateErr = local }, errHopSearch},
		{"snapshot open failure", false, false, func(f *hopProofStore) { f.beginErr = local }, errHopSearch},
		{"snapshot close failure", false, false, func(f *hopProofStore) { f.endErr = local }, errHopSearch},
		{"private alias lookup unavailable", false, false, func(f *hopProofStore) { f.knownErr = local }, errHopPrivateShortlist},
		{"database permission denied", false, false, func(f *hopProofStore) { f.hydrateErr = &pgconn.PgError{Code: "42501"} }, errHopSearch},
		{"scope denial in proof", false, false, func(f *hopProofStore) { f.hydrateErr = equivalence.ErrUnauthorized }, errMissingHopScope},
		{"connection lost during proof", false, false, func(f *hopProofStore) { f.hydrateErr = driver.ErrBadConn }, errHopSearch},
		{"canceled proof is not optional", false, false, func(f *hopProofStore) { f.hydrateErr = context.Canceled }, errHopSearch},
		{"revocation after isolated proof failure", false, true, func(f *hopProofStore) { f.hydrateErr = local }, requestctx.ErrRecallReadDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shared := hopFixtureSpace(domain.MemorySpaceTeamShared)
			private := hopFixtureSpace(domain.MemorySpacePrivate)
			a := hopFixtureActor(shared, private)
			admitted := true
			ctx := hopFixtureContext(t.Context(), a, func(context.Context) (requestctx.Actor, error) {
				if !admitted {
					return requestctx.Actor{}, requestctx.ErrRecallReadDenied
				}
				return a, nil
			})
			ctx, h := beginHop(ctx, a, RecallRequest{})
			state := "current"
			if tc.degraded {
				state = "failed"
			}
			h.spaces[shared.ID.String()] = &hopSpace{branch: shared, initial: &RecallResult{SearchState: state}}
			h.spaces[private.ID.String()] = &hopSpace{branch: private, initial: &RecallResult{SearchState: "current"}}
			ctx = withRecallBranch(context.WithValue(ctx, hopTraceKey{}, hopTrace{run: h, round: 1, lookup: 1}), private)
			hit := hopFixtureHit("Private synthetic match")
			f := &hopProofStore{hopPolicyStore: &hopPolicyStore{base: map[string][]rc.RecallEvidenceHit{private.ID.String(): {hit}}}}
			f.onHydrate = func() {
				require.True(t, f.insideSnapshot)
				admitted = !tc.loseGrant
			}
			tc.change(f)
			in := rc.RecallEvidenceInput{TeamID: a.TeamID.String(), SpaceID: private.ID.String(), SpaceKind: string(private.Kind), KnownEvidenceIDs: []string{uuid.NewString()}}
			err := admitHopRerank(t, ctx, f, in, hit)
			require.ErrorIs(t, err, tc.want)
			if tc.want == errHopPrivateShortlist {
				require.NotContains(t, err.Error(), local.Error(), "optional result cannot carry backend details")
			} else {
				require.NotErrorIs(t, err, errHopPrivateShortlist)
			}
		})
	}
}
