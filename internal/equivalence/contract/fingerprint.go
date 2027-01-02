package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
)

func SourceKey(source SourceHandle) string { return string(source.Kind) + ":" + source.ID }

func SourceFingerprint(snapshot SourceSnapshot) (string, error) {
	return hashJSON(struct {
		Version string
		Source  SourceSnapshot
	}{fingerprintVersion, snapshot})
}

func CheckSourceDependencies(record Record, snapshots map[string]SourceSnapshot) error {
	return checkSourceDependencies(record, func(handle SourceHandle) (string, error) {
		snapshot, exists := snapshots[SourceKey(handle)]
		return fingerprintSnapshot(handle, snapshot, exists)
	})
}

func checkSourceDependencies(record Record, sourceFingerprint func(SourceHandle) (string, error)) error {
	for _, dependency := range record.Sources {
		fingerprint, err := sourceFingerprint(dependency.SourceHandle)
		if err != nil {
			return err
		}
		if fingerprint != dependency.Fingerprint {
			return ErrSourceStale
		}
	}
	return nil
}

func RequestHash(input Publication, origin, actorID string) (string, error) {
	return hashJSON(struct {
		Origin  string
		ActorID string
		Input   Publication
	}{origin, actorID, input})
}

func RecordFingerprint(record Record, snapshots map[string]SourceSnapshot) (string, error) {
	return recordFingerprint(record, func(handle SourceHandle) (string, error) {
		snapshot, exists := snapshots[SourceKey(handle)]
		return fingerprintSnapshot(handle, snapshot, exists)
	})
}

type RecordFingerprints struct {
	snapshots map[SourceHandle]SourceSnapshot
	sources   map[SourceHandle]string
}

// NewRecordFingerprints reuses hashes only for one fixed source snapshot.
func NewRecordFingerprints(snapshots map[SourceHandle]SourceSnapshot) *RecordFingerprints {
	return &RecordFingerprints{snapshots: snapshots, sources: map[SourceHandle]string{}}
}

func (f *RecordFingerprints) Fingerprint(record Record) (string, error) {
	return recordFingerprint(record, f.sourceFingerprint)
}

func (f *RecordFingerprints) CheckSourceDependencies(record Record) error {
	return checkSourceDependencies(record, f.sourceFingerprint)
}

func (f *RecordFingerprints) sourceFingerprint(handle SourceHandle) (string, error) {
	if fingerprint, exists := f.sources[handle]; exists {
		return fingerprint, nil
	}
	snapshot, exists := f.snapshots[handle]
	fingerprint, err := fingerprintSnapshot(handle, snapshot, exists)
	if err != nil {
		return "", err
	}
	f.sources[handle] = fingerprint
	return fingerprint, nil
}

func fingerprintSnapshot(handle SourceHandle, snapshot SourceSnapshot, exists bool) (string, error) {
	if !exists || !snapshot.Eligible || snapshot.SourceHandle != handle {
		return "", ErrSourceStale
	}
	return SourceFingerprint(snapshot)
}

func recordFingerprint(record Record, sourceFingerprint func(SourceHandle) (string, error)) (string, error) {
	if record.Group == nil {
		return "", ErrInvalid
	}
	if record.Retired {
		record.Fingerprint = ""
		return hashJSON(struct {
			Version string
			Record  Record
		}{fingerprintVersion, record})
	}
	sources := make([]string, 0, len(record.Sources))
	for _, dependency := range record.Sources {
		fingerprint, err := sourceFingerprint(dependency.SourceHandle)
		if err != nil {
			return "", err
		}
		sources = append(sources, SourceKey(dependency.SourceHandle)+":"+fingerprint)
	}
	sort.Strings(sources)
	return groupFingerprint(record, sources)
}

func sortedSources(sources []SourceHandle) []SourceHandle {
	result := append([]SourceHandle(nil), sources...)
	sort.Slice(result, func(i, j int) bool {
		left, right := SourceKey(result[i]), SourceKey(result[j])
		if left != right {
			return left < right
		}
		return result[i].Version < result[j].Version
	})
	return result
}

func hashJSON(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("equivalence fingerprint: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}
