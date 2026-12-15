package observability

import (
	"context"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

type controlOperatorContextKey struct{}
type transferContextKey struct{}

type ControlOperatorContext struct {
	IdentityID uuid.UUID
	Class      string
}

type TransferContext struct {
	PairingID, JobID, OperationID, SourceID, DestinationID uuid.UUID
	Phase                                                  string
}

func WithControlOperator(ctx context.Context, operator ControlOperatorContext) context.Context {
	if operator.Class != "sso" && operator.Class != "token_session" {
		return ctx
	}
	return context.WithValue(ctx, controlOperatorContextKey{}, operator)
}

func WithTransferContext(ctx context.Context, transfer TransferContext) context.Context {
	return context.WithValue(ctx, transferContextKey{}, transfer)
}

func trustedContextAttrs(ctx context.Context, protector credentialSnapshotter) map[string]string {
	attrs := make(map[string]string, 3)
	if ctx == nil {
		return attrs
	}
	_, hasActor := requestctx.ActorFromContext(ctx)
	operator, hasOperator := ctx.Value(controlOperatorContextKey{}).(ControlOperatorContext)
	if id := correlation.FromContext(ctx); id != "" &&
		(!correlation.IsClientProvided(ctx) || correlation.IsSafeClientID(id)) &&
		(!correlation.IsClientProvided(ctx) || hasActor || hasOperator || requestctx.AuthenticationVerifiedFromContext(ctx)) {
		attrs["correlation_id"] = protectTrustedCorrelationID(id, protector)
	}
	if actor, ok := requestctx.ActorFromContext(ctx); ok {
		if actor.TeamID != uuid.Nil {
			attrs["team_id"] = actor.TeamID.String()
		}
		if actor.OwnerID != uuid.Nil {
			attrs["profile_id"] = actor.OwnerID.String()
		}
		if actor.CredentialID != nil && *actor.CredentialID != uuid.Nil {
			attrs["credential_id"] = actor.CredentialID.String()
		}
	}
	if hasOperator {
		attrs["actor_class"] = operator.Class
		if operator.IdentityID != uuid.Nil {
			attrs["operator_identity_id"] = operator.IdentityID.String()
		}
	}
	if transfer, ok := ctx.Value(transferContextKey{}).(TransferContext); ok {
		for key, id := range map[string]uuid.UUID{"pairing_id": transfer.PairingID, "transfer_id": transfer.JobID, "operation_id": transfer.OperationID, "source_installation_id": transfer.SourceID, "destination_installation_id": transfer.DestinationID} {
			if id != uuid.Nil {
				attrs[key] = id.String()
			}
		}
		if transfer.Phase != "" && len(transfer.Phase) <= 40 {
			valid := true
			for _, character := range transfer.Phase {
				if character != '_' && (character < 'a' || character > 'z') {
					valid = false
					break
				}
			}
			if valid {
				attrs["phase"] = transfer.Phase
			}
		}
	}
	return attrs
}
