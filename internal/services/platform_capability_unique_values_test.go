package services

import (
	"context"
	"testing"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// platformUniqueReader serves the stored rows unique_values reads: Record (the
// before-image) and RecordsOfTypeID (the rest of the type).
type platformUniqueReader struct {
	PlatformCapabilityReader
	stored map[uuid.UUID]models.PlatformRecord
	ofType map[uuid.UUID][]models.PlatformRecord
}

func (r *platformUniqueReader) Record(_ context.Context, id uuid.UUID) (*models.PlatformRecord, error) {
	if rec, ok := r.stored[id]; ok {
		return &rec, nil
	}
	return nil, nil
}

func (r *platformUniqueReader) RecordsOfTypeID(_ context.Context, id uuid.UUID) ([]models.PlatformRecord, error) {
	return r.ofType[id], nil
}

var platformUniqueSubjectCfg = datatypes.JSON(`{"keys":["subject_ar","subject_en"]}`)

func platformUniqueFixture() (typeID uuid.UUID, existing models.PlatformRecord, read *platformUniqueReader) {
	typeID = uuid.New()
	existing = models.PlatformRecord{ID: uuid.New(), RecordTypeID: typeID, Reference: "EO-DIR-2026-005",
		SubjectAr: "تحديث بروتوكول الزوار", SubjectEn: "Update the visitor protocol"}
	read = &platformUniqueReader{
		stored: map[uuid.UUID]models.PlatformRecord{existing.ID: existing},
		ofType: map[uuid.UUID][]models.PlatformRecord{typeID: {existing}},
	}
	return
}

func TestUniqueValuesRefusesADuplicateSubjectOnCreate(t *testing.T) {
	typeID, _, read := platformUniqueFixture()
	c := NewPlatformUniqueValuesCapability()
	// Different case and spacing is still the same subject.
	rec := &models.PlatformRecord{ID: uuid.New(), RecordTypeID: typeID,
		SubjectAr: "عنوان آخر", SubjectEn: "  update the  Visitor protocol "}
	errs, err := c.Validate(context.Background(), read, rec, platformUniqueSubjectCfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := errs["subject_en"]; !ok {
		t.Fatalf("duplicate English subject accepted: %v", errs)
	}
	if _, ok := errs["subject_ar"]; ok {
		t.Fatalf("distinct Arabic subject refused: %v", errs)
	}
}

func TestUniqueValuesAcceptsADistinctSubjectAndBlanks(t *testing.T) {
	typeID, _, read := platformUniqueFixture()
	read.ofType[typeID] = append(read.ofType[typeID],
		models.PlatformRecord{ID: uuid.New(), RecordTypeID: typeID, SubjectAr: "أ", SubjectEn: ""})
	c := NewPlatformUniqueValuesCapability()
	// Empty English subject on both records is not a duplicate.
	rec := &models.PlatformRecord{ID: uuid.New(), RecordTypeID: typeID, SubjectAr: "ب", SubjectEn: ""}
	errs, err := c.Validate(context.Background(), read, rec, platformUniqueSubjectCfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(errs) != 0 {
		t.Fatalf("distinct record refused: %v", errs)
	}
}

// Two duplicates that predate the capability must still be editable and
// transitionable: an unchanged value is not checked.
func TestUniqueValuesSkipsAnUnchangedValue(t *testing.T) {
	typeID, existing, read := platformUniqueFixture()
	twin := existing
	twin.ID = uuid.New()
	twin.Reference = "EO-DIR-2026-006"
	read.stored[twin.ID] = twin
	read.ofType[typeID] = append(read.ofType[typeID], twin)

	c := NewPlatformUniqueValuesCapability()
	saving := twin // the record as a transition would save it, subject untouched
	errs, err := c.Validate(context.Background(), read, &saving, platformUniqueSubjectCfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(errs) != 0 {
		t.Fatalf("pre-existing duplicate refused on an unchanged save: %v", errs)
	}

	// Editing the subject TO another record's value is refused.
	other := models.PlatformRecord{ID: uuid.New(), RecordTypeID: typeID, SubjectAr: "مختلف", SubjectEn: "Different"}
	read.stored[other.ID] = other
	read.ofType[typeID] = append(read.ofType[typeID], other)
	edit := other
	edit.SubjectEn = "Update the visitor protocol"
	errs, err = c.Validate(context.Background(), read, &edit, platformUniqueSubjectCfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := errs["subject_en"]; !ok {
		t.Fatalf("edit to a duplicate subject accepted: %v", errs)
	}
}

func TestUniqueValuesRefusesABadConfig(t *testing.T) {
	c := NewPlatformUniqueValuesCapability()
	for _, cfg := range []string{``, `{}`, `{"keys":[]}`, `{"keys":[" "]}`, `{"keys":["a","a"]}`, `{"key":["a"]}`} {
		if _, err := c.Validate(context.Background(), &platformUniqueReader{}, &models.PlatformRecord{}, datatypes.JSON(cfg)); err == nil {
			t.Errorf("config %q accepted", cfg)
		}
	}
}
