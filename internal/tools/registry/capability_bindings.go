package registry

import (
	"github.com/markhuangai/dense-mem/internal/lifecycle"
	"github.com/markhuangai/dense-mem/internal/recall"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	rememberapp "github.com/markhuangai/dense-mem/internal/remember/service"
	traceapp "github.com/markhuangai/dense-mem/internal/trace"
)

type RememberBindings struct {
	Service rememberapp.Service
}

type LifecycleBindings struct {
	Service lifecycle.LifecycleService
}

type RecallBindings struct {
	Inventory recallcontract.InventoryService
	Service   recall.RecallService
}

type TraceBindings struct {
	Service traceapp.Service
}
