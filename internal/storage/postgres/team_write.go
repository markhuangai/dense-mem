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

// LockSystemWriteTeams locks teams in order before their dependent rows.
// Retention and logout still need to process inactive parents.
func LockSystemWriteTeams(tx *gorm.DB, teams []string, opts TeamWriteOptions) (pq.StringArray, error) {
	if len(teams) == 0 {
		return nil, nil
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
		locked = append(locked, team)
	}
	return locked, nil
}
