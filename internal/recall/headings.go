package recall

import (
	"context"
	"errors"
	"sync"

	"github.com/markhuangai/dense-mem/internal/domain"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
)

type headingVerifier interface {
	HeadingsCurrent(context.Context, rc.RecallEvidenceInput, search.ActiveSearchContract, []string) (bool, error)
}
type headingRead struct {
	input    rc.RecallEvidenceInput
	contract search.ActiveSearchContract
	branch   domain.MemorySpaceAccess
	versions []string
}
type headingReads struct {
	mu       sync.Mutex
	initial  *headingRead
	verifier headingVerifier
	reads    []headingRead
}
type headingKey struct{}

var errHeadingChanged = errors.New("recall: heading dependencies changed")

func rememberHeadingReads(ctx context.Context, input rc.RecallEvidenceInput, contract *search.ActiveSearchContract, batch *rc.RecallCandidateBatch) {
	h, _ := ctx.Value(headingKey{}).(*headingReads)
	if h == nil || contract == nil || batch == nil {
		return
	}
	var versions []string
	for _, hit := range batch.VectorHits {
		if hit.HeadingVersion != "" {
			versions = append(versions, hit.HeadingVersion)
		}
	}

	branch, _ := recallBranchFromContext(ctx)
	h.mu.Lock()
	defer h.mu.Unlock()
	read := headingRead{input, *contract, branch, versions}
	if t, ok := ctx.Value(hopTraceKey{}).(hopTrace); (!ok || t.lookup == 0) && h.initial == nil {
		h.initial = &read
	}
	if len(versions) > 0 {
		h.reads = append(h.reads, read)
	}
}

func checkHeadingReads(ctx context.Context) error {
	h, _ := ctx.Value(headingKey{}).(*headingReads)
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, read := range h.reads {
		if err := requestctx.RecheckRecallRead(ctx, read.branch); err != nil {
			return err
		}
		ok, err := h.verifier.HeadingsCurrent(ctx, read.input, read.contract, read.versions)
		if err != nil {
			return err
		}
		if !ok {
			return errHeadingChanged
		}
	}
	return nil
}
