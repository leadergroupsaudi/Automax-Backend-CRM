package database

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	"github.com/automax/backend/internal/models"
)

// crmLinkBindingFixture is a database seeded BEFORE link fields carried their
// link type: the crm_task type and its related_record field exist, with the
// empty configuration the old seed wrote. `withLinkType` creates the
// polymorphic relationship crmSeedLinkTypes declares; without it the
// relationship is absent, which is the one case the repair must leave alone.
func crmLinkBindingFixture(t *testing.T, db *gorm.DB, withLinkType bool, config string) uuid.UUID {
	t.Helper()
	rt := models.PlatformRecordType{
		ID: uuid.New(), Key: crmTaskTypeKey, Name: "Task", NameAr: "مهمة",
	}
	if err := db.Create(&rt).Error; err != nil {
		t.Fatalf("create record type: %v", err)
	}
	def := models.PlatformFieldDef{
		ID: uuid.New(), RecordTypeID: rt.ID, Key: "related_record",
		Label: "Related Record", Kind: models.PlatformKindLink,
		Config: datatypes.JSON(config), Provenance: models.PlatformProvenanceUser,
	}
	if err := db.Create(&def).Error; err != nil {
		t.Fatalf("create field def: %v", err)
	}
	if withLinkType {
		lt := models.PlatformLinkType{
			ID: uuid.New(), Key: crmTaskOnLinkKey, Label: "Task on",
			SourceTypeIDs: datatypes.JSON("[]"), TargetTypeIDs: datatypes.JSON("[]"),
			Cardinality: models.PlatformCardinalityMany,
		}
		if err := db.Create(&lt).Error; err != nil {
			t.Fatalf("create link type: %v", err)
		}
	}
	return def.ID
}

// crmStoredConfig is the configuration of one field, as the database holds it.
func crmStoredConfig(t *testing.T, db *gorm.DB, id uuid.UUID) map[string]any {
	t.Helper()
	var def models.PlatformFieldDef
	if err := db.Where("id = ?", id).First(&def).Error; err != nil {
		t.Fatalf("read field def: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(def.Config, &cfg); err != nil {
		t.Fatalf("stored config does not parse (%s): %v", def.Config, err)
	}
	return cfg
}

// A field that names its own link type generates none, so the pass that
// creates link types never reaches it. On a database seeded before the
// binding existed, crm_task.related_record kept an empty configuration: the
// picker worked and the task stored an id, but no link row was ever written,
// so the task never appeared on the timeline of the record it was about.
func TestConvergeBindsAFieldThatNamesItsOwnLinkType(t *testing.T) {
	db := platformSeedTestDB(t)
	id := crmLinkBindingFixture(t, db, true, `{}`)

	_, wired, err := crmConvergeFieldLinkTypes(db)
	if err != nil {
		t.Fatalf("converge: %v", err)
	}
	if wired != 1 {
		t.Fatalf("bound %d link field(s), want 1", wired)
	}
	cfg := crmStoredConfig(t, db, id)
	if cfg["link_type_key"] != crmTaskOnLinkKey {
		t.Errorf("link_type_key is %v, want %q", cfg["link_type_key"], crmTaskOnLinkKey)
	}
	// Without relink the engine fixes the link the first time the task is
	// saved, and the task could never be moved to another record.
	if cfg["relink"] != true {
		t.Errorf("relink is %v, want true", cfg["relink"])
	}

	// Convergent: a second boot finds nothing left to do.
	_, wired, err = crmConvergeFieldLinkTypes(db)
	if err != nil {
		t.Fatalf("second converge: %v", err)
	}
	if wired != 0 {
		t.Errorf("second converge bound %d field(s), want 0", wired)
	}
}

// Binding a field to a relationship that does not exist would be worse than
// leaving it unbound: the engine refuses a field whose link type it cannot
// find, so every save of a task would fail outright.
func TestConvergeLeavesAFieldAloneWhenItsLinkTypeIsMissing(t *testing.T) {
	db := platformSeedTestDB(t)
	id := crmLinkBindingFixture(t, db, false, `{}`)

	_, wired, err := crmConvergeFieldLinkTypes(db)
	if err != nil {
		t.Fatalf("converge: %v", err)
	}
	if wired != 0 {
		t.Fatalf("bound %d link field(s), want 0", wired)
	}
	if cfg := crmStoredConfig(t, db, id); len(cfg) != 0 {
		t.Errorf("configuration is %v, want it untouched", cfg)
	}
}

// A field an administrator pointed at another relationship is theirs, and a
// boot must not quietly point it back.
func TestConvergeKeepsAnAdministratorsLinkTypeChoice(t *testing.T) {
	db := platformSeedTestDB(t)
	id := crmLinkBindingFixture(t, db, true, `{"link_type_key":"their_own_relationship"}`)

	_, wired, err := crmConvergeFieldLinkTypes(db)
	if err != nil {
		t.Fatalf("converge: %v", err)
	}
	if wired != 0 {
		t.Fatalf("bound %d link field(s), want 0", wired)
	}
	cfg := crmStoredConfig(t, db, id)
	if cfg["link_type_key"] != "their_own_relationship" {
		t.Errorf("link_type_key is %v, want the administrator's choice", cfg["link_type_key"])
	}
	if _, ok := cfg["relink"]; ok {
		t.Errorf("configuration gained relink: %v", cfg)
	}
}
