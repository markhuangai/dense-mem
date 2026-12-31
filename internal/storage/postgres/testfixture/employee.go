//go:build integration

package testfixture

import (
	"context"
	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"testing"
)

// EmployeeSession binds a test caller to a real session in the selected
// membership, so issuance and deletion exercise production ownership checks.
func EmployeeSession(t testing.TB, ctx context.Context, db *gorm.DB, rls interface {
	WithSystemTx(context.Context, *gorm.DB, func(*gorm.DB) error) error
}, team, identity uuid.UUID) context.Context {
	t.Helper()
	hash := uuid.NewString()
	var member uuid.UUID
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Raw(`INSERT INTO sso_sessions(session_hash,identity_id,provider_id,membership_id,team_id,csrf_hash,expires_at)
 SELECT $1,m.actor_identity_id,m.sso_provider_id,m.id,m.team_id,$2,now()+interval '1 hour'
 FROM team_memberships m WHERE m.actor_identity_id=$3 AND m.team_id=$4 AND m.ended_at IS NULL RETURNING membership_id`,
			hash, uuid.NewString(), identity, team).Row().Scan(&member)
	}))
	return access.WithEmployeeSession(requestctx.WithAuthenticationVerified(requestctx.WithActor(ctx, requestctx.Actor{
		TeamID: team, IdentityID: identity, MembershipID: member, Role: "member", Grants: []string{"read"}, AuthMethod: "sso_session",
	})), hash)
}
