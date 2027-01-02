package postgres

import (
	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"gorm.io/gorm"
)

func notePublicationRevision(tx *gorm.DB, revision int64) {
	if diagnostic := group.PublicationDiagnosticFromContext(tx.Statement.Context); diagnostic != nil {
		diagnostic.ObservedRevision = &revision
	}
}
