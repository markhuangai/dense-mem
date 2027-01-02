package contract

import (
	"context"
	"errors"
	"github.com/google/uuid"
	auditcontract "github.com/markhuangai/dense-mem/internal/audit/contract"
)

type Rotation struct {
	Revision          int64
	OwnerMembershipID uuid.UUID
	Audit             auditcontract.Entry
}

type employeeSessionKey struct{}

func WithEmployeeSession(ctx context.Context, fingerprint string) context.Context {
	return context.WithValue(ctx, employeeSessionKey{}, fingerprint)
}

func EmployeeSession(ctx context.Context) string {
	fingerprint, _ := ctx.Value(employeeSessionKey{}).(string)
	return fingerprint
}

// ErrPortalSessionStale indicates that login lost a race with key retirement or rotation.
var ErrPortalSessionStale = errors.New("credential changed during sign-in")
