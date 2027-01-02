package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"
	"testing/fstest"

	"github.com/pressly/goose/v3"
)

const (
	V3AuditRetentionVersion   int64 = 20261229180059
	V3DeletionVersion         int64 = 20261230121500
	V3LocalHistoryVersion     int64 = 20261231135819
	V3GroupingVersion         int64 = 20270102155427
	V3PersonalVersion         int64 = 20270102191700
	V3CleanupVersion          int64 = 20270102191701
	V3SpaceProofVersion       int64 = 20270102191702
	V3RecallRetirementVersion int64 = 20261229032116
	V3OAuthRetirementVersion  int64 = 20261229031632
	V3IntegrityVersion        int64 = 20261228010000
	V3EntryVersion            int64 = 20261226010001
	V3RetirementVersion       int64 = 20261226010000
	v3Manifest                      = "v3.sha256"
)

//go:embed v2_checkpoint.txt v2_receipts.sql v3_retained.sql v2_private_mappings.sql v3_catalog.sql v3_catalog.sha256 v3_integrity.sha256 v3_oauth_retirement.sha256 v3_audit_retention.sha256 v3_deletion.sha256 v3_local_history.sha256 v3_grouping.sha256 v3_personal.sha256 v3_cleanup.sha256 v3_space_proof.sha256 v3schema/*.sql
var reference embed.FS

// Use numeric manifest versions and fixed descriptions in protected logs.
// An untrusted filesystem path must never become an operator-facing label.
type sourceFailure struct {
	version int64
	reason  string
}

func (e *sourceFailure) Error() string {
	return fmt.Sprintf("v3 manifest: version %d: %s", e.version, e.reason)
}

func (e *sourceFailure) object() string {
	switch e.version {
	case V3RetirementVersion:
		return "v3_retirement"
	case V3OAuthRetirementVersion:
		return "v3_oauth_retirement"
	case V3PersonalVersion:
		return "v3_personal"
	case V3CleanupVersion:
		return "v3_cleanup"
	case V3SpaceProofVersion:
		return "v3_space_proof"
	case V3DeletionVersion:
		return "v3_deletion"
	case V3GroupingVersion:
		return "v3_grouping"
	case V3LocalHistoryVersion:
		return "v3_local_history"
	case V3IntegrityVersion:
		return "v3_integrity"
	case V3RecallRetirementVersion:
		return "v3_recall_retirement"
	case V3EntryVersion:
		return "v3_entry"
	}
	return "v3_migration"
}

// A bundle belongs to one startup. Do not cache live admission decisions
// alongside it, or reuse it for another attempt.
type v3Bundle struct {
	event                                                                                                                            *installation
	entry, retirement, integrity, oauthRetirement, recallRetirement, deletion, localHistory, grouping, personal, cleanup, spaceProof string
	historical                                                                                                                       bool
	privateFingerprint                                                                                                               string
	versions                                                                                                                         []int64
	files                                                                                                                            fstest.MapFS
}

func loadV3(dir string) (*v3Bundle, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return readV3(root.FS())
}

// The entry's immutable checksum binds the ordered reference DDL just as
// it binds the initialization statements. No second discovery hierarchy is
// exposed to Goose. ReadDir returns lexical filename order.
func baselineSQL(init string) (string, error) {
	sections, err := reference.ReadDir("v3schema")
	if err != nil {
		return "", err
	}
	var ddl strings.Builder
	for _, section := range sections {
		ddl.WriteString(referenceText("v3schema/" + section.Name()))
	}
	fingerprint := fmt.Sprintf("-- v3schema SHA256 %x\n", sha256.Sum256([]byte(ddl.String())))
	if strings.Count(init, fingerprint) != 1 {
		return "", errors.New("v3 baseline checksum mismatch")
	}
	return strings.Replace(init, fingerprint, ddl.String(), 1), nil
}

func readV3(root fs.FS) (*v3Bundle, error) {
	return parseBundle(root, nil)
}

