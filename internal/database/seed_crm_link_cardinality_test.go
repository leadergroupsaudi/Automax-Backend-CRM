package database

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	"github.com/automax/backend/internal/models"
)

// A link type named by a single-link field must allow ONE link per record: the
// engine finds a field's link by (link type, record) and takes the oldest, so
// a second row is a link the field owns but cannot see. Nothing pinned this
// before, which is how crm_task_on came to be declared many while
// crm_task.related_record named it.
func TestEveryFieldNamedCRMLinkTypeIsSeededOneToOne(t *testing.T) {
	named := map[string]bool{}
	keys, err := crmFieldNamedLinkTypeKeys()
	if err != nil {
		t.Fatalf("read the link types the fields name: %v", err)
	}
	for _, key := range keys {
		named[key] = true
	}
	if len(named) == 0 {
		t.Fatal("no link field names a link type; this test would pass vacuously")
	}

	seeded := 0
	for _, lt := range crmLinkTypeSpecs(map[string]uuid.UUID{}) {
		switch {
		case named[lt.Key] && lt.Cardinality != models.PlatformCardinalityOne:
			t.Errorf("link type %q is named by a link field but is seeded %q; the field can only own one link", lt.Key, lt.Cardinality)
		case named[lt.Key]:
			seeded++
		case lt.Cardinality != models.PlatformCardinalityMany:
			// Not an error the engine notices, but a relationship no field
			// owns has no reason to be narrowed, and narrowing one would
			// refuse the second child the engine is entitled to write.
			t.Errorf("link type %q is named by no field but is seeded %q, not many", lt.Key, lt.Cardinality)
		}
	}
	if seeded != len(named) {
		t.Errorf("%d link type(s) are named by a field but %d are seeded; a field names a relationship the seed does not create", len(named), seeded)
	}
}

// crmCardinalityTestDB adds the two tables the cardinality repair reads: the
// link rows it counts, and the records it joins to so links belonging to a
// soft-deleted record do not block the repair for ever.
func crmCardinalityTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := platformSeedTestDB(t)
	if err := db.AutoMigrate(&models.PlatformRecord{}, &models.PlatformRecordLink{}); err != nil {
		t.Fatalf("create link tables: %v", err)
	}
	return db
}

// crmCardinalityFixture is a database seeded while crm_task_on was still
// declared many: the link type exists with the old cardinality, beside one
// that no field names and must be left alone.
func crmCardinalityFixture(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, lt := range []models.PlatformLinkType{
		{Key: crmTaskOnLinkKey, Label: "Task on", Cardinality: models.PlatformCardinalityMany},
		{Key: "crm_call_on", Label: "Call on", Cardinality: models.PlatformCardinalityMany},
	} {
		lt.ID = uuid.New()
		lt.SourceTypeIDs = datatypes.JSON("[]")
		lt.TargetTypeIDs = datatypes.JSON("[]")
		if err := db.Create(&lt).Error; err != nil {
			t.Fatalf("create link type %q: %v", lt.Key, err)
		}
	}
}

func crmCardinalityOf(t *testing.T, db *gorm.DB, key string) string {
	t.Helper()
	var lt models.PlatformLinkType
	if err := db.Where("key = ?", key).First(&lt).Error; err != nil {
		t.Fatalf("read link type %q: %v", key, err)
	}
	return lt.Cardinality
}

// crmCrowdedTask writes a task holding TWO links of the same type — the state
// the repair must refuse to narrow, because narrowing it would refuse that
// task its next save. `deleted` puts the task in the trash, where its links
// must stop counting.
func crmCrowdedTask(t *testing.T, db *gorm.DB, deleted bool) uuid.UUID {
	t.Helper()
	taskType, acctType := uuid.New(), uuid.New()
	task := models.PlatformRecord{
		ID: uuid.New(), RecordTypeID: taskType, SubjectAr: "مهمة", Reference: "TSK-TEST",
	}
	if deleted {
		task.DeletedAt = gorm.DeletedAt{Time: time.Now(), Valid: true}
	}
	if err := db.Create(&task).Error; err != nil {
		t.Fatalf("create task record: %v", err)
	}
	for i := 0; i < 2; i++ {
		target := models.PlatformRecord{
			ID: uuid.New(), RecordTypeID: acctType, SubjectAr: "حساب",
			Reference: "ACC-TEST-" + string(rune('A'+i)),
		}
		if err := db.Create(&target).Error; err != nil {
			t.Fatalf("create target record: %v", err)
		}
		link := models.PlatformRecordLink{
			ID: uuid.New(), FromRecordID: task.ID, FromRecordTypeID: taskType,
			ToRecordID: target.ID, ToRecordTypeID: acctType, LinkTypeKey: crmTaskOnLinkKey,
		}
		if err := db.Create(&link).Error; err != nil {
			t.Fatalf("create link: %v", err)
		}
	}
	return task.ID
}

