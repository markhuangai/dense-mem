//go:build staging_rehearsal

package postgres

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
)

// ValidateSelectedImage checks an older installation without allowing
// the current binary to migrate or serve from an abbreviated manifest.
func ValidateSelectedImage(ctx context.Context, db *sql.DB, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	// The workflow checks out the selected migrations separately from
	// the trusted helper. Never trust a self-consistent replacement pair.
	current, err := os.ReadFile(filepath.Join(MigrationsDir(), v3Manifest))
	if err != nil {
		return err
	}
	b, err := parseBundle(root.FS(), current)
	if err != nil {
		return err
	}
	a, err := b.inspect(ctx, db)
	if err != nil {
		return err
	}
	return b.validate(a)
}