func parseBundle(root fs.FS, trustedManifest []byte) (*v3Bundle, error) {
	manifest, err := fs.ReadFile(root, v3Manifest)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(string(manifest), "\n") {
		return nil, errors.New("incomplete v3 manifest line")
	}
	b := &v3Bundle{files: fstest.MapFS{}}
	last := v2Checkpoint
	for _, line := range strings.Split(strings.TrimSuffix(string(manifest), "\n"), "\n") {
		checksum, file, ok := strings.Cut(line, "  ")
		parts := strings.Split(file, "/")
		m := migrationFilenamePattern.FindStringSubmatch(path.Base(file))
		if !ok || len(parts) != 2 || !migrationReleasePattern.MatchString(parts[0]) || m == nil {
			return nil, errors.New("invalid v3 manifest path")
		}
		version, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil || version <= last {
			return nil, fmt.Errorf("v3 manifest: version %s out of order", m[1])
		}
		last = version
		info, err := fs.Lstat(root, file)
		if err != nil || !info.Mode().IsRegular() {
			return nil, &sourceFailure{version, "expected regular file"}
		}
		body, err := fs.ReadFile(root, file)
		if err != nil {
			return nil, &sourceFailure{version, "cannot read migration"}
		}
		if fmt.Sprintf("%x", sha256.Sum256(body)) != checksum {
			return nil, &sourceFailure{version, "migration checksum mismatch"}
		}
		if !migrationUpDirective.Match(body) || !migrationDownDirective.Match(body) {
			return nil, &sourceFailure{version, "invalid Goose directives"}
		}
		switch version {
		case V3RetirementVersion, V3EntryVersion, V3IntegrityVersion, V3OAuthRetirementVersion, V3RecallRetirementVersion, V3DeletionVersion, V3LocalHistoryVersion, V3GroupingVersion, V3PersonalVersion, V3CleanupVersion, V3SpaceProofVersion:
			up, _, ok := strings.Cut(string(body), "-- +goose Down")
			if !ok || !strings.Contains(up, "-- +goose Up") {
				return nil, &sourceFailure{version, "invalid Goose directives"}
			}
			if version == V3RetirementVersion {
				b.retirement = up
				continue
			}
			if version == V3OAuthRetirementVersion {
				b.oauthRetirement = up
				break
			}
			if version == V3GroupingVersion {
				b.grouping = up
				break
			}
			if version == V3LocalHistoryVersion {
				b.localHistory = up
				break
			}
			if version == V3PersonalVersion {
				b.personal = up
				break
			}
			if version == V3CleanupVersion {
				b.cleanup = up
				break
			}
			if version == V3SpaceProofVersion {
				b.spaceProof = up
				break
			}
			if version == V3DeletionVersion {
				b.deletion = up
				break
			}
			if version == V3IntegrityVersion {
				b.integrity = up
				break
			}
			if version == V3RecallRetirementVersion {
				b.recallRetirement = up
				break
			}
			b.entry, err = baselineSQL(up)
			if err != nil {
				return nil, &sourceFailure{version, "v3 baseline checksum mismatch"}
			}
		default:
			if version != V3AuditRetentionVersion && version < V3SpaceProofVersion {
				return nil, errors.New("v3 manifest: reserved checkpoint range")
			}
			b.files[parts[1]] = &fstest.MapFile{Data: body, Mode: 0444}
		}
		b.versions = append(b.versions, version)
	}
	if b.retirement == "" {
		return nil, &sourceFailure{V3RetirementVersion, "missing manifest entry"}
	}
	if b.entry == "" {
		return nil, &sourceFailure{V3EntryVersion, "missing manifest entry"}
	}
	// Only the read-only selected-image verifier may admit earlier, exact
	// manifests. Never allow a missing ordinary step on a serving binary.
	if trustedManifest != nil && !bytes.Equal(manifest, trustedManifest) {
		switch fmt.Sprintf("%x", sha256.Sum256(manifest)) {
		case "ebbea330da9c50908480bde6055ea8b6ed49d538042c0569f5100f73b4518c30", // RC.6–8
			"f5ffb32bd1db71f44ef9220b7c4b49db323f356e323bce8265d1caf4c48855d5", // integrity
			"eee14519b36ee4c625f2adc60598278c5833dc50df855354f2103a248a15856f", // OAuth retirement
			"dc64302e2fc9d81fd0ef08187f838ea6b025ffb3bb12a53d60babee51f169751", // Recall retirement
			"842be8ac0a05b4cefbe7c6210d86b13f8b295bde7f518def4849d4f51bd7789c", // Audit retention
			"9db1036dd8450cd8b78147a575b907827ab52659dc5a72cabb711a944a226a00", // Local deletion
			"578432ab23b796e06ca83612451c40508972f14a54d0b828f3ddee58470bd745", // RC.18
			"5cba859c36fdf66589f3ca59895f2603385b46d3183d1f6091cd4f7cdb96b953": // Evidence groups
			return b, nil
		default:
			return nil, errors.New("selected image manifest differs from the trusted installer")
		}
	}
	if b.integrity == "" {
		return nil, &sourceFailure{V3IntegrityVersion, "missing manifest entry"}
	}
	if b.oauthRetirement == "" {
		return nil, &sourceFailure{V3OAuthRetirementVersion, "missing manifest entry"}
	}
	if b.recallRetirement == "" {
		return nil, &sourceFailure{V3RecallRetirementVersion, "missing manifest entry"}
	}
	if len(b.versions) < 5 || b.versions[4] != V3AuditRetentionVersion {
		return nil, &sourceFailure{V3AuditRetentionVersion, "missing manifest entry"}
	}
	if b.deletion == "" {
		return nil, &sourceFailure{V3DeletionVersion, "missing manifest entry"}
	}
	if b.localHistory == "" {
		return nil, &sourceFailure{V3LocalHistoryVersion, "missing manifest entry"}
	}
	if b.grouping == "" {
		return nil, &sourceFailure{V3GroupingVersion, "missing manifest entry"}
	}
	if b.personal == "" || len(b.versions) < personalStep || b.versions[personalStep-1] != V3PersonalVersion {
		return nil, &sourceFailure{V3PersonalVersion, "missing preparation"}
	}
	if b.cleanup == "" || len(b.versions) < cleanupStep || b.versions[cleanupStep-1] != V3CleanupVersion {
		return nil, &sourceFailure{V3CleanupVersion, "missing completion"}
	}
	if b.spaceProof == "" || len(b.versions) < spaceProofStep || b.versions[spaceProofStep-1] != V3SpaceProofVersion {
		return nil, &sourceFailure{V3SpaceProofVersion, "missing deletion space proof"}
	}
	return b, nil
}

