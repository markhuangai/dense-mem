package serverapp

import (
	"github.com/markhuangai/dense-mem/internal/access/zitadel"
	"time"

	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/observability"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

type accessApplicationDependencies struct {
	BoundCredentialExpiry bool
	ControlToken          string
	UserPortalBasePath    string
	TeamRepo              accessservice.TeamStore
	CredentialRepo        accessservice.CredentialStore
	ActiveCredentialRepo  accessservice.ActiveCredentialRepository
	CredentialActivity    accessservice.CredentialActivityStore
	CredentialBatch       credentialLastUsedBatchRepository
	SSORepo               accessservice.SSOStore
	PortalSessionRepo     accessservice.PortalSessionStore
	DirectoryIdentityRepo accessservice.DirectoryIdentityStore
	ControlIdentityRepo   accessservice.ControlIdentityStore
	CredentialVerifier    crypto.CredentialVerifier
	ActivityWriter        *accessservice.CredentialActivityWriter
	AuthVerifyConcurrency int
	Audit                 accessservice.AuditService
	RuntimeConfig         accessservice.SSORuntimeConfigProvider
	Logger                observability.LogProvider
	StatePurger           accessservice.TeamStatePurger
	SessionInvalidator    accessservice.CredentialSessionInvalidator
	OAuthASRepo           accessservice.OAuthASStore
	OAuthCredentials      accessservice.OAuthASCredentialAuthority
}

type accessAuthenticationApplication struct {
	CredentialVerifier crypto.CredentialVerifier
	ActivityWriter     *accessservice.CredentialActivityWriter
}

func buildAccessAuthenticationApplication(
	credentialRepo accessservice.CredentialActivityStore,
	credentialBatch credentialLastUsedBatchRepository,
	verifyConcurrency int,
	logger observability.LogProvider,
) accessAuthenticationApplication {
	return accessAuthenticationApplication{
		CredentialVerifier: crypto.NewArgon2Verifier(verifyConcurrency),
		ActivityWriter: accessservice.NewCredentialActivityWriterWithBatch(
			credentialRepo,
			newCredentialActivityBatchAdapter(credentialBatch),
			logger,
		),
	}
}

type accessApplication struct {
	CredentialVerifier   crypto.CredentialVerifier
	ActivityWriter       *accessservice.CredentialActivityWriter
	TeamService          *accessservice.TeamServiceImpl
	CredentialService    *accessservice.CredentialServiceImpl
	SSOService           *accessservice.SSOService
	PortalSessionService *accessservice.UserPortalSessionService
	DirectoryIdentity    *accessservice.DirectoryIdentityService
	ControlIdentity      *accessservice.ControlIdentityService
	OAuthAS              *accessservice.OAuthASService
	OAuthGrantActivity   *accessservice.OAuthGrantActivityWriter
}

func buildAccessApplication(deps accessApplicationDependencies) accessApplication {
	credentialVerifier := deps.CredentialVerifier
	if credentialVerifier == nil {
		credentialVerifier = crypto.NewArgon2Verifier(deps.AuthVerifyConcurrency)
	}
	activityWriter := deps.ActivityWriter
	if activityWriter == nil {
		activityWriter = accessservice.NewCredentialActivityWriterWithBatch(
			deps.CredentialActivity,
			newCredentialActivityBatchAdapter(deps.CredentialBatch),
			deps.Logger,
		)
	}
	rootLogger := rootSlogLogger(deps.Logger)
	teamService := accessservice.NewTeamServiceWithLogger(deps.TeamRepo, deps.Audit, deps.StatePurger, rootLogger)
	credentialService := accessservice.NewCredentialServiceWithLogger(deps.CredentialRepo, teamService, deps.Audit, deps.SessionInvalidator, rootLogger)
	ssoService := accessservice.NewSSOService(deps.SSORepo, accessservice.SSOConfig{
		RuntimeConfig:      deps.RuntimeConfig,
		UserPortalBasePath: deps.UserPortalBasePath,
		Logger:             deps.Logger,
		RoleReader:         zitadel.NewReader(nil, deps.Logger),
	})
	var oauthAS *accessservice.OAuthASService
	var oauthGrantActivity *accessservice.OAuthGrantActivityWriter
	if deps.OAuthASRepo != nil {
		oauthAS = accessservice.NewOAuthASService(accessservice.OAuthASDeps{
			Store:                    deps.OAuthASRepo,
			BoundCredentialExpiry:    deps.BoundCredentialExpiry,
			Authority:                ssoService,
			SSO:                      ssoService,
			SSOStore:                 deps.SSORepo,
			Credentials:              deps.OAuthCredentials,
			CredentialVerifier:       credentialVerifier,
			CredentialLookupPrefixes: crypto.GetLookupPrefixes,
			Audit:                    deps.Audit,
			Logger:                   deps.Logger,
		})
		oauthGrantActivity = accessservice.NewOAuthGrantActivityWriter(deps.OAuthASRepo, deps.Logger, time.Minute)
	}
	portal := accessservice.NewUserPortalSessionService(deps.PortalSessionRepo, deps.ActiveCredentialRepo, nil)
	if deps.BoundCredentialExpiry {
		portal.BoundCredentialExpiry()
	}
	return accessApplication{
		CredentialVerifier:   credentialVerifier,
		ActivityWriter:       activityWriter,
		TeamService:          teamService,
		CredentialService:    credentialService,
		SSOService:           ssoService,
		PortalSessionService: portal,
		DirectoryIdentity: accessservice.NewDirectoryIdentityService(deps.DirectoryIdentityRepo, accessservice.DirectoryIdentityConfig{
			CredentialVerifier: credentialVerifier,
		}),
		ControlIdentity: accessservice.NewControlIdentityService(deps.ControlIdentityRepo, deps.SSORepo, accessservice.ControlIdentityConfig{
			ControlToken:  deps.ControlToken,
			RuntimeConfig: deps.RuntimeConfig,
		}),
		OAuthAS:            oauthAS,
		OAuthGrantActivity: oauthGrantActivity,
	}
}
