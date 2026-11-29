package postgres

import (
	"fmt"

	"github.com/google/uuid"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"gorm.io/gorm"
)

func managementEditContext(tx *gorm.DB, fence scope, draftID string, input topic.SaveDraftInput) (topic.ManagementContext, error) {
	current := topic.ManagementContext{DraftID: draftID, Sources: map[string]topic.SourceSnapshot{}}
	var err error
	current.Revision, err = catalogRevision(tx, fence)
	if err != nil {
		return current, err
	}
	var records []topic.Record
	var changedDefinitions []string
	var handles []topic.SourceHandle
	for index, edit := range input.Edits {
		id := edit.RecordID
		if id == "" {
			id = uuid.NewSHA1(uuid.NameSpaceOID, []byte(draftID+":"+fmt.Sprint(index)+":"+edit.Action)).String()
		}
		record := topic.Record{ID: id}
		switch edit.Action {
		case "define":
			record.Kind, record.Definition = edit.Kind, edit.Definition
			changedDefinitions = append(changedDefinitions, id)
		case "classify":
			record.Override = &topic.Override{Action: topic.SetClassification, DefinitionID: edit.DefinitionID, Members: []topic.SourceHandle{*edit.Source}}
		case "pin_definition":
			record.Override = &topic.Override{Action: topic.PinDefinition, TargetID: edit.DefinitionID}
		case "group_together", "keep_separate":
			record.Override = &topic.Override{Action: topic.OverrideAction(edit.Action), Members: edit.Members}
		}
		records = append(records, record)
		handles = append(handles, topic.RequiredSources(record)...)
	}
	current.Records, err = validationCatalog(tx, fence, records, changedDefinitions)
	if err != nil {
		return current, err
	}
	combined := make(map[string]topic.Record, len(current.Records)+len(records))
	for id, record := range current.Records {
		combined[id] = record
	}
	for index, proposed := range records {
		edit := input.Edits[index]
		if previous, exists := current.Records[proposed.ID]; exists {
			if edit.Action == "define" {
				previous.Kind, previous.Definition = proposed.Kind, proposed.Definition
				proposed = previous
			}
			if edit.Action == "remove_override" {
				proposed = previous
				proposed.Retired = true
			}
		}
		records[index], combined[proposed.ID] = proposed, proposed
	}
	dependencies, err := topic.DependencyRecords(records, combined)
	if err != nil {
		return current, err
	}
	for _, record := range dependencies {
		if record.Retired {
			continue
		}
		handles = append(handles, topic.RequiredSources(record)...)
		for _, source := range record.Sources {
			handles = append(handles, source.SourceHandle)
		}
	}
	if len(handles) > topic.MaxDependencyRecords {
		return current, topic.ErrContextBound
	}
	for _, handle := range handles {
		key := topic.SourceKey(handle)
		if previous, exists := current.Sources[key]; exists {
			if previous.SourceHandle != handle {
				return current, topic.ErrSourceStale
			}
			continue
		}
		source, err := readSource(tx, fence, handle)
		if err != nil {
			return current, err
		}
		current.Sources[key] = source
	}
	return current, nil
}
