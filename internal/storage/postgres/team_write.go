package postgres

import (
	"database/sql"
	"errors"
	"slices"

	"github.com/lib/pq"
	"gorm.io/gorm"
)

type TeamWriteOptions struct {
	IncludeInactive bool
	SkipLocked      bool
}

// LockSystemWriteTeams takes the transfer guard's locks before a system
// writer can lock a dependent row. Only mutate rows of the returned teams.
// Retention and logout still need to process inactive parents.
func LockSystemWriteTeams(tx *gorm.DB, teams []string, opts TeamWriteOptions) (pq.StringArray, error) {
	if len(teams) == 0 {
		return nil, nil
	}
	if opts.SkipLocked {
		var ok bool
		if err := tx.Raw("SELECT pg_try_advisory_xact_lock_shared(28130002)").Row().Scan(&ok); err != nil || !ok {
			return nil, err
		}
	} else if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(28130002)").Error; err != nil {
		return nil, err
	}
	if len(teams) > 1 {
		teams = slices.Clone(teams)
		slices.Sort(teams)
		teams = slices.Compact(teams)
	}
	var locked pq.StringArray
	for _, team := range teams {
		active, err := LockTeamInSystemTx(tx, team, opts.SkipLocked)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !active && !opts.IncludeInactive {
			continue
		}
		if err != nil {
			return nil, err
		}
		if opts.SkipLocked {
			var ok bool
			if err := tx.Raw("SELECT pg_try_advisory_xact_lock_shared(hashtextextended(?::text,2813))", team).Row().Scan(&ok); err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		} else if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(hashtextextended(?::text,2813))", team).Error; err != nil {
			return nil, err
		}
		locked = append(locked, team)
	}
	return locked, nil
}
