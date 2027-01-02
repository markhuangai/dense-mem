package contract

import (
	"fmt"
	"reflect"
	"strconv"
)

func PreparePublication(current map[string]Record, snapshots map[string]SourceSnapshot, input Publication) ([]Record, error) {
	if err := ValidatePublication(input); err != nil {
		return nil, err
	}
	prepared := make([]Record, 0, len(input.Changes))
	for _, change := range input.Changes {
		previous, exists := current[change.Record.ID]
		if !exists && change.Record.Retired {
			return nil, fmt.Errorf("%w: cannot retire a nonexistent record", ErrInvalid)
		}
		if change.Record.Retired {
			comparison := previous
			comparison.Retired = true
			comparison.Version = change.Record.Version
			comparison.Fingerprint = change.Record.Fingerprint
			if !reflect.DeepEqual(comparison, change.Record) {
				return nil, fmt.Errorf("%w: retirement must retain accepted record contents", ErrInvalid)
			}
		}
		if (exists && previous.Version != change.ExpectedVersion) || (!exists && change.ExpectedVersion != 0) {
			return nil, &PublicationRejection{Cause: fmt.Errorf("%w: record expected version or kind changed", ErrConflict), Reason: "record_version", RecordID: change.Record.ID, Expected: strconv.FormatInt(change.ExpectedVersion, 10), Observed: strconv.FormatInt(previous.Version, 10)}
		}
		if exists && previous.Kind != change.Record.Kind {
			return nil, &PublicationRejection{Cause: fmt.Errorf("%w: record expected version or kind changed", ErrConflict), Reason: "record_kind", RecordID: change.Record.ID, Expected: string(previous.Kind), Observed: string(change.Record.Kind)}
		}
		record := change.Record
		record.Version = change.ExpectedVersion + 1
		if !record.Retired && len(record.Dependencies) != 0 {
			return nil, fmt.Errorf("%w: groups can only depend on Evidence", ErrInvalid)
		}
		if err := validateRecordSources(record, snapshots); err != nil {
			return nil, err
		}

		fingerprint, err := RecordFingerprint(record, snapshots)
		if err != nil {
			return nil, err
		}
		record.Fingerprint = fingerprint
		prepared = append(prepared, record)
	}
	enriched := input
	enriched.Changes = make([]Change, len(prepared))
	for i, record := range prepared {
		enriched.Changes[i] = Change{ExpectedVersion: input.Changes[i].ExpectedVersion, Record: record}
	}
	if err := ValidatePublication(enriched); err != nil {
		return nil, err
	}
	return prepared, nil
}

func RequiredSources(record Record) []SourceHandle {
	if record.Group == nil {
		return nil
	}
	return record.Group.Members
}

func validateRecordSources(record Record, snapshots map[string]SourceSnapshot) error {
	if record.Retired {
		return nil
	}
	if err := CheckSourceDependencies(record, snapshots); err != nil {
		return err
	}
	declared := map[string]SourceHandle{}
	for _, dependency := range record.Sources {
		declared[SourceKey(dependency.SourceHandle)] = dependency.SourceHandle
	}
	for _, source := range RequiredSources(record) {
		if declared[SourceKey(source)] != source {
			return fmt.Errorf("%w: required source dependency missing", ErrInvalid)
		}
	}
	if record.Group != nil {
		if record.Group.AssessmentID != "" {
			return AssessedGroupCompatible(record, snapshots)
		}
		return GroupCompatible(record.Kind, record.Group.Members, snapshots)
	}
	return nil
}

func GroupCompatible(kind Kind, members []SourceHandle, snapshots map[string]SourceSnapshot) error {
	if kind != EvidenceGroup {
		return ErrInvalid
	}
	expectedKind := EvidenceSource
	meaning := ""
	for _, member := range members {
		snapshot := snapshots[SourceKey(member)]
		if member.Kind != expectedKind || !snapshot.Eligible || snapshot.MeaningKey == "" {
			return fmt.Errorf("%w: incompatible group member", ErrInvalid)
		}
		if meaning != "" && meaning != snapshot.MeaningKey {
			return fmt.Errorf("%w: group members have distinct semantic context", ErrInvalid)
		}
		meaning = snapshot.MeaningKey
	}
	return nil
}
