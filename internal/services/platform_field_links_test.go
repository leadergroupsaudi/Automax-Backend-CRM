package services

import (
	"context"
	"testing"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// Fakes narrow to the three methods platformFieldLinks calls. Embedding the
// interfaces means a method it does not use panics rather than quietly
// returning a zero value, which is what a test of this function wants.
type fieldLinkRecords struct {
	repository.PlatformRecordRepository
	stored map[uuid.UUID]*models.PlatformRecord
	links  map[uuid.UUID][]models.PlatformRecordLink
}

func (f *fieldLinkRecords) LinksFrom(_ context.Context, id uuid.UUID) ([]models.PlatformRecordLink, error) {
	return f.links[id], nil
}

func (f *fieldLinkRecords) GetAnyByID(_ context.Context, id uuid.UUID) (*models.PlatformRecord, error) {
	rec, ok := f.stored[id]
	if !ok {
		return nil, nil
	}
	cp := *rec
	return &cp, nil
}

type fieldLinkTypes struct {
	repository.PlatformRecordTypeRepository
	linkTypes map[string]*models.PlatformLinkType
}

func (f *fieldLinkTypes) GetLinkTypeByKey(_ context.Context, key string) (*models.PlatformLinkType, error) {
	return f.linkTypes[key], nil
}

// fieldLinkFixture builds a source record, two possible targets and one link
// type, with `relink` set or not on the field.
func fieldLinkFixture(relink bool) (*fieldLinkRecords, *fieldLinkTypes, []models.PlatformFieldDef, *models.PlatformRecord, uuid.UUID, uuid.UUID) {
	srcType, tgtType := uuid.New(), uuid.New()
	src := &models.PlatformRecord{ID: uuid.New(), RecordTypeID: srcType}
	a := &models.PlatformRecord{ID: uuid.New(), RecordTypeID: tgtType}
	b := &models.PlatformRecord{ID: uuid.New(), RecordTypeID: tgtType}

	cfg := `{"target_type_key":"target","link_type_key":"the_link"}`
	if relink {
		cfg = `{"target_type_key":"target","link_type_key":"the_link","relink":true}`
	}
	fields := []models.PlatformFieldDef{{
		Key: "account", Kind: models.PlatformKindLink, Config: datatypes.JSON(cfg),
	}}
	records := &fieldLinkRecords{
		stored: map[uuid.UUID]*models.PlatformRecord{src.ID: src, a.ID: a, b.ID: b},
		links:  map[uuid.UUID][]models.PlatformRecordLink{},
	}
	types := &fieldLinkTypes{linkTypes: map[string]*models.PlatformLinkType{
		"the_link": {
			ID: uuid.New(), Key: "the_link",
			SourceTypeIDs: datatypes.JSON(`["` + srcType.String() + `"]`),
			TargetTypeIDs: datatypes.JSON(`["` + tgtType.String() + `"]`),
			// One: a field holds one target, so the engine must count the row
			// it is replacing out before it allows the replacement.
			Cardinality: models.PlatformCardinalityOne,
		},
	}}
	return records, types, fields, src, a.ID, b.ID
}

func setLinkValue(rec *models.PlatformRecord, id string) {
	rec.Values = datatypes.JSON(`{"account":"` + id + `"}`)
}

// A link field that opts in may be re-pointed: the old row is removed and a
// new one created, in one save. Without this a CRM could never move a deal to
// a different account — the engine's default is that a field-backed link is
// fixed once saved, which is right for "the earlier decision this one
// follows" and wrong for every relationship in a CRM.
func TestLinkFieldWithRelinkIsRepointed(t *testing.T) {
	records, types, fields, src, first, second := fieldLinkFixture(true)
	actor := &models.User{ID: uuid.New()}

	setLinkValue(src, first.String())
	create, remove, err := platformFieldLinks(context.Background(), records, types, fields, src, true, actor)
	if err != nil {
		t.Fatalf("first save: %v", err)
	}
	if len(create) != 1 || len(remove) != 0 {
		t.Fatalf("first save: %d to create and %d to remove, want 1 and 0", len(create), len(remove))
	}
	if create[0].ToRecordID != first {
		t.Fatalf("first save links to %s, want %s", create[0].ToRecordID, first)
	}

	// The link now exists, as it would after the create was persisted.
	existing := models.PlatformRecordLink{
		ID: uuid.New(), FromRecordID: src.ID, FromRecordTypeID: src.RecordTypeID,
		ToRecordID: first, LinkTypeKey: "the_link",
	}
	records.links[src.ID] = []models.PlatformRecordLink{existing}

	setLinkValue(src, second.String())
	create, remove, err = platformFieldLinks(context.Background(), records, types, fields, src, false, actor)
	if err != nil {
		t.Fatalf("re-point: %v", err)
	}
	if len(remove) != 1 || remove[0] != existing.ID {
		t.Fatalf("re-point removes %v, want exactly the old link %s", remove, existing.ID)
	}
	if len(create) != 1 || create[0].ToRecordID != second {
		t.Fatalf("re-point creates %d link(s) to %v, want 1 to %s", len(create), create, second)
	}
}

// Clearing a re-pointable field removes its link. A record whose field is
// empty must not keep the link it used to have, or its links contradict its
// values and every relationship read shows a target the form does not.
func TestClearingARelinkFieldRemovesItsLink(t *testing.T) {
	records, types, fields, src, first, _ := fieldLinkFixture(true)
	existing := models.PlatformRecordLink{
		ID: uuid.New(), FromRecordID: src.ID, ToRecordID: first, LinkTypeKey: "the_link",
	}
	records.links[src.ID] = []models.PlatformRecordLink{existing}
	src.Values = datatypes.JSON(`{"account":""}`)

	create, remove, err := platformFieldLinks(context.Background(), records, types, fields, src, false, &models.User{ID: uuid.New()})
	if err != nil {
		t.Fatalf("clear: %v", err)
	}
	if len(create) != 0 {
		t.Errorf("clear created %d link(s), want 0", len(create))
	}
	if len(remove) != 1 || remove[0] != existing.ID {
		t.Errorf("clear removes %v, want the old link %s", remove, existing.ID)
	}
}

// A field that does NOT opt in keeps the engine's original rule. The EO
// pilot's "previous decision or directive" relies on it and says so in its
// own help text, so the CRM's opt-in must not have changed it.
func TestLinkFieldWithoutRelinkIsStillFixed(t *testing.T) {
	records, types, fields, src, first, second := fieldLinkFixture(false)
	records.links[src.ID] = []models.PlatformRecordLink{{
		ID: uuid.New(), FromRecordID: src.ID, ToRecordID: first, LinkTypeKey: "the_link",
	}}
	setLinkValue(src, second.String())

	create, remove, err := platformFieldLinks(context.Background(), records, types, fields, src, false, &models.User{ID: uuid.New()})
	if err == nil {
		t.Fatalf("re-pointing a fixed link was allowed: %d to create, %d to remove", len(create), len(remove))
	}
	if len(remove) != 0 {
		t.Errorf("a refused re-point still asked to remove %v", remove)
	}
}

// Re-pointing an unchanged field is a no-op: the same target must not delete
// and recreate the row, which would churn created_at and the audit it feeds.
func TestRelinkFieldUnchangedDoesNothing(t *testing.T) {
	records, types, fields, src, first, _ := fieldLinkFixture(true)
	records.links[src.ID] = []models.PlatformRecordLink{{
		ID: uuid.New(), FromRecordID: src.ID, ToRecordID: first, LinkTypeKey: "the_link",
	}}
	setLinkValue(src, first.String())

	create, remove, err := platformFieldLinks(context.Background(), records, types, fields, src, false, &models.User{ID: uuid.New()})
	if err != nil {
		t.Fatalf("unchanged save: %v", err)
	}
	if len(create) != 0 || len(remove) != 0 {
		t.Errorf("unchanged save asked for %d create(s) and %d removal(s), want none", len(create), len(remove))
	}
}
