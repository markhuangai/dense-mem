package postgres

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
)

// The inventory excludes only executor-owned state and destination payloads.
const featureSourceInventory = "all public application tables with primary keys; exclude goose_db_version,data_migration_runs,data_migration_checkpoints,ontology_draft_envelopes,ontology_{topic,membership,equivalence,override}_{revision,draft}_payloads"

func advanceFeatureFingerprint(previous string, body []byte) string {
	hash := sha256.New()
	hash.Write([]byte(previous))
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(body)))
	hash.Write(length[:])
	hash.Write(body)
	return hex.EncodeToString(hash.Sum(nil))
}
