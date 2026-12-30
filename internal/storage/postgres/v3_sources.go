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
	V3DeletionVersion        int64 = 20261229165910
	V3OAuthRetirementVersion int64 = 20261229031632
	V3IntegrityVersion       int64 = 20261228010000
	V3EntryVersion           int64 = 20261226010001
	V3RetirementVersion      int64 = 20261226010000
	v3Manifest                     = "v3.sha256"
)

//go:embed v2_checkpoint.txt v2_receipts.sql v3_retained.sql v2_private_mappings.sql v3_catalog.sql v3_catalog.sha256 v3_integrity.sha256 v3_oauth_retirement.sha256 v3_deletion.sha256 v3schema/*.sql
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
	case V3DeletionVersion:
		return "v3_deletion"
	case V3IntegrityVersion:
		return "v3_integrity"
	case V3EntryVersion:
		return "v3_entry"
	}
	return "v3_migration"
}

// A bundle belongs to one startup. Do not cache live admission decisions
// alongside it, or reuse it for another attempt.
type v3Bundle struct {
	event                                                   *installation
	entry, retirement, integrity, oauthRetirement, deletion string
	historical                                              bool
	privateFingerprint                                      string
	versions                                                []int64
	files                                                   fstest.MapFS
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
		case V3RetirementVersion, V3EntryVersion, V3IntegrityVersion, V3OAuthRetirementVersion, V3DeletionVersion:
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
			if version == V3DeletionVersion {
				b.deletion = up
				break
			}
			if version == V3IntegrityVersion {
				b.integrity = up
				break
			}
			b.entry, err = baselineSQL(up)
			if err != nil {
				return nil, &sourceFailure{version, "v3 baseline checksum mismatch"}
			}
		default:
			if version < V3DeletionVersion {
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
	// Only read-only staging verification of the selected RC.6–8 image
	// may use the original two-file inventory. Its hash pins both paths and bodies.
	if trustedManifest != nil && b.integrity != "" && !bytes.Equal(manifest, trustedManifest) && !(b.deletion == "" && (len(b.versions) == 2 || len(b.versions) == 3) && bytes.HasPrefix(trustedManifest, manifest)) {
		return nil, errors.New("selected image manifest differs from the trusted installer")
	}
	if b.integrity == "" && !(trustedManifest != nil && fmt.Sprintf("%x", sha256.Sum256(manifest)) == "ebbea330da9c50908480bde6055ea8b6ed49d538042c0569f5100f73b4518c30") {
		return nil, &sourceFailure{V3IntegrityVersion, "missing manifest entry"}
	}
	if b.integrity != "" && b.oauthRetirement == "" && (trustedManifest == nil || b.deletion != "") {
		return nil, &sourceFailure{V3OAuthRetirementVersion, "missing manifest entry"}
	}
	if b.deletion == "" && trustedManifest == nil {
		return nil, &sourceFailure{V3DeletionVersion, "missing manifest entry"}
	}
	return b, nil
}

func (b *v3Bundle) provider(db *sql.DB, locker *admissionLock, maintenance bool) (*goose.Provider, error) {
	migration := func(version int64, sqlText string) *goose.Migration {
		return goose.NewGoMigration(version, &goose.GoFunc{RunTx: func(ctx context.Context, tx *sql.Tx) error {
			return b.transition(ctx, tx, version, sqlText)
		}}, &goose.GoFunc{RunTx: func(context.Context, *sql.Tx) error { return errors.New("v3 boundary is irreversible") }})
	}
	items := []*goose.Migration{migration(V3EntryVersion, b.entry), migration(V3IntegrityVersion, b.integrity), migration(V3OAuthRetirementVersion, b.oauthRetirement), migration(V3DeletionVersion, b.deletion)}
	if maintenance {
		items = append(items, migration(V3RetirementVersion, b.retirement))
	}
	return goose.NewProvider(goose.DialectPostgres, db, b.files, goose.WithDisableGlobalRegistry(true), goose.WithGoMigrations(items...), goose.WithSessionLocker(locker))
}