func (b *v3Bundle) provider(db *sql.DB, locker *admissionLock, maintenance bool) (*goose.Provider, error) {
	migration := func(version int64, sqlText string) *goose.Migration {
		return goose.NewGoMigration(version, &goose.GoFunc{RunTx: func(ctx context.Context, tx *sql.Tx) error {
			return b.transition(ctx, tx, version, sqlText)
		}}, &goose.GoFunc{RunTx: func(context.Context, *sql.Tx) error { return errors.New("v3 boundary is irreversible") }})
	}
	items := []*goose.Migration{
		migration(V3EntryVersion, b.entry),
		migration(V3IntegrityVersion, b.integrity),
		migration(V3OAuthRetirementVersion, b.oauthRetirement),
		migration(V3RecallRetirementVersion, b.recallRetirement),
		migration(V3DeletionVersion, b.deletion),
		migration(V3LocalHistoryVersion, b.localHistory),
		migration(V3GroupingVersion, b.grouping),
		migration(V3PersonalVersion, b.personal),
		migration(V3CleanupVersion, b.cleanup),
		migration(V3SpaceProofVersion, b.spaceProof),
	}
	if maintenance {
		items = append(items, migration(V3RetirementVersion, b.retirement))
	}
	return goose.NewProvider(goose.DialectPostgres, db, b.files, goose.WithDisableGlobalRegistry(true), goose.WithGoMigrations(items...), goose.WithSessionLocker(locker))
}
