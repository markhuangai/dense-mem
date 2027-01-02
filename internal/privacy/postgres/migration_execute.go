package postgres

import (
	"encoding/json"
	"slices"

	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
)

// Preflight derives the original keys and destinations without writing
// records. The pinned release owns the actual conversion.
type privateMigrationMove struct {
	ID, Team, Table, SourceKey, SourceSpace, DestinationSpace, DestinationKey, Membership string
	SourceGeneration, Generation                                                          int64
	Owners                                                                                []string
	Replacements                                                                          map[string]json.RawMessage
	Copy, Sealed                                                                          bool
}

func (p *privateMigrationPlan) moves() []*privateMigrationMove {
	moves := make([]*privateMigrationMove, 0, len(p.Records))
	byRecord := map[*privateMigrationRecord]map[string]*privateMigrationMove{}
	for _, record := range p.Records {
		members := sortedMigrationKeys(record.Destinations)
		if record.Sealed {
			members = []string{p.Spaces[record.SourceSpace].OwnerMembership}
		}
		primary := record.Membership
		if !slices.Contains(members, primary) {
			primary = members[0]
		}
		byRecord[record] = map[string]*privateMigrationMove{}
		for _, member := range members {
			destination := p.Destinations[member]
			generation := int64(1)
			if space := p.Spaces[destination]; space != nil {
				generation = space.Generation
				if len(space.Writers) > 1 {
					generation++
				}
			}
			if record.Sealed {
				destination = privacy.PrivateMigrationID(record.SourceSpace, "archive")
				generation = record.Generation
			}
			move := &privateMigrationMove{Team: record.Team, Table: record.Table.Name, SourceKey: record.Key, SourceSpace: record.SourceSpace, SourceGeneration: record.Generation,
				DestinationSpace: destination, Generation: generation, Membership: member, Copy: member != primary, Sealed: record.Sealed, Replacements: map[string]json.RawMessage{}}
			move.ID = privacy.PrivateMigrationRecordID(record.SourceSpace, record.Table.Name, record.Key, destination)
			if record.Membership != "" && !(privateMigrationIsSealed(record.Table.Name) && len(p.Spaces[record.SourceSpace].Writers) > 1) {
				move.Owners = []string{record.Membership}
			} else {
				move.Owners = sortedMigrationKeys(p.Spaces[record.SourceSpace].Writers)
			}
			if len(move.Owners) == 0 {
				move.Owners = []string{p.Spaces[record.SourceSpace].OwnerMembership}
			}
			if record.RestoreConflict && !move.Sealed {
				move.Replacements["status"] = json.RawMessage(`"active"`)
				move.Replacements["valid_to"] = record.RestoredValidTo
				move.Replacements["recorded_to"] = json.RawMessage(`null`)
				var version int
				_ = json.Unmarshal(record.Fields["version"], &version)
				move.Replacements["version"], _ = json.Marshal(version + 1)
				move.Replacements["_restore_conflict"] = json.RawMessage(`true`)
			}
			move.Replacements["space_id"], _ = json.Marshal(destination)
			move.Replacements["space_generation"], _ = json.Marshal(generation)
			if record.Table.Name == "audit_log" {
				move.Replacements["memory_space_id"] = move.Replacements["space_id"]
				delete(move.Replacements, "space_id")
				delete(move.Replacements, "space_generation")
			}
			if move.Copy {
				for _, column := range record.Table.Columns {
					if column.Type == "uuid" && column.Name != "team_id" && column.Name != "space_id" && slices.Contains(record.Table.Key, column.Name) {
						move.Replacements[column.Name], _ = json.Marshal(privacy.PrivateMigrationCopyID(destination, migrationString(record.Fields[column.Name])))
					}
				}
			}
			moves = append(moves, move)
			byRecord[record][member] = move
		}
	}
	// Composite primary keys can inherit a remapped parent identity.
	for iteration := 0; iteration < len(p.Tables); iteration++ {
		changed := false
		for record, targets := range byRecord {
			for member, move := range targets {
				if move.Sealed {
					continue
				}
				for _, fk := range record.Table.ForeignKeys {
					for _, parent := range record.References {
						if parent.Table.Name != fk.Parent || migrationFieldKey(record.Fields, fk.Columns) != migrationFieldKey(parent.Fields, fk.ParentColumns) {
							continue
						}
						parentMove := byRecord[parent][member]
						if parentMove == nil {
							continue
						}
						for i, column := range fk.Columns {
							value := parent.Fields[fk.ParentColumns[i]]
							if replaced, ok := parentMove.Replacements[fk.ParentColumns[i]]; ok {
								value = replaced
							}
							if string(move.Replacements[column]) != string(value) {
								move.Replacements[column] = value
								changed = true
							}
						}
					}
				}
			}
		}
		if !changed {
			break
		}
	}
	for record, targets := range byRecord {
		for _, move := range targets {
			fields := map[string]json.RawMessage{}
			for k, v := range record.Fields {
				fields[k] = v
			}
			for k, v := range move.Replacements {
				fields[k] = v
			}
			move.DestinationKey = migrationFieldKey(fields, record.Table.Key)
		}
	}
	return moves
}

func (p *privateMigrationPlan) archiveParentMoves(moves []*privateMigrationMove) []*privateMigrationMove {
	seen := map[string]bool{}
	for _, move := range moves {
		seen[move.ID] = true
	}
	for _, record := range p.Records {
		if !record.Sealed {
			continue
		}
		archive := privacy.PrivateMigrationID(record.SourceSpace, "archive")
		for _, fk := range record.Table.ForeignKeys {
			if !slices.Contains(fk.Columns, "space_id") {
				continue
			}
			for _, parent := range record.References {
				if parent.Table.Name != fk.Parent || parent.Sealed || migrationFieldKey(record.Fields, fk.Columns) != migrationFieldKey(parent.Fields, fk.ParentColumns) {
					continue
				}
				id := privacy.PrivateMigrationRecordID(parent.SourceSpace, parent.Table.Name, parent.Key, archive)
				if seen[id] {
					continue
				}
				seen[id] = true
				replacement := map[string]json.RawMessage{}
				replacement["space_id"], _ = json.Marshal(archive)
				replacement["space_generation"], _ = json.Marshal(record.Generation)
				fields := map[string]json.RawMessage{}
				for key, value := range parent.Fields {
					fields[key] = value
				}
				for key, value := range replacement {
					fields[key] = value
				}
				moves = append(moves, &privateMigrationMove{ID: id, Team: parent.Team, Table: parent.Table.Name, SourceKey: parent.Key, SourceSpace: parent.SourceSpace, SourceGeneration: parent.Generation,
					DestinationSpace: archive, Generation: record.Generation, DestinationKey: migrationFieldKey(fields, parent.Table.Key), Membership: p.Spaces[parent.SourceSpace].OwnerMembership,
					Owners: []string{parent.Membership}, Replacements: replacement, Copy: true, Sealed: true})
			}
		}
	}
	return moves
}
