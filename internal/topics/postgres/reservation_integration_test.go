//go:build integration

package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	searchmaintenance "github.com/markhuangai/dense-mem/internal/search/maintenance"
	searchpostgres "github.com/markhuangai/dense-mem/internal/search/postgres"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The next statement starts after the singleton row has been read and locked.
// Measure through transaction return, including commit, without timing setup.
type admissionTrace struct {
	logger.Interface
	statements int
	locked     time.Time
	competitor chan struct{}
}

func (a *admissionTrace) Trace(ctx context.Context, start time.Time, sql func() (string, int64), err error) {
	a.statements++
	if a.locked.IsZero() {
		query, _ := sql()
		if strings.HasPrefix(query, "SELECT value FROM app_config WHERE key=") {
			a.locked = start
			if a.competitor != nil {
				close(a.competitor)
			}
		}
	}
	a.Interface.Trace(ctx, start, sql, err)
}

func checkVectorReservation(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := topic.WithTopicEmbeddingStage(t.Context())
	_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
	require.NoError(t, err)
	other := maintenanceOtherTeam(t, f)
	revalidationPublish(t, other, topic.Change{Record: testTopic("competing-team")})
	for start := 0; start < 256; start += topic.MaxChanges {
		var changes []topic.Change
		for i := start; i < min(start+topic.MaxChanges, 256); i++ {
			changes = append(changes, topic.Change{Record: testTopic(fmt.Sprintf("reserve-%d", i))})
		}
		revalidationPublish(t, f, changes...)
	}
	window := maintenanceWindow(t, f, concurrencyConfig(t, f, 2, 1))
	var turns [2]*topic.MaintenanceTurn
	var batches [2]*topic.TopicEmbeddingBatch
	for range 2 {
		turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), 3*time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		batch, err := f.store.ReadTopicEmbeddingBatch(ctx, *turn)
		require.NoError(t, err)
		require.NotNil(t, batch)
		index := 0
		if turn.TeamID == other.team {
			index = 1
		}
		turns[index], batches[index] = turn, batch
	}
	require.NotNil(t, batches[0])
	require.NotNil(t, batches[1])
	require.Len(t, batches[0].Topics, 256)
	require.Len(t, batches[1].Topics, 1)
	claim := func(store *Store, i int) (bool, error) {
		return store.ClaimTopicEmbeddings(ctx, *turns[i], window.ID, time.Now(), batches[i])
	}
	// A single stale member must roll back the batch, including the other 255.
	batches[0].Topics[255].Version++
	ok, err := claim(f.store, 0)
	require.ErrorIs(t, err, topic.ErrSourceStale)
	require.False(t, ok)
	batches[0].Topics[255].Version--
	var count int
	require.NoError(t, f.admin.Raw("SELECT count(*) FROM topic_maintenance_work").Row().Scan(&count))
	require.Zero(t, count)
	require.NoError(t, f.admin.Raw("SELECT count(*) FROM topic_maintenance_batches").Row().Scan(&count))
	require.Zero(t, count)

	contender := make(chan struct{})
	traces := [2]*admissionTrace{{Interface: f.app.Logger, competitor: contender}, {Interface: f.app.Logger}}
	var elapsed, held [2]time.Duration
	var admitted [2]bool
	var failures [2]error
	run := func(i int) {
		store := NewStore(f.app.Session(&gorm.Session{Logger: traces[i]}), f.rls)
		start := time.Now()
		admitted[i], failures[i] = claim(store, i)
		end := time.Now()
		elapsed[i], held[i] = end.Sub(start), end.Sub(traces[i].locked)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-contender:
			run(1)
		case <-ctx.Done():
		}
	}()
	run(0)
	require.NoError(t, failures[0])
	require.False(t, traces[0].locked.IsZero())
	<-done
	for i, trace := range traces {
		require.NoError(t, failures[i])
		require.True(t, admitted[i])
		require.False(t, trace.locked.IsZero())
		t.Logf("vector_admission topics=%d statements=%d state_lock=%s elapsed=%s", len(batches[i].Topics), trace.statements, held[i], elapsed[i])
	}
	require.NoError(t, f.admin.Raw("SELECT count(*) FROM topic_maintenance_work WHERE state='active'").Row().Scan(&count))
	require.Equal(t, 257, count)
	require.Equal(t, traces[1].statements, traces[0].statements, "admission SQL count must not grow with batch size")
	_, err = f.store.MaintenanceCommand(ctx, domain.TopicMaintenanceCommand{Action: "pause", OperationKey: uuid.NewString()}, time.Now(), nil)
	require.NoError(t, err)
	for _, batch := range batches {
		require.ErrorIs(t, f.store.AdmitVectorExchange(ctx, *batch.Claim), topic.ErrMaintenancePaused)
		require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *batch.Claim, topic.OrganizationResult{}, "maintenance_paused", time.Now()))
	}
	require.NoError(t, f.admin.Raw("SELECT count(*) FROM topic_maintenance_work").Row().Scan(&count))
	require.Zero(t, count)
}