// The repair of a database seeded before the cardinality was right: crm_task_on
// is narrowed, the relationship no field names is left alone, and a second boot
// finds nothing to do.
func TestConvergeNarrowsAFieldNamedLinkTypeAndLeavesTheOthers(t *testing.T) {
	db := crmCardinalityTestDB(t)
	crmCardinalityFixture(t, db)

	narrowed, err := crmConvergeLinkCardinality(db)
	if err != nil {
		t.Fatalf("converge: %v", err)
	}
	if narrowed != 1 {
		t.Fatalf("narrowed %d link type(s), want 1", narrowed)
	}
	if got := crmCardinalityOf(t, db, crmTaskOnLinkKey); got != models.PlatformCardinalityOne {
		t.Errorf("%s is %q, want %q", crmTaskOnLinkKey, got, models.PlatformCardinalityOne)
	}
	// crm_call_on is written by the timeline, not by a field, and must keep
	// its freedom to hold more than one.
	if got := crmCardinalityOf(t, db, "crm_call_on"); got != models.PlatformCardinalityMany {
		t.Errorf("crm_call_on is %q, want it left at %q", got, models.PlatformCardinalityMany)
	}

	narrowed, err = crmConvergeLinkCardinality(db)
	if err != nil {
		t.Fatalf("second converge: %v", err)
	}
	if narrowed != 0 {
		t.Errorf("second converge narrowed %d link type(s), want 0", narrowed)
	}
}

// A blank cardinality is not "one": services.ValidateLink compares against
// "one" exactly and reads everything else as unbounded, so a link type an
// administrator saved without one is as open as a declared many.
func TestConvergeNarrowsABlankCardinality(t *testing.T) {
	db := crmCardinalityTestDB(t)
	lt := models.PlatformLinkType{
		ID: uuid.New(), Key: crmTaskOnLinkKey, Label: "Task on", Cardinality: "",
		SourceTypeIDs: datatypes.JSON("[]"), TargetTypeIDs: datatypes.JSON("[]"),
	}
	if err := db.Create(&lt).Error; err != nil {
		t.Fatalf("create link type: %v", err)
	}

	narrowed, err := crmConvergeLinkCardinality(db)
	if err != nil {
		t.Fatalf("converge: %v", err)
	}
	if narrowed != 1 {
		t.Fatalf("narrowed %d link type(s), want 1", narrowed)
	}
	if got := crmCardinalityOf(t, db, crmTaskOnLinkKey); got != models.PlatformCardinalityOne {
		t.Errorf("cardinality is %q, want %q", got, models.PlatformCardinalityOne)
	}
}

// Narrowing a link type whose data already contradicts it would refuse that
// record its next save, with a message about the record the user picked rather
// than the extra row really blocking it. The repair declines instead.
func TestConvergeRefusesToNarrowWhileARecordHoldsTwoLinks(t *testing.T) {
	db := crmCardinalityTestDB(t)
	crmCardinalityFixture(t, db)
	crmCrowdedTask(t, db, false)

	narrowed, err := crmConvergeLinkCardinality(db)
	if err != nil {
		t.Fatalf("converge: %v", err)
	}
	if narrowed != 0 {
		t.Fatalf("narrowed %d link type(s), want 0 while a record holds two", narrowed)
	}
	if got := crmCardinalityOf(t, db, crmTaskOnLinkKey); got != models.PlatformCardinalityMany {
		t.Errorf("%s is %q, want it left at %q", crmTaskOnLinkKey, got, models.PlatformCardinalityMany)
	}
}

// The same two links, on a record in the trash. Nothing clears a link row when
// its record is soft deleted, so counting those would block the repair for
// ever over a record nobody can see or save.
func TestConvergeIgnoresTheLinksOfASoftDeletedRecord(t *testing.T) {
	db := crmCardinalityTestDB(t)
	crmCardinalityFixture(t, db)
	crmCrowdedTask(t, db, true)

	narrowed, err := crmConvergeLinkCardinality(db)
	if err != nil {
		t.Fatalf("converge: %v", err)
	}
	if narrowed != 1 {
		t.Fatalf("narrowed %d link type(s), want 1", narrowed)
	}
	if got := crmCardinalityOf(t, db, crmTaskOnLinkKey); got != models.PlatformCardinalityOne {
		t.Errorf("%s is %q, want %q", crmTaskOnLinkKey, got, models.PlatformCardinalityOne)
	}
}

// Duplicates under a type that is ALREADY one link per record are not this
// repair's business: the rule they offend was adopted while they existed, and
// nothing here will narrow a type that is already narrowed. Warning about them
// would ask an operator, on every boot, to clear rows to unblock a change that
// has already happened.
func TestConvergeSaysNothingAboutDuplicatesUnderATypeAlreadyNarrowed(t *testing.T) {
	db := crmCardinalityTestDB(t)
	crmCardinalityFixture(t, db)
	crmCrowdedTask(t, db, false)
	if err := db.Model(&models.PlatformLinkType{}).
		Where("key = ?", crmTaskOnLinkKey).
		Update("cardinality", models.PlatformCardinalityOne).Error; err != nil {
		t.Fatalf("narrow the link type by hand: %v", err)
	}

	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(previous) })

	narrowed, err := crmConvergeLinkCardinality(db)
	if err != nil {
		t.Fatalf("converge: %v", err)
	}
	if narrowed != 0 {
		t.Fatalf("narrowed %d link type(s), want 0 — nothing was left to narrow", narrowed)
	}
	if strings.Contains(logged.String(), crmTaskOnLinkKey) {
		t.Errorf("the repair complained about a type it had nothing to do to: %s", logged.String())
	}
}
