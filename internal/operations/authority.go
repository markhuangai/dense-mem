package operations

import (
	"context"
	"errors"
	"fmt"

	"github.com/markhuangai/dense-mem/internal/domain"
	operationscontract "github.com/markhuangai/dense-mem/internal/operations/contract"
)

var ErrAuthorityBlocked = errors.New("authority bootstrap blocked")

const CutoverMarkerVersion = domain.V3AuthorityVersion

type AuthorityMode string

const AuthorityActive AuthorityMode = "active"

type AuthorityBootstrap struct {
	Mode             AuthorityMode
	Marker           *domain.CompatibilityMarker
	ReadinessMessage string
}

func ClassifyAuthority(ctx context.Context, store operationscontract.AuthorityReader) (AuthorityBootstrap, error) {
	if store == nil {
		return AuthorityBootstrap{}, fmt.Errorf("%w: authority store is required", ErrAuthorityBlocked)
	}
	marker, err := store.GetLatestMarker(ctx)
	if err != nil {
		return AuthorityBootstrap{}, fmt.Errorf("%w: read compatibility marker: %w", ErrAuthorityBlocked, err)
	}
	return classifyAuthorityMarker(marker)
}

func classifyAuthorityMarker(marker *domain.CompatibilityMarker) (AuthorityBootstrap, error) {
	if marker == nil {
		return AuthorityBootstrap{}, fmt.Errorf("%w: compatible cutover marker is required before startup", ErrAuthorityBlocked)
	}
	if !validOrigin(marker.MarkerKind) || marker.Version != CutoverMarkerVersion {
		return AuthorityBootstrap{}, fmt.Errorf("%w: exact v3 authority marker is required", ErrAuthorityBlocked)
	}
	switch marker.Status {
	case domain.MigrationMarkerCompatible:
		return AuthorityBootstrap{
			Mode:             AuthorityActive,
			Marker:           marker,
			ReadinessMessage: "compatible authority marker present",
		}, nil
	case domain.MigrationMarkerIncompatible, domain.MigrationMarkerCorrupt:
		return AuthorityBootstrap{}, fmt.Errorf("%w: compatibility marker status %s", ErrAuthorityBlocked, marker.Status)
	default:
		return AuthorityBootstrap{}, fmt.Errorf("%w: unknown compatibility marker status %s", ErrAuthorityBlocked, marker.Status)
	}
}

func CheckActiveAuthority(authority AuthorityBootstrap) error {
	if authority.Mode != AuthorityActive ||
		authority.Marker == nil ||
		!validOrigin(authority.Marker.MarkerKind) ||
		authority.Marker.Version != CutoverMarkerVersion ||
		authority.Marker.Status != domain.MigrationMarkerCompatible {
		return fmt.Errorf("%w: compatible authority marker is required", ErrAuthorityBlocked)
	}
	return nil
}

func validOrigin(kind string) bool { return kind == domain.V3Fresh || kind == domain.V3Upgrade }
