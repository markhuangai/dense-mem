package serverapp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/config"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"github.com/markhuangai/dense-mem/internal/observability"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	access "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	"github.com/markhuangai/dense-mem/internal/settings"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	topics "github.com/markhuangai/dense-mem/internal/topics/postgres"
	"github.com/markhuangai/dense-mem/internal/transfer"
	transferclient "github.com/markhuangai/dense-mem/internal/transfer/client"
	transferpostgres "github.com/markhuangai/dense-mem/internal/transfer/postgres"
	"gorm.io/gorm"
)

func buildTeamTransferApplication(ctx context.Context, cfg config.Config, db *gorm.DB, rls storage.RLSHelper, authority *access.ControlIdentityService, searchRepo search.SearchRepository, knowledgeOwner *knowledge.Store, topicOwner *topics.Store, provider semanticwrite.PlainBatchProvider, teamSettings *settings.AppConfigServiceImpl, privateMemoryOwner *privacy.Store, logger observability.LogProvider) (*transfer.Service, error) {
	repository := transferpostgres.NewStore(db, rls).WithSearchOwners(knowledgeOwner, topicOwner).WithTeamSettings(teamSettings).WithAccessOwner(accesspostgres.NewSSORepository(db, rls)).WithPrivacyOwner(privateMemoryOwner)
	identity, err := repository.Identity(ctx)
	if err != nil {
		return nil, err
	}
	descriptor, err := json.Marshal(struct {
		Purpose, Endpoint, Model, Credential string
		Dimensions                           int
	}{"dense-mem.transfer.embedding-deployment.v1", cfg.GetAIAPIURL(), cfg.GetAIEmbeddingModel(), cfg.GetAIAPIKey(), cfg.GetAIEmbeddingDimensions()})
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, identity.SigningKey)
	_, _ = mac.Write(descriptor)
	providerFingerprint := hex.EncodeToString(mac.Sum(nil))
	configuration := func(callCtx context.Context) (transfer.RebuildConfiguration, error) {
		active, err := searchRepo.GetActiveSearchContract(callCtx)
		if err != nil {
			return transfer.RebuildConfiguration{}, err
		}
		if active == nil || active.EmbeddingModel != provider.ModelName() || active.EmbeddingDimensions != provider.Dimensions() || !provider.IsAvailable() {
			return transfer.RebuildConfiguration{}, transfer.ErrBlocked
		}
		contract := transfer.SearchContract{Provider: active.EmbeddingProvider, Model: active.EmbeddingModel, Dimensions: active.EmbeddingDimensions, Metric: active.DistanceMetric, Normalization: active.VectorNormalization, DocumentVersion: fmt.Sprint(active.DocumentFormatVersion), QueryVersion: fmt.Sprint(active.QueryFormatVersion), DeploymentFingerprint: transfer.Digest([]byte("dense-mem.transfer.embedding-endpoint.v1:" + cfg.GetAIAPIURL()))}
		raw, err := json.Marshal(contract)
		if err != nil {
			return transfer.RebuildConfiguration{}, err
		}
		contract.Fingerprint = transfer.Digest(raw)
		return transfer.RebuildConfiguration{Contract: contract, ProviderFingerprint: providerFingerprint, ActiveContract: *active, Timeout: time.Duration(cfg.GetAIEmbeddingTimeoutSeconds()) * time.Second, Fence: semanticwrite.Fence{Model: active.EmbeddingModel, Dimensions: active.EmbeddingDimensions, EmbeddingContractID: active.EmbeddingContractID, SearchGenerationID: active.SearchIndexGenerationID, SearchGenerationVersion: int64(active.IndexGeneration)}}, nil
	}
	repository.WithRebuildConfiguration(configuration)
	rebuilder := transfer.NewSearchRebuilder(repository, semanticwrite.NewProviderExecutor(provider), configuration, logger)
	return transfer.NewService(repository, transferclient.New(), authority, rebuilder, logger), nil
}
