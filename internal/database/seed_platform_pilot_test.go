package database

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	"github.com/automax/backend/internal/database/migrations"
	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/automax/backend/internal/services/platformformula"
)

// platformMatrixInheritedKeys is the client matrix's seventeen inherited keys, in the
// matrix's own spelling, written out here rather than derived from the map
// under test.
var platformMatrixInheritedKeys = []string{
	"reference", "subject_ar", "subject_en", "ticket_type", "parent_ticket", "state",
	"priority", "classification", "source", "owner_department", "assigned_user",
	"due_date", "created_by", "closed_on", "attachments", "change_reason", "delay_reason",
}

// Mutation: rename any engine key in platformMatrixKeys, e.g. "classification" ->
// {"classification", true, false}.
func TestPlatformMatrixKeyTranslatesInheritedKeys(t *testing.T) {
	tests := []struct {
		name        string
		in          string
		wantKey     string
		wantColumn  bool
		wantManaged bool
	}{
		{"classification renamed", "classification", "sensitivity", true, false},
		{"owner_department renamed", "owner_department", "owning_body_id", true, false},
		{"assigned_user renamed", "assigned_user", "assigned_user_id", true, false},
		{"closed_on renamed", "closed_on", "closed_at", true, false},
		{"created_by renamed", "created_by", "created_by_id", true, false},
		{"parent_ticket renamed", "parent_ticket", "parent_record_id", true, false},
		{"ticket_type is a column, no field", "ticket_type", "record_type_id", true, true},
		{"state is a column, no field", "state", "state_id", true, true},
		// A1 marked this engine-managed; A2's fix round corrected it. It is a
		// plain values-bag key, so a pilot type may declare it — which is how
		// Incoming Correspondence gets the matrix's Required: Yes.
		{"attachments live in the bag and may be declared", "attachments", "attachments", false, false},
		{"identical spelling stays", "priority", "priority", true, false},
		{"unknown key passes through to the bag", "meeting_date", "meeting_date", false, false},
		{"a type-specific rename onto a column", "sender_deadline", "due_date", true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			key, isCol, managed := platformMatrixKey(tc.in)
			if key != tc.wantKey {
				t.Errorf("engine key = %q, want %q", key, tc.wantKey)
			}
			if isCol != tc.wantColumn {
				t.Errorf("isColumn = %v, want %v", isCol, tc.wantColumn)
			}
			if managed != tc.wantManaged {
				t.Errorf("isEngineManaged = %v, want %v", managed, tc.wantManaged)
			}
		})
	}
}

// TestPlatformMatrixKeyCoversTheBaseType ties the map to the two things it describes
// instead of to itself: the keys the base type really seeds, and the columns
// models.PlatformRecord really has. Without it the map could be correct about
// nothing. Mutation: change `{"closed_at", true, false}`'s key to "closed_on".
func TestPlatformMatrixKeyCoversTheBaseType(t *testing.T) {
	seeded := map[string]bool{}
	for _, d := range platformBaseFieldDefs(uuid.New()) {
		seeded[d.Key] = true
	}

	columns := map[string]bool{}
	rt := reflect.TypeOf(models.PlatformRecord{})
	for i := 0; i < rt.NumField(); i++ {
		if tag := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]; tag != "" && tag != "-" {
			columns[tag] = true
		}
	}

	got := map[string]bool{}
	for _, mk := range platformMatrixInheritedKeys {
		key, isCol, _ := platformMatrixKey(mk)
		if platformInheritedFieldRemovedByRuling(key) {
			continue // removed by a client ruling (platformRemoveInheritedSource)
		}
		got[key] = true
		if !seeded[key] {
			t.Errorf("matrix key %q maps to %q, which the base type does not seed", mk, key)
		}
		if isCol && !columns[key] {
			t.Errorf("matrix key %q maps to %q, reported as a column, but models.PlatformRecord has no such column", mk, key)
		}
		if !isCol && columns[key] {
			t.Errorf("matrix key %q maps to %q, reported as values-bag, but it is an platform_records column", mk, key)
		}
	}
	if len(got) != len(seeded) {
		t.Errorf("the map reaches %d distinct engine keys, the base type seeds %d", len(got), len(seeded))
	}
	for k := range seeded {
		if !got[k] {
			t.Errorf("base field %q is reached by no matrix key", k)
		}
	}
}

// platformPilotDB is a seed test database with roles, the platform seed applied, and
// the real platform_records partitioned table (the pilot seed asks whether records
// exist). Mutation (for everything below that seeds): none; it is a fixture.
func platformPilotDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := platformSeedTestDB(t)
	platformSeedRoles(t, db)
	// workflows:view is created by Seed's permission block in production; the
	// pilot seed grants it to platform_admin (Task B5).
	platformSeedWorkflowsViewPermission(t, db)
	// The oversight permission is created by Seed's permission block in
	// production (platformModulePermissions); the oversight grant step needs it.
	platformSeedOversightPermission(t, db)
	platformSeedClassificationPermission(t, db)
	if err := migrations.MigratePlatformEngine(db); err != nil {
		t.Fatalf("create platform_records and its siblings: %v", err)
	}
	seedPlatformEngine(db)
	return db
}

type platformSnapshot struct {
	types, fields, links, workflows, states, transitions, requirements, changes, policies, steps, perms, grants int64
}

func platformTake(t *testing.T, db *gorm.DB) platformSnapshot {
	t.Helper()
	return platformSnapshot{
		types:        platformCountRows(t, db, &models.PlatformRecordType{}),
		fields:       platformCountRows(t, db, &models.PlatformFieldDef{}),
		links:        platformCountRows(t, db, &models.PlatformLinkType{}),
		workflows:    platformCountRows(t, db, &models.Workflow{}),
		states:       platformCountRows(t, db, &models.WorkflowState{}),
		transitions:  platformCountRows(t, db, &models.WorkflowTransition{}),
		requirements: platformCountRows(t, db, &models.TransitionRequirement{}),
		changes:      platformCountRows(t, db, &models.TransitionFieldChange{}),
		policies:     platformCountRows(t, db, &models.EscalationPolicy{}),
		steps:        platformCountRows(t, db, &models.EscalationPolicyStep{}),
		perms:        platformCountRows(t, db, &models.Permission{}),
		grants:       platformCountRaw(t, db, "role_permissions"),
	}
}

// platformRootFieldCount is how many field definitions the three root types seed,
// taken from the specs themselves rather than written out as a number: this is
// a test ABOUT THE SMOKE REMOVAL, and it must not fail every time a field is
// added. TestRootTypeFieldsMatchTheMatrix is what holds the count to the
// client's document.
// platformTypesAwaitingPermissions counts the CONCRETE record types that do not yet
// carry spec §7.11's per-type codes. It asks for the `view` code only: the
// three are written together, in one loop, inside one transaction.
func platformTypesAwaitingPermissions(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var types []models.PlatformRecordType
	if err := db.Where("is_abstract = ?", false).Find(&types).Error; err != nil {
		t.Fatalf("read concrete record types: %v", err)
	}
	var pending int64
	for _, ty := range types {
		var n int64
		if err := db.Model(&models.Permission{}).Where("code = ?", "platform:"+ty.Key+":view").Count(&n).Error; err != nil {
			t.Fatalf("count the per-type codes of %q: %v", ty.Key, err)
		}
		if n == 0 {
			pending++
		}
	}
	return pending
}

func platformRootFieldCount(t *testing.T) int64 {
	t.Helper()
	base := platformBaseFieldDefs(uuid.New())
	var n int64
	specs := append(append([]platformPilotTypeSpec{}, platformPilotRootTypes...), platformPilotChildTypes...)
	for _, spec := range specs {
		defs, err := platformPilotFieldDefs(spec, uuid.New(), base)
		if err != nil {
			t.Fatalf("build the fields of %q: %v", spec.key, err)
		}
		n += int64(len(defs))
	}
	return n
}

// platformKeptStamps is after, narrowed to the rows that were already in before. The
// pilot seed ADDS record types, so a whole-table comparison would fail on the
// additions; what these tests are about is that nothing which was already
// there was re-created or edited.
func platformKeptStamps(before, after []platformRowStamp) []platformRowStamp {
	was := make(map[uuid.UUID]bool, len(before))
	for _, s := range before {
		was[s.ID] = true
	}
	out := make([]platformRowStamp, 0, len(before))
	for _, s := range after {
		if was[s.ID] {
			out = append(out, s)
		}
	}
	return out
}

func platformCountRaw(t *testing.T, db *gorm.DB, table string) int64 {
	t.Helper()
	var n int64
	if err := db.Table(table).Count(&n).Error; err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// Mutation: delete the `if err := platformRemoveSmokeConfiguration(tx)` call from
// platformSeedPilotTx (or the policy delete from platformRemoveSmokeConfiguration).
func TestSeedPlatformPilotRemovesTheSmokeConfiguration(t *testing.T) {
	db := platformPilotDB(t)
	before := platformTake(t, db)
	if before.policies != 1 || before.workflows != 2 || before.links != 1 {
		t.Fatalf("fixture does not hold the smoke configuration: %+v", before)
	}

	seedPlatformPilot(db)

	got := platformTake(t, db)
	// Nothing of the smoke configuration survives, and the permission codes
	// are the only ones the smoke types generated (view/create/update x 2).
	// What is left is the abstract base type with its 17 inherited fields,
	// plus the three root types this seed adds and their fields.
	want := platformSnapshot{
		types: 1 + int64(len(platformPilotRootTypes)+len(platformPilotChildTypes)),
		// Task A6 REMOVES a field definition an enabled capability reserves
		// (platformCapabilityReservedFieldRemovals), so the root types end the seed
		// with one fewer than their specs declare.
		// Client rulings add a type's own override and remove a field.
		// 16 inherited: the matrix's 17 less `source` (platformRemoveInheritedSource).
		fields: 16 + platformRootFieldCount(t) - int64(len(platformCapabilityReservedFieldRemovals)) +
			int64(len(platformClientRulingOverrides)-len(platformClientRulingRemovals)),
		// Plan 1's one smoke link type goes; Task A4's eight replace it,
		// counted from the specs for the same reason platformRootFieldCount is:
		// this test is about the smoke REMOVAL and must not fail every time
		// the pilot gains a link type.
		links: int64(len(platformPilotLinkTypes)),
		// The smoke types' six codes and their twelve grants go; Task A6
		// seeds three codes per pilot type and grants each to admin and
		// executive_office. TestEoEveryConcreteTypeHasItsThreePermissions is
		// what holds those rows to spec §7.11; this is the arithmetic that
		// stops the smoke removal hiding behind them.
		grants: before.grants - 12 + 6*int64(len(platformPilotTypeKeys)) + platformB5Grants + platformOversightGrants + platformClassificationGrants,
	}
	want.perms = before.perms - 6 + 3*int64(len(platformPilotTypeKeys))
	// Plan 1's two smoke workflows and its one-step escalation policy go;
	// Task A5's eleven machines and its 3/7/14 ladder replace them, counted
	// from the specs for the same reason.
	wfc := platformPilotWorkflowSpecCounts()
	want.workflows, want.states, want.transitions = wfc.workflows, wfc.states, wfc.transitions
	want.requirements, want.policies, want.steps = wfc.requirements, wfc.policies, wfc.policySteps
	want.changes = wfc.fieldChanges
	if got != want {
		t.Errorf("after the pilot seed: %+v, want %+v", got, want)
	}
	var left int64
	if err := db.Model(&models.PlatformRecordType{}).Where("key IN ?", platformSmokeTypeKeys).Count(&left).Error; err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Errorf("%d smoke types remain", left)
	}
	// The unique-name collision a half-removal leaves: the platform seed's
	// policy name must be free again.
	if err := db.Create(&models.EscalationPolicy{Name: platformSmokePolicyName, IsActive: true}).Error; err != nil {
		t.Errorf("policy name %q is still taken: %v", platformSmokePolicyName, err)
	}
}

// platformInsertRecord writes one record straight into platform_records, bypassing the
// engine: this test is about the seed's reaction to a record, not about how
// records are made.
func platformInsertRecord(t *testing.T, db *gorm.DB, typeID uuid.UUID) {
	t.Helper()
	rec := models.PlatformRecord{
		ID: uuid.New(), RecordTypeID: typeID, Reference: "EO-SMOKE-2026-001-" + uuid.NewString()[:4],
		SubjectAr: "x", Priority: "normal", Sensitivity: "public", Source: "correspondence",
		CreatedByID: uuid.New(),
	}
	if err := db.Create(&rec).Error; err != nil {
		t.Fatalf("insert a record: %v", err)
	}
}

type platformRowStamp struct {
	ID        uuid.UUID
	UpdatedAt time.Time
}

func platformStamps(t *testing.T, db *gorm.DB, table string) []platformRowStamp {
	t.Helper()
	var out []platformRowStamp
	if err := db.Table(table).Select("id, updated_at").Order("id").Scan(&out).Error; err != nil {
		t.Fatalf("stamps of %s: %v", table, err)
	}
	return out
}

// Review Focus 3. Mutation: delete the `if len(holders) > 0 { ... return nil }`
// block's `return nil` in platformRemoveSmokeConfiguration (the seed then removes a
// populated type).
func TestSeedPlatformPilotIsSafeOnADatabaseWithRecords(t *testing.T) {
	cases := []struct {
		name string
		// place creates the record and returns the type that holds it.
		place func(t *testing.T, db *gorm.DB) uuid.UUID
	}{
		{"record on a smoke type", func(t *testing.T, db *gorm.DB) uuid.UUID {
			var ty models.PlatformRecordType
			if err := db.Where("key = ?", platformSmokeChildTypeKey).First(&ty).Error; err != nil {
				t.Fatal(err)
			}
			return ty.ID
		}},
		{"record on a type BENEATH a smoke type", func(t *testing.T, db *gorm.DB) uuid.UUID {
			var parent models.PlatformRecordType
			if err := db.Where("key = ?", platformSmokeParentTypeKey).First(&parent).Error; err != nil {
				t.Fatal(err)
			}
			sub := models.PlatformRecordType{ID: uuid.New(), Key: "platform_sub_of_smoke", Name: "Sub", ParentTypeID: &parent.ID,
				ReferenceMode: models.PlatformReferenceModeOwn, ReferencePrefix: "SUB", ReferencePattern: "SUB-YYYY-NNN", IsActive: true}
			if err := db.Create(&sub).Error; err != nil {
				t.Fatal(err)
			}
			return sub.ID
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := platformPilotDB(t)
			holder := tc.place(t, db)
			platformInsertRecord(t, db, holder)

			// First run: the pilot seed must see the record and keep everything.
			typesBefore := platformStamps(t, db, "platform_record_types")
			wfBefore := platformStamps(t, db, "workflows")
			snapBefore := platformTake(t, db)
			// snapBefore was taken BEFORE this first run. The seed ADDS the
			// eleven pilot types even on a populated database — that is the
			// point of them — but it must leave everything already there
			// alone, and the second run below must not touch any record type.
			want := snapBefore
			want.types += int64(len(platformPilotRootTypes) + len(platformPilotChildTypes))
			want.fields += platformRootFieldCount(t)
			// The smoke link type is KEPT here (its types hold records), and
			// the pilot's own link types are added beside it.
			want.links += int64(len(platformPilotLinkTypes))
			// The smoke WORKFLOWS are kept here too, and Task A5's eleven
			// are added beside them.
			wfc := platformPilotWorkflowSpecCounts()
			want.workflows += wfc.workflows
			want.states += wfc.states
			want.transitions += wfc.transitions
			want.requirements += wfc.requirements
			want.changes += wfc.fieldChanges
			want.policies += wfc.policies
			want.steps += wfc.policySteps
			// TASK A6's per-type codes: three per concrete type that has
			// none yet, each granted to admin and executive_office. The
			// pending count is taken BEFORE the seed and includes the eleven
			// types it is about to create, because in this test the smoke
			// types are KEPT — they hold records — and they already carry
			// theirs, while a type the case above invented does not.
			pending := platformTypesAwaitingPermissions(t, db) + int64(len(platformPilotRootTypes)+len(platformPilotChildTypes))
			want.perms += 3 * pending
			want.grants += 6*pending + platformB5Grants + platformOversightGrants + platformClassificationGrants
			// And A6's removal of a field definition an enabled capability
			// reserves.
			want.fields -= int64(len(platformCapabilityReservedFieldRemovals))
			// And the client rulings' overrides and removals.
			want.fields += int64(len(platformClientRulingOverrides) - len(platformClientRulingRemovals))
			seedPlatformPilot(db)
			if got := platformTake(t, db); got != want {
				t.Errorf("a populated database changed: %+v, want %+v (was %+v)", got, want, snapBefore)
			}
			typesMid := platformKeptStamps(typesBefore, platformStamps(t, db, "platform_record_types"))
			if !reflect.DeepEqual(typesMid, typesBefore) {
				t.Errorf("record types that were already there were re-created or edited:\n got %v\nwant %v", typesMid, typesBefore)
			}
			if !reflect.DeepEqual(platformKeptStamps(wfBefore, platformStamps(t, db, "workflows")), wfBefore) {
				t.Error("workflows were re-created or edited")
			}

			seedPlatformPilot(db)
			if !reflect.DeepEqual(platformKeptStamps(typesBefore, platformStamps(t, db, "platform_record_types")), typesBefore) {
				t.Error("a second run re-created or edited a record type")
			}
			var survivors int64
			if err := db.Model(&models.PlatformRecord{}).Where("record_type_id = ?", holder).Count(&survivors).Error; err != nil {
				t.Fatal(err)
			}
			if survivors != 1 {
				t.Errorf("the record did not survive: %d rows", survivors)
			}
			for _, k := range platformSmokeTypeKeys {
				var n int64
				db.Model(&models.PlatformRecordType{}).Where("key = ?", k).Count(&n)
				if n != 1 {
					t.Errorf("smoke type %q count = %d, want 1 (kept)", k, n)
				}
			}
		})
	}
}

// Mutation: delete the `if marked > 0 { return nil }` guard in
// platformMarkBaseLabelsUnsigned, or make platformRemoveSmokeConfiguration insert instead
// of delete.
func TestSeedPlatformPilotIsIdempotent(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	first := platformTake(t, db)
	seedPlatformPilot(db)
	seedPlatformPilot(db)
	if got := platformTake(t, db); got != first {
		t.Errorf("a later run changed the configuration: %+v, was %+v", got, first)
	}
	if first.types == 0 || first.fields == 0 {
		t.Fatalf("nothing is seeded: %+v", first)
	}
}

// An administrator's approval must not be undone by the next boot, and the
// guard that stops it must be tested where it is the ONLY guard: a smoke type
// holding a record keeps the removal step unapplied, so the fast path stays
// open and the run reaches the in-transaction applied-step check. ALL labels
// are unmarked, the case where a content-based guard would see nothing marked
// and re-mark the lot.
// Mutation: delete the `if n > 0 { continue }` in platformSeedPilotTx.
func TestSeedPlatformPilotDoesNotRemarkApprovedLabels(t *testing.T) {
	db := platformPilotDB(t)
	var child models.PlatformRecordType
	if err := db.Where("key = ?", platformSmokeChildTypeKey).First(&child).Error; err != nil {
		t.Fatal(err)
	}
	platformInsertRecord(t, db, child.ID)
	seedPlatformPilot(db)
	if open, err := platformPilotSeedNeeded(db); err != nil || !open {
		t.Fatalf("fixture error: fast path should be open (needed=%v err=%v)", open, err)
	}
	if err := db.Model(&models.PlatformFieldDef{}).Where("1 = 1").Update("ar_untranslated", false).Error; err != nil {
		t.Fatal(err)
	}
	// A re-run of an applied step would hit the step table's primary key and
	// roll back, which would ALSO leave the labels unmarked; the log is what
	// tells "skipped correctly" from "failed and rolled back".
	var logged strings.Builder
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	seedPlatformPilot(db)
	log.SetOutput(os.Stderr)
	if strings.Contains(logged.String(), "FAILED") {
		t.Errorf("the second run failed instead of skipping the applied step: %s", logged.String())
	}
	var n int64
	db.Model(&models.PlatformFieldDef{}).Where("ar_untranslated = ?", true).Count(&n)
	if n != 0 {
		t.Errorf("a boot re-marked %d labels an administrator had approved", n)
	}
}

// A kept removal is not recorded as applied, so it is retried once the records
// are gone. Mutation: delete `if !done { continue }` in platformSeedPilotTx.
func TestSeedPlatformPilotRetriesAKeptRemovalOnceTheRecordsAreGone(t *testing.T) {
	db := platformPilotDB(t)
	var child models.PlatformRecordType
	if err := db.Where("key = ?", platformSmokeChildTypeKey).First(&child).Error; err != nil {
		t.Fatal(err)
	}
	platformInsertRecord(t, db, child.ID)
	seedPlatformPilot(db)
	if err := db.Exec(`DELETE FROM platform_records`).Error; err != nil {
		t.Fatal(err)
	}
	seedPlatformPilot(db)
	var left int64
	db.Model(&models.PlatformRecordType{}).Where("key IN ?", platformSmokeTypeKeys).Count(&left)
	if left != 0 {
		t.Errorf("%d smoke types remain after the records were removed and the seed re-ran", left)
	}
}

// The regression the applied-step record exists to prevent: a step added after
// the others were applied on a database must still run. The fixture applies
// every existing step first, then appends one.
// Mutation: in platformPilotSeedNeeded return `applied < 2` instead of
// `applied < int64(len(keys))`.
func TestPlatformPilotRunsAStepAddedAfterTheOthersWereApplied(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	if open, err := platformPilotSeedNeeded(db); err != nil || open {
		t.Fatalf("fixture error: everything should be applied (needed=%v err=%v)", open, err)
	}
	saved := platformPilotSteps
	t.Cleanup(func() { platformPilotSteps = saved })
	ran := false
	platformPilotSteps = append(append([]platformPilotStep{}, saved...), platformPilotStep{
		key: "a_later_step",
		run: func(tx *gorm.DB) (bool, error) { ran = true; return true, nil },
	})
	seedPlatformPilot(db)
	if !ran {
		t.Error("a step added after the others were applied never ran")
	}
	ran = false
	seedPlatformPilot(db)
	if ran {
		t.Error("an applied step ran again")
	}
}

// platformCaptureSeed runs seedPlatformPilot with the standard logger redirected and
// returns everything it wrote. The package's tests run sequentially, so
// capturing the global logger is safe — TestEoSeedPlatformPilotLogsTheUnprovidedCapabilityInput
// already does it.
func platformCaptureSeed(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var buf bytes.Buffer
	out, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() { log.SetOutput(out); log.SetFlags(flags) }()
	seedPlatformPilot(db)
	return buf.String()
}

// platformObligationReportLines is one marker per boot-time obligation report that
// fires in the DEFAULT environment, in the order seedPlatformPilot writes them: the
// untranslated labels, the unconfirmed state machines, the capability inputs
// the configuration does not provide, and the relaxed file fields.
//
// IT IS NOT ONE LINE PER CALL. platformReportPilotObligations makes SEVEN calls;
// the three missing here are conditional on a state a clean database is not
// in — platformLogCapabilitiesAnAdministratorHasEdited (a capability column edited
// away from the registry), platformLogTypesWithNoLiveCodes (a deleted permission)
// and platformLogRolesWithNoTypeCodes (a role holding an Platform module permission,
// which platformSeedRoles does not grant) — and each has a test of its own that
// puts the database into that state.
var platformObligationReportLines = []string{
	"field labels await Arabic sign-off",
	"await client sign-off (workflow_states/workflow_transitions.platform_client_unconfirmed)",
	`capability "decisions_base" on "platform_draft_decision_study"`,
	// TASK B2. The default deployment has PLATFORM_DOCUMENTA_ENABLED unset, so
	// this is the disabled wording; the enabled one has a test of its own,
	// because no run in the default environment can reach it.
	"file field(s) are optional while EO Documenta is disabled",
}

// TestSeedPlatformPilotReportsOnEveryBoot is the guard against the obligation
// reports drifting back under a short-circuit return.
//
// They used to sit at the BOTTOM of seedPlatformPilot, below the `!needed` return,
// so they printed only on the boot that applied the seed — on every database
// in the world, the lists the client sign-off round depends on existed only
// in the log of the day the database was created. Each report arrived in a
// different task, and each inherited the same gate without anybody noticing
// it was shared. There were three then and there are seven now; this asserts
// the four that fire in the default environment (platformObligationReportLines),
// and the other three are covered where their state is set up.
//
// IT SEEDS TWICE ON PURPOSE. Every existing test of these lines calls
// seedPlatformPilot once, on a fresh database, where the gate is open and the bug
// is invisible; no such test can catch this, however many of them there are.
// The SECOND call is the whole test.
//
// Mutation that makes it fail: move any report call from
// platformReportPilotObligations back below the `!needed` return in seedPlatformPilot, or
// drop the `defer`.
func TestSeedPlatformPilotReportsOnEveryBoot(t *testing.T) {
	db := platformPilotDB(t)

	first := platformCaptureSeed(t, db)
	for _, want := range platformObligationReportLines {
		if !strings.Contains(first, want) {
			t.Fatalf("fixture error: the boot that APPLIES the seed does not report %q, so a second boot proves nothing.\n--- output ---\n%s", want, first)
		}
	}
	if open, err := platformPilotSeedNeeded(db); err != nil || open {
		t.Fatalf("fixture error: the seed should be fully applied (needed=%v err=%v)", open, err)
	}

	second := platformCaptureSeed(t, db)
	if strings.Contains(second, "Applying the EO pilot configuration") {
		t.Fatalf("fixture error: the second boot applied seed steps, so it is not the boot this test is about.\n--- output ---\n%s", second)
	}
	for _, want := range platformObligationReportLines {
		if !strings.Contains(second, want) {
			t.Errorf("a boot that applied no seed step does not report %q; the client sign-off round can then read that list only from the log of the day the database was created.\n--- output ---\n%s", want, second)
		}
	}
}

// TestEveryConvergentStepIsAskedWhetherItHasWork is the structural half of the
// convergent mechanism: a step marked convergent with no `pending` would panic
// at boot, and a one-shot step carrying a `pending` would have it silently
// ignored.
//
// Mutation: drop `pending` from either convergent entry of platformPilotSteps, or
// add one to a one-shot entry.
func TestEveryConvergentStepIsAskedWhetherItHasWork(t *testing.T) {
	for _, st := range platformPilotSteps {
		switch {
		case st.convergent && st.pending == nil:
			t.Errorf("step %q is convergent and has no pending check; it is gated on nothing and would panic at boot", st.key)
		case !st.convergent && st.pending != nil:
			t.Errorf("step %q is one-shot and carries a pending check, which nothing reads; mark it convergent or remove it", st.key)
		case st.run == nil:
			t.Errorf("step %q has no run function", st.key)
		}
	}
}

// TestPlatformPilotGivesARecordTypeAddedLaterItsPermissionCodes is Important B: the
// class of defect A6 fixed one instance of.
//
// `seed_type_permissions` and `enable_capabilities` exist to cover EVERY
// concrete type, and both had applied rows on every database that had booted
// Task A6. Under a pure one-shot gate, a twelfth record type — added the way
// the mechanism's own instructions say a later change is made, by appending a
// step — would get no permission codes and no capability configuration
// anywhere except on a database created after the change. The engine is not
// the problem: platformSeedTypePermissions is written to be re-runnable and
// incremental, and the gate was the only thing defeating it.
//
// THE NEW TYPE IS CREATED BY A STEP APPENDED AFTER BOTH OF THEM, which is
// where a real one would go, and the codes must still be there when the same
// boot ends — that is what the second convergent pass in platformSeedPilotTx is for.
//
// Mutations that make it fail: take `convergent: true` off the
// seed_type_permissions entry; or delete the second convergent pass at the
// end of platformSeedPilotTx.
func TestPlatformPilotGivesARecordTypeAddedLaterItsPermissionCodes(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	if open, err := platformPilotSeedNeeded(db); err != nil || open {
		t.Fatalf("fixture error: everything should be applied (needed=%v err=%v)", open, err)
	}
	if pending := platformTypesAwaitingPermissions(t, db); pending != 0 {
		t.Fatalf("fixture error: %d types still await their codes before the twelfth is added", pending)
	}

	const newKey = "platform_twelfth_record_type"
	savedSteps := platformPilotSteps
	t.Cleanup(func() { platformPilotSteps = savedSteps })
	platformPilotSteps = append(append([]platformPilotStep{}, savedSteps...), platformPilotStep{
		key: "seed_a_twelfth_record_type",
		run: func(tx *gorm.DB) (bool, error) {
			var base models.PlatformRecordType
			if err := tx.Where("key = ?", platformBaseTypeKey).First(&base).Error; err != nil {
				return false, err
			}
			return true, tx.Create(&models.PlatformRecordType{
				ID: uuid.New(), Key: newKey, Name: "Twelfth", NameAr: "الثاني عشر",
				ParentTypeID: &base.ID, ReferenceMode: models.PlatformReferenceModeOwn,
				ReferencePrefix: "TWF", ReferencePattern: "TWF-YYYY-NNN", IsActive: true,
			}).Error
		},
	})

	seedPlatformPilot(db)

	for _, action := range []string{"view", "create", "update"} {
		code := "platform:" + newKey + ":" + action
		var n int64
		if err := db.Model(&models.Permission{}).Where("code = ?", code).Count(&n).Error; err != nil {
			t.Fatalf("count %q: %v", code, err)
		}
		if n != 1 {
			t.Errorf("the record type added after the steps had run carries %d rows for %q, want 1; a type seeded on a live database gets no permission codes at all", n, code)
		}
	}

	// The type really is there, so the codes above are about a real type and
	// not about three rows nobody can use.
	var ty models.PlatformRecordType
	if err := db.Where("key = ?", newKey).First(&ty).Error; err != nil {
		t.Fatalf("read the added record type: %v", err)
	}
	if pending := platformTypesAwaitingPermissions(t, db); pending != 0 {
		t.Errorf("%d concrete types still await their per-type codes after the seed ran", pending)
	}

	// And it converges: a boot with nothing left to do changes nothing and
	// does not re-enter the transaction.
	out := platformCaptureSeed(t, db)
	if strings.Contains(out, "Applying the EO pilot configuration") {
		t.Errorf("the convergent steps report work to do on a database that already has everything; they would rewrite the configuration on every boot.\n--- output ---\n%s", out)
	}
}

// The descendant-keep branch: a type beneath a smoke type, holding NO records,
// still blocks removal (deleting the parent would orphan it).
// Mutation: delete the `if len(subtree) != len(smokeIDs) { ... }` block.
func TestSeedPlatformPilotKeepsSmokeTypesWithDescendants(t *testing.T) {
	db := platformPilotDB(t)
	var parent models.PlatformRecordType
	if err := db.Where("key = ?", platformSmokeParentTypeKey).First(&parent).Error; err != nil {
		t.Fatal(err)
	}
	sub := models.PlatformRecordType{ID: uuid.New(), Key: "platform_empty_sub", Name: "Sub", ParentTypeID: &parent.ID,
		ReferenceMode: models.PlatformReferenceModeOwn, ReferencePrefix: "SUB", ReferencePattern: "SUB-YYYY-NNN", IsActive: true}
	if err := db.Create(&sub).Error; err != nil {
		t.Fatal(err)
	}
	seedPlatformPilot(db)
	var n int64
	db.Model(&models.PlatformRecordType{}).Where("key IN ?", append(append([]string{}, platformSmokeTypeKeys...), "platform_empty_sub")).Count(&n)
	if n != 3 {
		t.Errorf("%d of the 3 types remain, want all 3", n)
	}
}

// Atomicity: the failure is real, not injected. With the escalation step table
// gone the policy step of the removal fails AFTER the smoke types' workflows
// and bindings were already deleted in the same transaction; none of it may
// stick. Mutation: replace db.Transaction(platformSeedPilotTx) in seedPlatformPilot with
// platformSeedPilotTx(db).
func TestSeedPlatformPilotIsAtomic(t *testing.T) {
	db := platformPilotDB(t)
	before := platformTake(t, db)
	if err := db.Exec(`DROP TABLE escalation_policy_steps`).Error; err != nil {
		t.Fatal(err)
	}
	seedPlatformPilot(db)
	var types, workflows int64
	db.Model(&models.PlatformRecordType{}).Count(&types)
	db.Model(&models.Workflow{}).Count(&workflows)
	if types != before.types || workflows != before.workflows {
		t.Errorf("a failed pilot seed left a partial result: %d types (was %d), %d workflows (was %d)",
			types, before.types, workflows, before.workflows)
	}
}

// Mutation: remove `d.ArUntranslated = true` from platformUntranslatedLabel, or set
// `ArUntranslated: true` to false in platformBaseFieldDefs.
func TestUntranslatedLabelsAreQueryable(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	set, err := platformUntranslatedFields(db)
	if err != nil {
		t.Fatal(err)
	}
	total := platformCountRows(t, db, &models.PlatformFieldDef{})
	if len(set) == 0 {
		t.Fatal("the untranslated set is empty")
	}
	if int64(len(set)) != total {
		t.Errorf("%d of %d seeded field labels are marked untranslated, want all", len(set), total)
	}

	// Round trip, through the production repository's own read and write: an
	// administrator edits an UNRELATED attribute of one field the way the
	// designer does (load, change, save the whole struct).
	repo := repository.NewPlatformRecordTypeRepository(db)
	var def models.PlatformFieldDef
	if err := db.Where("key = ?", "priority").First(&def).Error; err != nil {
		t.Fatal(err)
	}
	stored, err := repo.GetFieldDef(t.Context(), def.ID)
	if err != nil || stored == nil {
		t.Fatalf("read field def: %v", err)
	}
	stored.HelpText = "Where the directive came from"
	stored.HelpTextAr = "مصدر التوجيه"
	stored.SortOrder = 99
	if err := repo.UpdateFieldDef(t.Context(), stored); err != nil {
		t.Fatal(err)
	}
	after, err := platformUntranslatedFields(db)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(set) {
		t.Errorf("an edit to an unrelated attribute changed the untranslated set from %d to %d", len(set), len(after))
	}
}

// Mutation: delete `d.LabelAr = english`.
func TestPlatformUntranslatedLabelHelper(t *testing.T) {
	d := platformUntranslatedLabel(models.PlatformFieldDef{Key: "k"}, "Meeting date")
	if d.Label != "Meeting date" || d.LabelAr != "Meeting date" {
		t.Errorf("labels = %q / %q, want the English text in both", d.Label, d.LabelAr)
	}
	if !d.ArUntranslated {
		t.Error("the field is not marked untranslated")
	}
	if d.Key != "k" {
		t.Errorf("the helper changed the key to %q", d.Key)
	}
}

// Mutation: change `if !enabled` to `if enabled` in seedPlatformPilotWhenEnabled.
func TestSeedPlatformPilotRunsOnlyWhenEnabled(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		db := platformPilotDB(t)
		seedPlatformPilotWhenEnabled(db, enabled)
		var smoke int64
		db.Model(&models.PlatformRecordType{}).Where("key IN ?", platformSmokeTypeKeys).Count(&smoke)
		if enabled && smoke != 0 {
			t.Errorf("enabled: %d smoke types remain", smoke)
		}
		if !enabled && smoke != 2 {
			t.Errorf("disabled: the gate let the seed run (%d smoke types, want 2)", smoke)
		}
	}
}

// TestSeedCallsThePlatformPilotSeedAfterThePlatformSeed is the wiring proof: a
// seed function that nothing calls passes every test above. It reads the AST
// of Seed in postgres.go, so it needs no database. Mutation: delete the
// `seedPlatformPilotWhenEnabled(db, cfg.PlatformEngine.Enabled)` line from postgres.go
// (or move it above seedPlatformEngineWhenEnabled).
func TestSeedCallsThePlatformPilotSeedAfterThePlatformSeed(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "postgres.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var seed *ast.FuncDecl
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == "Seed" && fd.Recv == nil {
			seed = fd
		}
	}
	if seed == nil {
		t.Fatal("no func Seed in postgres.go")
	}
	pos := map[string]token.Pos{}
	var args []string
	var gateIdent string
	ast.Inspect(seed.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		id, ok := call.Fun.(*ast.Ident)
		if !ok {
			return true
		}
		switch id.Name {
		case "seedPlatformEngineWhenEnabled", "seedPlatformPilotWhenEnabled":
			pos[id.Name] = call.Pos()
			if id.Name == "seedPlatformPilotWhenEnabled" {
				for _, a := range call.Args {
					switch e := a.(type) {
					case *ast.SelectorExpr:
						args = append(args, e.Sel.Name)
					case *ast.Ident:
						gateIdent = e.Name
					}
				}
			}
		}
		return true
	})
	// The gate may be a local that combines conditions. Resolve it to the
	// selectors it is assigned from, so this still checks what it is for.
	if gateIdent != "" {
		ast.Inspect(seed.Body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok || len(as.Lhs) != 1 {
				return true
			}
			if id, ok := as.Lhs[0].(*ast.Ident); !ok || id.Name != gateIdent {
				return true
			}
			ast.Inspect(as.Rhs[0], func(m ast.Node) bool {
				if sel, ok := m.(*ast.SelectorExpr); ok {
					args = append(args, sel.Sel.Name)
				}
				return true
			})
			return false
		})
	}
	pilot, ok := pos["seedPlatformPilotWhenEnabled"]
	if !ok {
		t.Fatal("Seed does not call seedPlatformPilotWhenEnabled; the pilot seed is wired to nothing")
	}
	platform, ok := pos["seedPlatformEngineWhenEnabled"]
	if !ok {
		t.Fatal("Seed does not call seedPlatformEngineWhenEnabled")
	}
	if pilot < platform {
		t.Error("Seed calls the pilot seed BEFORE the platform seed; it removes what the platform seed writes")
	}
	// The pilot must be gated on the engine being on AND the deployment not
	// being a CRM: its Executive Office types would otherwise land in a
	// salesperson's register list. Both flags read `.Enabled`, so the gate is
	// recognised by there being two of them rather than one.
	// Walking the gate expression yields each selector and its qualifier, so
	// cfg.PlatformEngine.Enabled && !cfg.CRM.Enabled gives
	// [CRM Enabled Enabled PlatformEngine].
	seen := map[string]bool{}
	for _, a := range args {
		seen[a] = true
	}
	if !seen["PlatformEngine"] {
		t.Errorf("the pilot seed is not gated on cfg.PlatformEngine: selector args %v", args)
	}
	// AND not a CRM: the Executive Office's Directive, Assignment and Decision
	// Record types would otherwise land in a salesperson's register list.
	if !seen["CRM"] {
		t.Errorf("the pilot seed does not exclude a CRM deployment: selector args %v", args)
	}
	if gateIdent == "" {
		t.Error("the pilot seed's gate is a bare selector; it must also exclude a CRM deployment")
	}
}

// A fresh database is marked at creation, before the pilot seed ever runs; the
// pilot seed's backfill is for databases that predate the column.
// Mutation: change `ArUntranslated: true,` to false in platformBaseFieldDefs.
func TestBaseFieldsAreCreatedMarkedUntranslated(t *testing.T) {
	db := platformSeedTestDB(t)
	platformSeedRoles(t, db)
	seedPlatformEngine(db)
	set, err := platformUntranslatedFields(db)
	if err != nil {
		t.Fatal(err)
	}
	if len(set) != 16 {
		t.Errorf("%d base labels marked straight after the platform seed, want 16", len(set))
	}
}

// ── Task A2: the three root types ───────────────────────────────────────────

// ── reading the client's field matrix ───────────────────────────────────────

// platformFieldMatrixPath is the client's own document, relative to this package.
// The tests below READ it rather than restating it: a hand transcription is
// checked once, by the person who wrote it, and every value it gets wrong is
// a value no test constrains. This file is the authority for which fields each
// type has and when each is required.
const platformFieldMatrixPath = "../../docs/superpowers/specs/eo-field-matrix.md"

// platformMatrixRow is one row of one of the matrix's field tables.
type platformMatrixRow struct {
	// Key is the matrix's spelling; run it through platformMatrixKey for the
	// engine's.
	Key string
	// Kind is the "Field type" cell verbatim: Text, Long text, Dropdown,
	// Date, and — for the one row spec §7.3 drops from the catalogue —
	// "Table (stage, weeks, body, output)", whose parenthesis is the only
	// description the client's document gives of the stage child type.
	Kind string
	// Required is the Required cell verbatim: Yes, No, Conditional, Auto,
	// Derived or "Yes at closure" (the matrix's own five-valued column, plus
	// No).
	Required string
	// Why is the last cell verbatim: the CFF step number and the client's own
	// sentence about the field. Task A5 reads it, because the step numbers
	// are what order the derived state machines and because a "Yes" row whose
	// Why cell names CLOSING is how platformClosureArtefacts is justified against
	// the document rather than against a reading of it.
	Why string
}

// platformMatrixSections names the heading each record type's table sits under.
//
// platform_execution_plan_stage is DELIBERATELY ABSENT and must stay absent: the
// client's document has no section for it, because it is a consequence of
// spec §7.3 dropping the `table` kind rather than a client requirement. A
// missing map entry yields "", and no section of the matrix is named "", so
// the helpers below see the inherited table alone for that type — which is
// the truth: its seventeen inherited fields ARE described by the client's
// document and its own four are not. What guards the four instead is
// platformStageMatrixFields, the roll-up test that reads `weeks` by name, and
// the shape rules every seeded field passes.
var platformMatrixSections = map[string]string{
	platformDirectiveTypeKey:     "Directive",
	platformDraftStudyTypeKey:    "Draft Decision Study",
	platformIncomingTypeKey:      "Incoming Correspondence",
	platformExecutionPlanTypeKey: "Execution Plan",
	platformAssignmentTypeKey:    "Assignment",
	platformObjectionTypeKey:     "Objection",
	platformDecisionTypeKey:      "Decision Record",
	platformReferralTypeKey:      "Referral",
	platformOutgoingTypeKey:      "Outgoing Reply",
	platformTaskTypeKey:          "Task",
}

// platformMatrixInheritedSection is the "All types" table every type inherits.
const platformMatrixInheritedSection = "All types (inherited)"

// platformMatrixRowCounts is how many field rows each section must yield. It is the
// guard on the PARSER: without it a parser that stopped matching — a changed
// table format, a renamed heading — would yield nothing, and every test built
// on it would pass vacuously, which is this programme's signature defect
// wearing a different hat.
var platformMatrixRowCounts = map[string]int{
	platformMatrixInheritedSection: 17,
	"Directive":                    13,
	"Draft Decision Study":         21,
	"Incoming Correspondence":      16,
	"Execution Plan":               8,
	"Assignment":                   10,
	"Objection":                    6,
	"Decision Record":              8,
	"Referral":                     9,
	"Outgoing Reply":               8,
	"Task":                         10,
}

// platformMatrixRowPattern pulls the backticked keys out of a table cell.
var platformMatrixRowPattern = regexp.MustCompile("`([^`]+)`")

// platformReadFieldMatrix parses the client's field matrix into section -> rows.
//
// A field table row is a pipe row of at least six cells whose SECOND cell
// carries a backticked key, which excludes the header, the separator and the
// Contents table. A cell naming several keys ("`created_by`, `created_at`")
// yields the first: it is the one the engine stores a definition for, and the
// base type's own comment says why.
func platformReadFieldMatrix(t *testing.T) map[string][]platformMatrixRow {
	t.Helper()
	raw, err := os.ReadFile(platformFieldMatrixPath)
	if err != nil {
		t.Fatalf("read the client field matrix: %v", err)
	}
	out := map[string][]platformMatrixRow{}
	section := ""
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		if h := strings.TrimLeft(line, "#"); len(line)-len(h) >= 2 && len(line)-len(h) <= 3 {
			section = strings.TrimSpace(h)
			continue
		}
		if section == "" || !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		if len(cells) < 6 {
			continue
		}
		keys := platformMatrixRowPattern.FindStringSubmatch(strings.TrimSpace(cells[1]))
		if keys == nil {
			continue
		}
		out[section] = append(out[section], platformMatrixRow{
			Key:      keys[1],
			Kind:     strings.TrimSpace(cells[2]),
			Required: strings.TrimSpace(cells[3]),
			Why:      strings.TrimSpace(cells[5]),
		})
	}
	for section, want := range platformMatrixRowCounts {
		if got := len(out[section]); got != want {
			t.Fatalf("parsed %d field rows under %q, want %d: the matrix's table format or heading has changed and every test reading it is now proving nothing",
				got, section, want)
		}
	}
	return out
}

// platformMatrixConditionalFields is every Conditional cell the matrix has for
// every pilot type, in the matrix's own spelling, READ FROM THE MATRIX. The
// inherited table's cells count for every type unless the type's own table
// overrides the key. platform_execution_plan_stage has no section of its own, so it
// contributes the inherited five and nothing else.
func platformMatrixConditionalFields(t *testing.T) map[string][]string {
	t.Helper()
	m := platformReadFieldMatrix(t)
	out := map[string][]string{}
	for _, typeKey := range platformPilotTypeKeys {
		section := platformMatrixSections[typeKey]
		// Deliberately NOT platformMatrixExpectations: that resolves one engine
		// field from two matrix names, and the question here is which CELLS
		// the matrix marks Conditional. The inherited table marks `due_date`
		// Conditional on every type, including Incoming Correspondence, whose
		// own table names the same engine field `sender_deadline` and marks
		// it Yes. Both statements deserve a recorded decision; resolving them
		// first would hide the inherited one.
		for _, rows := range [][]platformMatrixRow{m[platformMatrixInheritedSection], m[section]} {
			for _, r := range rows {
				if _, _, managed := platformMatrixKey(r.Key); managed {
					continue
				}
				if r.Required == "Conditional" {
					out[typeKey] = append(out[typeKey], r.Key)
				}
			}
		}
		sort.Strings(out[typeKey])
	}
	return out
}

// platformMatrixExpectations is what the matrix says about one type, keyed by ENGINE
// key: the inherited table, then the type's own table laid over it. Both are
// needed, and the override must happen on the engine key rather than the
// matrix key — Incoming Correspondence's `sender_deadline` and the inherited
// `due_date` are two matrix names for one engine field, and the type's own
// row is the one that governs.
//
// Engine-managed keys are left out. The matrix marks `ticket_type` Yes and
// `state` Auto, but the client chooses them on the create REQUEST rather than
// as values, so the engine seeds them `auto`/`never` and no type may say
// otherwise (seed_platform_engine.go, platformBaseFieldDefs' PROVENANCE note).
func platformMatrixExpectations(t *testing.T, m map[string][]platformMatrixRow, typeKey string) map[string]platformMatrixRow {
	t.Helper()
	out := map[string]platformMatrixRow{}
	add := func(rows []platformMatrixRow) {
		for _, r := range rows {
			key, _, managed := platformMatrixKey(r.Key)
			if managed || platformInheritedFieldRemovedByRuling(key) {
				continue
			}
			out[key] = r
		}
	}
	add(m[platformMatrixInheritedSection])
	add(m[platformMatrixSections[typeKey]])
	return out
}

// platformRootType reads one seeded record type. Fixture; no mutation of its own.
func platformRootType(t *testing.T, db *gorm.DB, key string) models.PlatformRecordType {
	t.Helper()
	var ty models.PlatformRecordType
	if err := db.Where("key = ?", key).Limit(1).Find(&ty).Error; err != nil {
		t.Fatalf("read record type %q: %v", key, err)
	}
	if ty.ID == uuid.Nil {
		t.Fatalf("record type %q was not seeded", key)
	}
	return ty
}

// platformOwnFieldDefs are the definitions a type declares itself, sorted.
func platformOwnFieldDefs(t *testing.T, db *gorm.DB, typeKey string) []models.PlatformFieldDef {
	t.Helper()
	ty := platformRootType(t, db, typeKey)
	var defs []models.PlatformFieldDef
	if err := db.Where("record_type_id = ?", ty.ID).Order("sort_order, key").Find(&defs).Error; err != nil {
		t.Fatalf("read field defs of %q: %v", typeKey, err)
	}
	return defs
}

// platformEffectiveField is the definition that governs a key on a type: the type's
// own redefinition if it has one, else the base type's.
func platformEffectiveField(t *testing.T, db *gorm.DB, typeKey, matrixKey string) models.PlatformFieldDef {
	t.Helper()
	engineKey, _, _ := platformMatrixKey(matrixKey)
	for _, owner := range []string{typeKey, platformBaseTypeKey} {
		ty := platformRootType(t, db, owner)
		var def models.PlatformFieldDef
		if err := db.Where("record_type_id = ? AND key = ?", ty.ID, engineKey).Limit(1).Find(&def).Error; err != nil {
			t.Fatalf("read field %q on %q: %v", engineKey, owner, err)
		}
		if def.ID != uuid.Nil {
			return def
		}
	}
	t.Fatalf("no effective field %q (matrix %q) on record type %q", engineKey, matrixKey, typeKey)
	return models.PlatformFieldDef{}
}

// Addendum 1: a duplicate key makes len(platformPilotSteps) exceed the number of
// applied rows that can ever exist, so the fast path stays open forever with
// no log and no error. Mutation: append a second {"seed_root_types", ...} to
// platformPilotSteps.
func TestPlatformPilotStepKeysAreUnique(t *testing.T) {
	seen := map[string]int{}
	for i, st := range platformPilotSteps {
		if st.key == "" {
			t.Errorf("step %d has an empty key", i)
		}
		if first, dup := seen[st.key]; dup {
			t.Errorf("step %d repeats the key %q already used by step %d; the applied-row fast path can never close", i, st.key, first)
			continue
		}
		seen[st.key] = i
	}
	if len(seen) != len(platformPilotSteps) {
		t.Errorf("%d distinct step keys for %d steps", len(seen), len(platformPilotSteps))
	}
}

// Mutation: change platformDirectiveTypeSpec's prefix to "EO-DIRECTIVE", its pattern
// to "EO-DIR-YYYY-NNNN", or its mode to models.PlatformReferenceModeParent.
func TestSeedsTheThreeRootTypes(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	base := platformRootType(t, db, platformBaseTypeKey)
	tests := []struct {
		name, key, prefix, pattern string
	}{
		{"Directive", platformDirectiveTypeKey, "EO-DIR", "EO-DIR-YYYY-NNN"},
		{"Draft Decision Study", platformDraftStudyTypeKey, "DRF", "DRF-YYYY-NNN"},
		{"Incoming Correspondence", platformIncomingTypeKey, "IN", "IN-YYYY-NNNN"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ty := platformRootType(t, db, tc.key)
			if ty.ReferencePrefix != tc.prefix {
				t.Errorf("reference prefix = %q, want %q", ty.ReferencePrefix, tc.prefix)
			}
			if ty.ReferencePattern != tc.pattern {
				t.Errorf("reference pattern = %q, want %q", ty.ReferencePattern, tc.pattern)
			}
			if ty.ReferenceMode != models.PlatformReferenceModeOwn {
				t.Errorf("reference mode = %q, want %q", ty.ReferenceMode, models.PlatformReferenceModeOwn)
			}
			if ty.IsAbstract {
				t.Error("the type is abstract; a root type holds records")
			}
			if !ty.IsActive {
				t.Error("the type is inactive")
			}
			if ty.ParentTypeID == nil || *ty.ParentTypeID != base.ID {
				t.Errorf("parent type = %v, want the base type %v", ty.ParentTypeID, base.ID)
			}
			if ty.PartitionPending {
				t.Error("partition_pending is true although the seed creates this type's partition")
			}
			// TASK A5 NOW BINDS ONE, and the designer's copy of the
			// binding must agree with the one the engine reads
			// (workflows.record_type_id). The earlier reading of this
			// assertion was "want none until Task A5 binds one".
			if ty.WorkflowID == nil {
				t.Errorf("no workflow is bound, so services.ResolveWorkflowForType errors on every create of this type")
			}
		})
	}
}

// Mutation: delete the completion_rate entry from platformDirectiveTypeSpec, or set
// its provenance to models.PlatformProvenanceUser.
func TestRootTypeFieldsMatchTheMatrix(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	matrix := platformReadFieldMatrix(t)

	for _, typeKey := range []string{platformDirectiveTypeKey, platformDraftStudyTypeKey, platformIncomingTypeKey} {
		t.Run(typeKey, func(t *testing.T) {
			// What the seed MUST declare: every key of THIS TYPE'S OWN table
			// in the matrix that is neither an platform_records column nor
			// engine-managed, under the ENGINE spelling.
			want := map[string]bool{}
			for _, r := range matrix[platformMatrixSections[typeKey]] {
				// Recorded as deliberately unseeded, with what carries the
				// matrix's requirement instead. The child-type twin of this
				// test has consulted the registry since Task A3; the root
				// types needed it from Task A6, which removes
				// `related_refs` from the Draft Decision Study because the
				// decisions_base capability writes and RESERVES that key.
				// The registry's own subtest in TestEoChildTypeFieldsMatchTheMatrix
				// checks every entry against the database, so this is a
				// recorded exemption and not a way round the matrix.
				if platformMatrixFieldIsNotSeeded(typeKey, r.Key) {
					continue
				}
				key, isColumn, managed := platformMatrixKey(r.Key)
				if isColumn || managed {
					continue
				}
				want[key] = true
			}
			got := map[string]bool{}
			for _, d := range platformOwnFieldDefs(t, db, typeKey) {
				got[d.Key] = true
			}
			for k := range want {
				if !got[k] {
					t.Errorf("field %q is in the matrix but not seeded", k)
				}
			}
			for k := range got {
				if _, ruled := platformClientRuling(typeKey, k); ruled {
					continue // a client ruling's override, pinned below
				}
				if !want[k] {
					// A narrowing of an inherited column key is legitimate and
					// is pinned by its own test; everything else is a surprise.
					if _, isColumn, _ := platformMatrixKey(k); isColumn {
						continue
					}
					t.Errorf("field %q is seeded but is not in the matrix for this type", k)
				}
			}
		})
	}

	// The Directive's own tail is the matrix's thirteen rows less the one a
	// client ruling removed (responsible_officer), plus the one inherited key
	// it narrows and the one inherited key a client ruling overrides.
	t.Run("Directive declares 12 own fields, one narrowing and one ruled override", func(t *testing.T) {
		defs := platformOwnFieldDefs(t, db, platformDirectiveTypeKey)
		own, narrowed, ruled := 0, 0, 0
		for _, d := range defs {
			if _, ok := platformClientRuling(platformDirectiveTypeKey, d.Key); ok {
				ruled++
				continue
			}
			if _, isColumn, _ := platformMatrixKey(d.Key); isColumn {
				narrowed++
				continue
			}
			own++
		}
		if own != 12 {
			t.Errorf("%d own fields, want 12", own)
		}
		if narrowed != 1 {
			t.Errorf("%d narrowed inherited fields, want 1 (due_date)", narrowed)
		}
		if ruled != 1 {
			t.Errorf("%d ruled overrides, want 1 (assigned_user_id)", ruled)
		}
	})

	t.Run("completion_rate is derived and escalation_level is auto", func(t *testing.T) {
		rate := platformEffectiveField(t, db, platformDirectiveTypeKey, "completion_rate")
		if rate.Provenance != models.PlatformProvenanceDerived {
			t.Errorf("completion_rate provenance = %q, want %q", rate.Provenance, models.PlatformProvenanceDerived)
		}
		if strings.TrimSpace(rate.Formula) == "" {
			t.Error("completion_rate is derived with no formula: it would compute nothing and look configured")
		}
		if len(rate.RecomputeOn) == 0 || string(rate.RecomputeOn) == "[]" {
			t.Error("completion_rate has a formula but nothing recomputes it")
		}
		level := platformEffectiveField(t, db, platformDirectiveTypeKey, "escalation_level")
		if level.Provenance != models.PlatformProvenanceAuto {
			t.Errorf("escalation_level provenance = %q, want %q", level.Provenance, models.PlatformProvenanceAuto)
		}
	})

	// `attachments` is a plain values-bag key, so a pilot type may declare it
	// — and Incoming Correspondence must, because the matrix marks it
	// Required: Yes there while the base type seeds it `never`. Without the
	// declaration the pilot files a government letter with no letter attached.
	// A1 marked the key engine-managed; A2's fix round corrected that.
	//
	// TASK B2 RELAXED THE REQUIREDNESS AND NOTHING ELSE. The narrowing still
	// exists — its own definition, at the base's slot — because `always` was
	// a demand no clerk could meet while B1's upload route mints no file id
	// (platformFileFieldsRelaxedUntilDocumenta). Keeping the narrowing means
	// restoring the field is one column rather than a re-seed — which is
	// worth having even though it does NOT mean the type designer will
	// accept it: models.ValidateTypeEdit refuses to make a field required
	// once the type holds records. This subtest therefore still checks the
	// override's identity below.
	t.Run("attachments is declared on Incoming Correspondence and relaxed for want of Documenta", func(t *testing.T) {
		got := platformEffectiveField(t, db, platformIncomingTypeKey, "attachments")
		// TASK B6 then moved it to a named non-terminal state of its own
		// workflow — `analysis` for this field, not simply the first state
		// after creation.
		if got.RequiredMode != models.PlatformRequiredAtState {
			t.Errorf("attachments required_mode = %q, want %q", got.RequiredMode, models.PlatformRequiredAtState)
		}
		// The override, not a second field: it replaces the base's definition
		// at the base's slot, so the key appears once.
		base := platformEffectiveField(t, db, platformBaseTypeKey, "attachments")
		if got.ID == base.ID {
			t.Error("Incoming Correspondence does not redefine attachments at all")
		}
		if base.RequiredMode != models.PlatformRequiredNever {
			t.Errorf("the base type's attachments is %q; the override is only meaningful against %q",
				base.RequiredMode, models.PlatformRequiredNever)
		}
		// And the other two types keep the inherited definition.
		for _, typeKey := range []string{platformDirectiveTypeKey, platformDraftStudyTypeKey} {
			if d := platformEffectiveField(t, db, typeKey, "attachments"); d.ID != base.ID {
				t.Errorf("%s redefines attachments; the matrix only requires it on Incoming Correspondence", typeKey)
			}
		}
	})
}

// Addendum 5: every field definition on every pilot type is marked as
// awaiting Arabic sign-off, so the §9 round is a query rather than a reread of
// this file. Mutation: build one field with models.PlatformFieldDef{Label: ...}
// directly instead of through platformUntranslatedLabel.
func TestRootTypeFieldsAwaitArabicSignOff(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	marked := map[string]bool{}
	set, err := platformUntranslatedFields(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range set {
		marked[f.TypeKey+"."+f.FieldKey] = true
	}
	inherited := map[string]bool{}
	for _, d := range platformOwnFieldDefs(t, db, platformBaseTypeKey) {
		inherited[d.Key] = true
	}
	for _, typeKey := range platformPilotTypeKeys {
		defs := platformOwnFieldDefs(t, db, typeKey)
		if len(defs) == 0 {
			t.Fatalf("%s seeds no fields", typeKey)
		}
		for _, d := range defs {
			if !marked[typeKey+"."+d.Key] {
				t.Errorf("%s.%s is not marked as awaiting Arabic sign-off", typeKey, d.Key)
			}
			if inherited[d.Key] {
				// A narrowing of an inherited field COPIES the base type's
				// definition, Arabic and all (which the base already marks
				// unsigned). Its own test pins that the copy has not drifted.
				// The predicate is "the BASE type defines this key", not "the
				// key is a column": Incoming Correspondence narrows
				// `attachments`, which is a values-bag key, and a copy of the
				// base row carries the base's Arabic exactly as a column
				// narrowing does.
				continue
			}
			if d.LabelAr != d.Label {
				t.Errorf("%s.%s label_ar = %q, want the English label %q standing in until sign-off",
					typeKey, d.Key, d.LabelAr, d.Label)
			}
		}
	}
}

// Review Focus 1. reference is unique per PARTITION only, so global uniqueness
// rests entirely on prefixes not overlapping — and all three roots are
// own-mode, the only kind the rule governs.
// Mutation: change platformDraftStudyTypeSpec's prefix to "EO-DIR-DRF".
func TestRootPrefixesDoNotOverlap(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	var all []models.PlatformRecordType
	if err := db.Find(&all).Error; err != nil {
		t.Fatal(err)
	}
	roots := map[string]models.PlatformRecordType{}
	for _, ty := range all {
		roots[ty.Key] = ty
	}
	keys := []string{platformDirectiveTypeKey, platformDraftStudyTypeKey, platformIncomingTypeKey}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			ty, ok := roots[key]
			if !ok {
				t.Fatalf("record type %q was not seeded", key)
			}
			others := make([]models.PlatformRecordType, 0, len(all))
			for _, o := range all {
				if o.ID != ty.ID {
					others = append(others, o)
				}
			}
			if err := models.ValidateReferencePrefix(ty, others); err != nil {
				t.Errorf("prefix %q is rejected against the rest of the register: %v", ty.ReferencePrefix, err)
			}
		})
	}

	// The negative half: the rule must actually be able to refuse. A type
	// extending a seeded prefix would issue references the seeded type's own
	// sequence can also produce.
	for _, tc := range []struct{ name, prefix string }{
		{"a longer prefix under EO-DIR", "EO-DIR-X"},
		{"a shorter prefix above DRF", "D"},
		{"the same prefix in another case", "in"},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			candidate := models.PlatformRecordType{
				Key: "platform_overlapping_candidate", Name: "Overlapping",
				ReferenceMode: models.PlatformReferenceModeOwn, ReferencePrefix: tc.prefix,
			}
			if err := models.ValidateReferencePrefix(candidate, all); err == nil {
				t.Errorf("prefix %q was accepted beside the seeded roots", tc.prefix)
			}
		})
	}
}

// Addendum 3: `never` is an answer only when the seed says which condition it
// is and why it is not expressible. This makes a SILENT never impossible: the
// decision registry must cover exactly the matrix's Conditional cells, every
// entry must carry both the condition and the reason, and the seeded
// required_mode must be the one the entry claims.
// Mutation: delete any entry from platformConditionalDecisions, or blank its Why.
func TestEveryConditionalMatrixFieldHasAStatedDecision(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	declared := map[string]platformConditionalDecision{}
	for _, d := range platformConditionalDecisions {
		id := d.TypeKey + "." + d.MatrixKey
		if _, dup := declared[id]; dup {
			t.Errorf("two decisions for %s", id)
		}
		declared[id] = d
	}

	wanted := map[string]bool{}
	conditional := platformMatrixConditionalFields(t)
	for typeKey, keys := range conditional {
		for _, mk := range keys {
			wanted[typeKey+"."+mk] = true
		}
	}
	// The count is the guard on the READING of the matrix: five inherited
	// Conditional cells on each of the ELEVEN pilot types (55), plus three of
	// the Directive's own, one of the Draft Decision Study's, one of Incoming
	// Correspondence's, and one each on Execution Plan (`supersedes`),
	// Assignment (`from_stage`), Decision Record (`supersedes`), Referral
	// (`parent_referral`) and Outgoing Reply (`delegation_note`) — 10 own
	// cells in all. Objection, Task and the stage type have none of their
	// own. A parse that found none would make both halves of the comparison
	// below empty and the test vacuous.
	if len(wanted) != 65 {
		t.Fatalf("the matrix yields %d Conditional cells across the eleven pilot types, want 65: %v", len(wanted), conditional)
	}
	for id := range wanted {
		if _, ok := declared[id]; !ok {
			t.Errorf("the matrix marks %s Conditional and the seed records no decision for it", id)
		}
	}
	for id := range declared {
		if !wanted[id] {
			t.Errorf("a decision is recorded for %s, which the matrix does not mark Conditional", id)
		}
	}

	for id, d := range declared {
		if !wanted[id] {
			continue
		}
		t.Run(id, func(t *testing.T) {
			if strings.TrimSpace(d.Condition) == "" {
				t.Error("the decision does not say WHICH condition the matrix means")
			}
			if strings.TrimSpace(d.Why) == "" {
				t.Error("the decision does not say why; a silent `never` is indistinguishable from a deliberate one")
			}
			got := platformEffectiveField(t, db, d.TypeKey, d.MatrixKey)
			if got.RequiredMode != d.Mode {
				t.Errorf("seeded required_mode = %q, the recorded decision says %q", got.RequiredMode, d.Mode)
			}
			switch d.Mode {
			case models.PlatformRequiredConditional:
				if strings.TrimSpace(got.RequiredRule) == "" {
					// ValidateRecordValues returns a HARD error for this, so
					// every save of this type would fail.
					t.Error("conditional with no required_rule: every save of this type would fail")
				}
			case models.PlatformRequiredNever, models.PlatformRequiredAlways:
			default:
				t.Errorf("unexpected decision mode %q", d.Mode)
			}
		})
	}
}

// platformNeutralEnv is every effective field key of a type, each empty. A rule
// evaluated against it must COMPILE and RESOLVE: platformformula treats an
// identifier absent from the env as a hard error, so a rule naming a key this
// type does not have fails here rather than at a clerk's first save.
func platformNeutralEnv(t *testing.T, db *gorm.DB, typeKey string) map[string]any {
	t.Helper()
	env := map[string]any{}
	for _, d := range platformOwnFieldDefs(t, db, platformBaseTypeKey) {
		env[d.Key] = ""
	}
	for _, d := range platformOwnFieldDefs(t, db, typeKey) {
		env[d.Key] = ""
	}
	return env
}

// The rules refusing something, and staying quiet when they should. The
// evaluator is platformformula.New(0), which is exactly what the record and
// transition services hand ValidateRecordValues.
// Mutation: in platformDirectiveTypeSpec change corrective_action's rule to
// `delay_reason == ""`, or origin_record's list to one that omits
// "official_visit".
func TestRootConditionalRulesFireOnlyOnTheConditionTheyName(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	ev := platformformula.New(0)

	tests := []struct {
		name      string
		typeKey   string
		matrixKey string
		fires     []map[string]any
		quiet     []map[string]any
	}{
		{
			name:    "a directive out of a letter, a visit or an appearance needs its origin record",
			typeKey: platformDirectiveTypeKey, matrixKey: "origin_record",
			fires: []map[string]any{
				{"directive_origin": "correspondence"},
				{"directive_origin": "official_visit"},
				{"directive_origin": "media_commitment"},
			},
			quiet: []map[string]any{
				{"directive_origin": "direct_instruction"},
				{"directive_origin": "weekly_meeting"},
				{"directive_origin": "committee"},
			},
		},
		{
			name:    "a recorded delay needs the corrective action beside it",
			typeKey: platformDirectiveTypeKey, matrixKey: "corrective_action",
			fires: []map[string]any{{"delay_reason": "the supplier withdrew"}},
			quiet: []map[string]any{{"delay_reason": ""}, {"delay_reason": "   "}},
		},
		{
			name:    "a redraft recommendation needs the redraft",
			typeKey: platformDraftStudyTypeKey, matrixKey: "redraft_text",
			fires: []map[string]any{{"recommendation": "approve_as_redrafted"}},
			quiet: []map[string]any{
				{"recommendation": "approve_as_proposed"},
				{"recommendation": "reject"},
				{"recommendation": "return_for_clarification"},
			},
		},
		{
			name:    "refer and consolidate needs the body that consolidates",
			typeKey: platformIncomingTypeKey, matrixKey: "coordinator",
			fires: []map[string]any{{"direction_pattern": "refer_and_consolidate"}},
			quiet: []map[string]any{
				{"direction_pattern": "refer_out"},
				{"direction_pattern": "finish_in_office"},
				{"direction_pattern": "file_for_information"},
				{"direction_pattern": "no_action"},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			def := platformEffectiveField(t, db, tc.typeKey, tc.matrixKey)
			if def.RequiredMode != models.PlatformRequiredConditional {
				t.Fatalf("required_mode = %q, want %q", def.RequiredMode, models.PlatformRequiredConditional)
			}
			run := func(overlay map[string]any) bool {
				t.Helper()
				env := platformNeutralEnv(t, db, tc.typeKey)
				for k, v := range overlay {
					if _, ok := env[k]; !ok {
						t.Fatalf("the rule's env has no key %q: no field of %q or of the base type defines it", k, tc.typeKey)
					}
					env[k] = v
				}
				got, err := ev.EvalBool(def.RequiredRule, env)
				if err != nil {
					t.Fatalf("rule %q over %v: %v", def.RequiredRule, overlay, err)
				}
				return got
			}
			for _, o := range tc.fires {
				if !run(o) {
					t.Errorf("the rule did not fire on %v, so the field would never be required", o)
				}
			}
			for _, o := range tc.quiet {
				if run(o) {
					t.Errorf("the rule fired on %v, so the field is required when the matrix does not ask for it", o)
				}
			}
			// Nothing supplied at all: the condition is not met, so the field
			// is not required. A rule that fired here would make every blank
			// form invalid.
			if run(map[string]any{}) {
				t.Error("the rule fires on an empty record")
			}
		})
	}
}

// §7.12's "the original is never edited": the only field-level immutability in
// the pilot. A2 seeded the two fields and exposed the operation; TASK A5 CALLS
// IT, with the id of the Draft Decision Study's `submitted` state — which is
// what TestEoDraftOriginalIsLockedAfterTheSubmittedState checks, and what the
// paragraph this test used to carry ("the state they lock after is Task A5's")
// was waiting for. What remains HERE is the operation's own behaviour: it
// moves both fields together, and it fails closed.
// Mutation: drop "draft_file" from platformDraftLockedFieldKeys (the row count check
// in platformLockDraftFieldsAfterState then reports one of two), or make that
// function return nil without updating.
func TestDraftFieldsLockAfterSubmit(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	for _, key := range platformDraftLockedFieldKeys {
		def := platformEffectiveField(t, db, platformDraftStudyTypeKey, key)
		if def.IsLockedAfterStateID == nil {
			t.Errorf("%s is locked after NO state, so §7.12's \"the original is never edited\" is configured by nobody", key)
		}
	}

	submitted := uuid.New()
	if err := platformLockDraftFieldsAfterState(db, submitted); err != nil {
		t.Fatalf("lock the draft fields: %v", err)
	}
	for _, key := range platformDraftLockedFieldKeys {
		def := platformEffectiveField(t, db, platformDraftStudyTypeKey, key)
		if def.IsLockedAfterStateID == nil || *def.IsLockedAfterStateID != submitted {
			t.Errorf("%s locked after %v, want %v", key, def.IsLockedAfterStateID, submitted)
		}
	}
	// No other field of the three types is locked: a lock on the wrong field
	// is as bad as a missing one.
	for _, typeKey := range []string{platformDirectiveTypeKey, platformDraftStudyTypeKey, platformIncomingTypeKey} {
		for _, d := range platformOwnFieldDefs(t, db, typeKey) {
			locked := d.IsLockedAfterStateID != nil
			want := typeKey == platformDraftStudyTypeKey && (d.Key == "draft_text" || d.Key == "draft_file")
			if locked != want {
				t.Errorf("%s.%s locked = %v, want %v", typeKey, d.Key, locked, want)
			}
		}
	}

	// It fails closed on a state that is not one: a nil id would lock nothing
	// and report success.
	if err := platformLockDraftFieldsAfterState(db, uuid.Nil); err == nil {
		t.Error("locking after the nil state was accepted")
	}
}

// Addendum 2. Creating a partition makes Postgres take an ACCESS EXCLUSIVE
// lock on the default partition and scan it, so a type that already has
// records there can never be given one without a data move. The only free
// moment is the one that creates the type — which is what this proves.
// Mutation: set PartitionPending: true and delete the
// migrations.CreatePlatformRecordPartition call from platformSeedRootTypes.
func TestSeededTypeRecordsLandInTheirOwnPartition(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	for _, typeKey := range platformPilotTypeKeys {
		t.Run(typeKey, func(t *testing.T) {
			ty := platformRootType(t, db, typeKey)
			// The reference is built from the type KEY rather than the
			// prefix: a parent-derived type owns no prefix, and this test is
			// about which partition the row lands in, not about numbering.
			rec := models.PlatformRecord{
				ID: uuid.New(), RecordTypeID: ty.ID, Reference: typeKey + "-2026-001",
				SubjectAr: "x", Priority: "normal", Sensitivity: "public", Source: "correspondence",
				CreatedByID: uuid.New(),
			}
			if err := db.Create(&rec).Error; err != nil {
				t.Fatalf("insert a record of %q: %v", typeKey, err)
			}
			var partition string
			if err := db.Raw(`SELECT tableoid::regclass::text FROM platform_records WHERE id = ?`, rec.ID).
				Scan(&partition).Error; err != nil {
				t.Fatalf("read the record's partition: %v", err)
			}
			want := migrations.PlatformRecordPartitionName(typeKey)
			if partition != want {
				t.Errorf("the record landed in %q, want %q", partition, want)
			}
		})
	}

	// The control: a type with no partition of its own still lands in the
	// default, so the assertion above is about the partition and not about
	// every record everywhere.
	t.Run("a type without a partition still lands in the default", func(t *testing.T) {
		other := models.PlatformRecordType{
			ID: uuid.New(), Key: "platform_unpartitioned_probe", Name: "Probe",
			ReferenceMode: models.PlatformReferenceModeOwn, ReferencePrefix: "PRB",
			ReferencePattern: "PRB-YYYY-NNN", IsActive: true, PartitionPending: true,
		}
		if err := db.Create(&other).Error; err != nil {
			t.Fatal(err)
		}
		rec := models.PlatformRecord{
			ID: uuid.New(), RecordTypeID: other.ID, Reference: "PRB-2026-001",
			SubjectAr: "x", Priority: "normal", Sensitivity: "public", Source: "correspondence",
			CreatedByID: uuid.New(),
		}
		if err := db.Create(&rec).Error; err != nil {
			t.Fatal(err)
		}
		var partition string
		if err := db.Raw(`SELECT tableoid::regclass::text FROM platform_records WHERE id = ?`, rec.ID).
			Scan(&partition).Error; err != nil {
			t.Fatal(err)
		}
		if partition != "platform_records_default" {
			t.Errorf("an unpartitioned type's record landed in %q, want platform_records_default", partition)
		}
	})
}

// CREATE TABLE IF NOT EXISTS matches on the NAME, so a partition left over
// from a type that was deleted and recreated under the same key would be
// silently kept — bound to a dead id, with every new record going to the
// default and promotion no longer free. Mutation: delete the relpartbound
// check from migrations.CreatePlatformRecordPartition.
func TestCreatePlatformRecordPartitionRefusesAMismatchedBound(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	key := platformDirectiveTypeKey
	ty := platformRootType(t, db, key)
	if err := migrations.CreatePlatformRecordPartition(db, key, ty.ID); err != nil {
		t.Errorf("re-running the same partition is not idempotent: %v", err)
	}
	if err := migrations.CreatePlatformRecordPartition(db, key, uuid.New()); err == nil {
		t.Error("a partition bound to a different record type id was accepted")
	}
	for _, bad := range []string{"", "Directive", "eo-directive", `eo"; DROP TABLE platform_records; --`} {
		if err := migrations.CreatePlatformRecordPartition(db, bad, uuid.New()); err == nil {
			t.Errorf("record type key %q was accepted as a partition name", bad)
		}
	}
	if err := migrations.CreatePlatformRecordPartition(db, "platform_nil_probe", uuid.Nil); err == nil {
		t.Error("the nil record type id was accepted")
	}
}

// The designer refuses a field whose kind is not a configured kind, whose
// provenance or required_mode is outside the vocabulary, or which is derived
// with no formula. Seeded data goes in behind the HTTP path, so nothing would
// otherwise hold it to the same rules.
//
// THIS RE-IMPLEMENTS handlers.platformValidateFieldShape
// (internal/handlers/platform_record_type_handler.go, func platformValidateFieldShape) and
// cannot call it: that function is unexported, takes a *fiber.Ctx for its i18n
// lookups, and package handlers imports package database. The two must be kept
// in step by hand — a rule added there should be added here. The extra checks
// below (valid JSON config, dropdowns with options, no invented Arabic in an
// option label) are not in the designer's set; they are properties of SEEDED
// configuration specifically.
// Mutation: give any seeded field Kind: "drop_down".
func TestRootTypeFieldsPassTheDesignerShapeRules(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	for _, typeKey := range platformPilotTypeKeys {
		for _, d := range platformOwnFieldDefs(t, db, typeKey) {
			t.Run(typeKey+"."+d.Key, func(t *testing.T) {
				if d.Label == "" {
					t.Error("no label")
				}
				if !models.IsPlatformFieldKind(d.Kind) {
					t.Errorf("kind %q is not one of models.PlatformFieldKinds", d.Kind)
				}
				switch d.Provenance {
				case models.PlatformProvenanceUser, models.PlatformProvenanceAuto, models.PlatformProvenanceDerived, models.PlatformProvenanceSystem:
				default:
					t.Errorf("provenance %q is outside the vocabulary", d.Provenance)
				}
				switch d.RequiredMode {
				case models.PlatformRequiredNever, models.PlatformRequiredAlways, models.PlatformRequiredConditional, models.PlatformRequiredAtState:
				default:
					t.Errorf("required_mode %q is outside the vocabulary", d.RequiredMode)
				}
				if d.Provenance == models.PlatformProvenanceDerived && strings.TrimSpace(d.Formula) == "" {
					t.Error("derived with no formula: it computes nothing and looks configured")
				}
				if d.Provenance != models.PlatformProvenanceDerived && strings.TrimSpace(d.Formula) != "" {
					t.Error("a formula on a field nothing recomputes never runs")
				}
				if !json.Valid(d.Config) {
					t.Errorf("config is not valid JSON: %s", d.Config)
				}
				if d.Kind == models.PlatformKindDropdown || d.Kind == models.PlatformKindMultiSelect {
					var cfg struct {
						Options []struct {
							Value   string `json:"value"`
							Label   string `json:"label"`
							LabelAr string `json:"label_ar"`
						} `json:"options"`
						// OptionSource is the alternative spec §7.3 allows:
						// a dropdown may draw its values from a
						// LookupCategory, org units, users by role, workflow
						// states or a query, instead of a static list. The
						// pilot uses it once, for Decision Record's
						// `keywords`, whose Options cell names the client's
						// "Subject taxonomy" — a vocabulary no document in
						// this repository contains and which the seed must
						// not invent, because the options of a seeded
						// dropdown are what every record is filed under.
						OptionSource string `json:"option_source"`
						LookupCode   string `json:"lookup_category_code"`
					}
					if err := json.Unmarshal(d.Config, &cfg); err != nil {
						t.Fatalf("config: %v", err)
					}
					if len(cfg.Options) == 0 && cfg.OptionSource == "" {
						t.Error("a dropdown with neither options nor an option_source can never be filled in")
					}
					if len(cfg.Options) > 0 && cfg.OptionSource != "" {
						t.Error("the field declares BOTH a static option list and an option_source; which one governs is then whatever the client reads first")
					}
					if cfg.OptionSource == "lookup_category" && strings.TrimSpace(cfg.LookupCode) == "" {
						t.Error("option_source is a lookup category and no category code names it, so nothing can resolve the options")
					}
					for _, o := range cfg.Options {
						if o.Value == "" || o.Label == "" {
							t.Errorf("option %+v has no value or no label", o)
						}
						// A client ruling's override copies the BASE definition's
						// options, whose Arabic is the platform seed's own and is
						// checked there; it is not Arabic this pilot invented.
						if _, ruled := platformClientRuling(typeKey, d.Key); !ruled && o.LabelAr != o.Label {
							t.Errorf("option %q carries Arabic %q the client has not signed off", o.Value, o.LabelAr)
						}
					}
				}
			})
		}
	}
}

// A narrowing redefines an inherited field AT THE ANCESTOR'S SLOT, so the copy
// must be the base's STORED definition in every respect but its requiredness
// and, where the type has its own name for the field, its label. A hand-written
// override would quietly freeze the kind, options and provenance of the day it
// was written. Mutation: in platformPilotFieldDefs, build the narrowing from
// models.PlatformFieldDef{Key: key, Kind: models.PlatformKindDate} instead of copying src;
// or read baseFields from platformBaseFieldDefs again instead of from tx.
func TestNarrowedInheritedFieldsCopyTheBaseDefinition(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	base := platformEffectiveField(t, db, platformBaseTypeKey, "due_date")
	tests := []struct {
		name, typeKey, wantLabel string
	}{
		// The Directive narrows requiredness only: the field is still "Due
		// date" and keeps the base's Arabic.
		{"Directive narrows requiredness only", platformDirectiveTypeKey, base.Label},
		// Incoming Correspondence also renames it: the matrix calls this
		// field "Their deadline" (`sender_deadline`), and it IS the engine's
		// due_date.
		{"Incoming Correspondence renames it too", platformIncomingTypeKey, "Their deadline"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := platformEffectiveField(t, db, tc.typeKey, "due_date")
			if got.ID == base.ID {
				t.Fatal("the type does not redefine due_date at all")
			}
			if got.RequiredMode != models.PlatformRequiredAlways {
				t.Errorf("required_mode = %q, want %q: this type's clock watches it",
					got.RequiredMode, models.PlatformRequiredAlways)
			}
			if got.RequiredRule != "" {
				t.Errorf("required_rule = %q on an `always` field; it is never evaluated", got.RequiredRule)
			}
			if got.Label != tc.wantLabel {
				t.Errorf("label = %q, want %q", got.Label, tc.wantLabel)
			}
			// Everything the narrowing does not set comes from the base.
			if got.Key != base.Key || got.Kind != base.Kind ||
				got.Provenance != base.Provenance || string(got.Config) != string(base.Config) {
				t.Errorf("the narrowing drifted from the inherited definition:\n got %+v\nbase %+v", got, base)
			}
			if !got.ArUntranslated {
				t.Error("the narrowing is not marked as awaiting Arabic sign-off")
			}
			if tc.wantLabel != base.Label && got.LabelAr != tc.wantLabel {
				t.Errorf("label_ar = %q; a renamed field carries the English until sign-off, not the base's Arabic for a different field", got.LabelAr)
			}
		})
	}

	// The Draft Decision Study does not narrow it, so the inherited definition
	// still governs there: an override is per type, not global.
	if d := platformEffectiveField(t, db, platformDraftStudyTypeKey, "due_date"); d.ID != base.ID {
		t.Error("the Draft Decision Study redefines due_date; its clock is study_deadline")
	}
}

// The wiring proof for Review Focus 1: a test that only calls
// models.ValidateReferencePrefix itself passes whether or not the SEED calls
// it. Here the register already holds a type whose prefix extends EO-DIR, so
// the seed must refuse — and, being transactional, must leave no root type
// behind. Mutation: delete the `models.ValidateReferencePrefix` call from
// platformSeedRootTypes.
func TestSeedRefusesARootTypeWhosePrefixOverlaps(t *testing.T) {
	db := platformPilotDB(t)
	squatter := models.PlatformRecordType{
		ID: uuid.New(), Key: "platform_prefix_squatter", Name: "Squatter",
		ReferenceMode: models.PlatformReferenceModeOwn, ReferencePrefix: "EO-DIR-X",
		ReferencePattern: "EO-DIR-X-YYYY-NNN", IsActive: true,
	}
	if err := db.Create(&squatter).Error; err != nil {
		t.Fatal(err)
	}

	var logged strings.Builder
	prev := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(prev) })
	seedPlatformPilot(db)
	log.SetOutput(prev)

	if !strings.Contains(logged.String(), "FAILED") {
		t.Errorf("the seed did not fail on an overlapping prefix; log was:\n%s", logged.String())
	}
	for _, key := range []string{platformDirectiveTypeKey, platformDraftStudyTypeKey, platformIncomingTypeKey} {
		var n int64
		if err := db.Model(&models.PlatformRecordType{}).Where("key = ?", key).Count(&n).Error; err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("record type %q was created although the step failed; the step is not atomic", key)
		}
	}
	// And the partition DDL rolled back with it: a leftover partition would
	// survive to be bound to a different id on the next attempt.
	var partitions int64
	if err := db.Raw(
		`SELECT count(*) FROM pg_class WHERE relname = ? AND relnamespace = current_schema()::regnamespace`,
		migrations.PlatformRecordPartitionName(platformDirectiveTypeKey)).Scan(&partitions).Error; err != nil {
		t.Fatal(err)
	}
	if partitions != 0 {
		t.Error("the partition survived a rolled-back seed")
	}
}

// platformPilotFieldDefs' own refusals. Each is a configuration that would be
// accepted silently and then misbehave at a clerk's first save.
// Mutation: delete any one of the three guards in platformPilotFieldDefs.
func TestPlatformPilotFieldDefsRefusesUnusableSpecs(t *testing.T) {
	base := platformBaseFieldDefs(uuid.New())
	tests := []struct {
		name string
		spec platformPilotTypeSpec
	}{
		{"conditional with no rule", platformPilotTypeSpec{key: "t", fields: []platformPilotFieldSpec{
			{matrixKey: "x", label: "X", kind: models.PlatformKindText,
				provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredConditional},
		}}},
		{"a rule on a field that is never conditional", platformPilotTypeSpec{key: "t", fields: []platformPilotFieldSpec{
			{matrixKey: "x", label: "X", kind: models.PlatformKindText,
				provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways, rule: `true`},
		}}},
		{"derived with no formula", platformPilotTypeSpec{key: "t", fields: []platformPilotFieldSpec{
			{matrixKey: "x", label: "X", kind: models.PlatformKindNumber,
				provenance: models.PlatformProvenanceDerived, required: models.PlatformRequiredNever},
		}}},
		{"a formula on a field nothing recomputes", platformPilotTypeSpec{key: "t", fields: []platformPilotFieldSpec{
			{matrixKey: "x", label: "X", kind: models.PlatformKindNumber,
				provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever, formula: "1 + 1"},
		}}},
		{"narrowing a key the base does not define", platformPilotTypeSpec{key: "t",
			narrowed: []platformInheritedNarrowing{{matrixKey: "no_such_key", required: models.PlatformRequiredAlways}}}},
		{"narrowing an engine-managed key", platformPilotTypeSpec{key: "t",
			narrowed: []platformInheritedNarrowing{{matrixKey: "state", required: models.PlatformRequiredAlways}}}},
		{"narrowing to conditional with no rule", platformPilotTypeSpec{key: "t",
			narrowed: []platformInheritedNarrowing{{matrixKey: "due_date", required: models.PlatformRequiredConditional}}}},
		// Addendum 2. Until Task A3 this was DROPPED silently: no error, no
		// log, and a type that spelled a column-backed field in `fields:`
		// instead of `narrowed:` simply lost it. Both A2's cases now go
		// through `narrowed:`, so nothing else would exercise the branch.
		{"a column key declared under fields:", platformPilotTypeSpec{key: "t", fields: []platformPilotFieldSpec{
			{matrixKey: "due_date", label: "Due date", kind: models.PlatformKindDate,
				provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		}}},
		{"a RENAMED column key declared under fields:", platformPilotTypeSpec{key: "t", fields: []platformPilotFieldSpec{
			{matrixKey: "deadline", label: "Deadline", kind: models.PlatformKindDate,
				provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
		}}},
		// An INHERITED VALUES-BAG key, which is not a column and so slipped
		// through the first version of this guard. It is not dropped — it is
		// written as a second, hand-made definition that shadows the base row
		// while freezing its kind, config and Arabic. Task A2 shipped exactly
		// this for `attachments` on Incoming Correspondence.
		{"an inherited values-bag key declared under fields:", platformPilotTypeSpec{key: "t", fields: []platformPilotFieldSpec{
			{matrixKey: "attachments", label: "Attachments", kind: models.PlatformKindMultiFile,
				provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		}}},
		{"narrowing to a provenance a narrowing may not set", platformPilotTypeSpec{key: "t",
			narrowed: []platformInheritedNarrowing{{matrixKey: "due_date", required: models.PlatformRequiredNever,
				provenance: models.PlatformProvenanceDerived}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := platformPilotFieldDefs(tc.spec, uuid.New(), base); err == nil {
				t.Error("accepted")
			}
		})
	}

	// The control: the real specs are all accepted, so the guards above are
	// not simply refusing everything.
	for _, spec := range append(append([]platformPilotTypeSpec{}, platformPilotRootTypes...), platformPilotChildTypes...) {
		if _, err := platformPilotFieldDefs(spec, uuid.New(), base); err != nil {
			t.Errorf("the seeded spec %q is refused by its own guards: %v", spec.key, err)
		}
	}
}

// Every field of the three root types, checked against the Required column of
// the client's own document — not against a transcription of it. The matrix's
// column is five-valued (Yes, Conditional, Yes at closure, Auto, Derived) plus
// No, and each value has one engine spelling; a Conditional must be covered by
// platformConditionalDecisions, which is what makes a weakened requirement a
// recorded decision rather than an accident.
//
// This is the test that holds the ~45 non-Conditional requirednesses, which
// nothing else constrains. Mutation: change any `required:` in
// platformPilotRootTypes — e.g. `grounds` from PlatformRequiredAlways to PlatformRequiredNever —
// or any `provenance:` on an Auto or Derived row.
func TestSeededRequiredModesMatchTheMatrix(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	matrix := platformReadFieldMatrix(t)

	decided := map[string]platformConditionalDecision{}
	for _, d := range platformConditionalDecisions {
		decided[d.TypeKey+"."+d.MatrixKey] = d
	}

	renamed := map[string]platformEngineKeyDecision{}
	for _, d := range platformEngineKeyDecisions {
		renamed[d.TypeKey+"."+d.MatrixKey] = d
	}

	checked := 0
	for _, typeKey := range platformPilotTypeKeys {
		for engineKey, row := range platformMatrixExpectations(t, matrix, typeKey) {
			if platformMatrixFieldIsNotSeeded(typeKey, row.Key) {
				// Recorded as deliberately unseeded, with what carries the
				// requirement instead; its own test checks the registry.
				continue
			}
			checked++
			t.Run(typeKey+"."+engineKey, func(t *testing.T) {
				got := platformEffectiveField(t, db, typeKey, row.Key)
				// A cell whose value an engine mechanism writes to a COLUMN
				// is excused from the naive mapping below, and only with a
				// recorded decision that names the mechanism and states what
				// was seeded. The registry's own test checks the same rows
				// against the database, so this is not a way round the
				// matrix — it is the place where "the matrix says Derived and
				// the engine writes a column" is written down.
				if r, ok := platformClientRuling(typeKey, engineKey); ok {
					if got.RequiredMode != r.Mode || got.Provenance != r.Provenance {
						t.Errorf("seeded %q/%q, the client ruling (step %s) says %q/%q",
							got.RequiredMode, got.Provenance, r.Step, r.Mode, r.Provenance)
					}
					return
				}
				if d, ok := renamed[typeKey+"."+row.Key]; ok {
					if d.EngineKey != engineKey {
						t.Errorf("the decision says %q lives in column %q; the matrix key resolves to %q", row.Key, d.EngineKey, engineKey)
					}
					if d.MatrixRequired != row.Required {
						t.Errorf("the decision quotes the matrix as %q; the matrix says %q", d.MatrixRequired, row.Required)
					}
					if got.RequiredMode != d.SeededMode || got.Provenance != d.SeededProvenance {
						t.Errorf("seeded %q/%q, the recorded decision says %q/%q",
							got.RequiredMode, got.Provenance, d.SeededMode, d.SeededProvenance)
					}
					return
				}
				want := func(mode, provenance string) {
					t.Helper()
					if got.RequiredMode != mode {
						t.Errorf("the matrix says %q, so required_mode should be %q; it is %q",
							row.Required, mode, got.RequiredMode)
					}
					if provenance != "" && got.Provenance != provenance {
						t.Errorf("the matrix says %q, so provenance should be %q; it is %q",
							row.Required, provenance, got.Provenance)
					}
				}
				// TASK B2, BEFORE THE SWITCH BECAUSE IT SPANS TWO OF ITS
				// ARMS. A row that holds a DOCUMENTA FILE ID is seeded by
				// its spec as the matrix asks — "Yes" becomes `always`,
				// "Yes at closure" becomes `at_state` — and is then relaxed
				// to `never` by the last step of the seed, because B1's
				// upload route mints no id while Documenta is disabled, so
				// neither demand could ever be met. The registry says which
				// rows, why, and which mode each is restored to, and
				// TestNoPilotFileFieldIsDemandedAtAll checks the converse,
				// that no file field anywhere is left demanded. This is
				// therefore not a way round the matrix.
				// TASK B6: the create-time ones listed in
				// platformFileFieldsMovedToState were then moved to `at_state` at a
				// named non-terminal state of their own workflow.
				if platformIsMovedToState(typeKey, row.Key) {
					want(models.PlatformRequiredAtState, models.PlatformProvenanceUser)
					return
				}
				// The Execution Plan's approval record is required at
				// `approved`, not at drafting (platformPlanApprovalAtState).
				if platformIsPlanApprovalAtState(typeKey, row.Key) {
					want(models.PlatformRequiredAtState, models.PlatformProvenanceUser)
					return
				}
				if platformIsRelaxedUntilDocumenta(typeKey, row.Key) {
					want(models.PlatformRequiredNever, models.PlatformProvenanceUser)
					return
				}
				switch row.Required {
				case "Yes":
					// TASK A5, ADDENDUM 4. A "Yes" row the matrix's own Why
					// cell places at CLOSING is seeded `at_state` and
					// pointed at the terminal state by
					// platformRequireAtClosureState, with a recorded decision in
					// platformClosureArtefacts. That registry's own test checks
					// each entry against this document and against the
					// seeded row, so this is not a way round the matrix — it
					// is the place where "the matrix says Yes and the step
					// it names is the last one" is written down. Every other
					// "Yes" stays `always`.
					if platformIsResolvedClosureArtefact(typeKey, row.Key) {
						want(models.PlatformRequiredAtState, models.PlatformProvenanceUser)
						return
					}
					want(models.PlatformRequiredAlways, models.PlatformProvenanceUser)
				case "No":
					want(models.PlatformRequiredNever, models.PlatformProvenanceUser)
				case "Auto":
					want(models.PlatformRequiredNever, models.PlatformProvenanceAuto)
				case "Derived":
					want(models.PlatformRequiredNever, models.PlatformProvenanceDerived)
				case "Yes at closure":
					// Enforced as a workflow requirement on the terminal
					// transition, which is required_at_state. None of the
					// three root types has one; a sub type does (Assignment's
					// `evidence`), so this arm exists for Task A3.
					want(models.PlatformRequiredAtState, models.PlatformProvenanceUser)
				case "Conditional":
					d, ok := decided[typeKey+"."+row.Key]
					if !ok {
						t.Fatalf("the matrix marks this Conditional and platformConditionalDecisions records no decision for it")
					}
					if got.RequiredMode != d.Mode {
						t.Errorf("required_mode is %q, the recorded decision says %q", got.RequiredMode, d.Mode)
					}
				default:
					t.Fatalf("unknown Required value %q in the matrix; the test does not know what to expect of it", row.Required)
				}
			})
		}
	}
	// 15 inherited keys (17 less the two engine-managed) on each of ELEVEN
	// types, plus each type's own rows that are not already one of those 15
	// and are not recorded as deliberately unseeded:
	//
	//	Directive               15+12   Execution Plan      15+7
	//	  (`responsible_officer` is removed by a client ruling)
	//	Draft Decision Study    15+20     (8 rows less `plan_stages`)
	//	  (`related_refs` is removed by Task A6: decisions_base WRITES and
	//	   reserves that key, so no field definition may declare it)
	//	Incoming Correspondence 15+14   Execution Plan Stage 15+0
	//	  (`sender_deadline` and          (no matrix section)
	//	   `attachments` name engine    Assignment          15+10
	//	   keys the inherited table     Objection           15+6
	//	   already contributed)         Decision Record     15+6
	//	                                  (`decision_number` -> reference,
	//	Referral            15+8           `source_study` -> parent_record_id)
	//	  (`deadline` -> due_date)      Outgoing Reply      15+7
	//	Task                15+7           (`out_ref` -> reference)
	//	  (`parent_ticket`, `due_date` and `owner_department` all name
	//	   inherited engine keys)
	//
	// The per-section row counts in platformReadFieldMatrix are the primary guard
	// against a parse that finds nothing; this is the second.
	// Less one per type: the inherited `source` was removed by a client
	// ruling (platformRemoveInheritedSource).
	if want := 27 + 35 + 29 + 22 + 15 + 25 + 21 + 21 + 23 + 22 + 22 - 11; checked != want {
		t.Errorf("checked %d (type, field) pairs, want %d", checked, want)
	}
}

// ── Task A3: the eight child types ──────────────────────────────────────────

// platformStageMatrixFields READS the stage type's four field names out of the
// client's document, from the only place it describes them: the parenthesis of
// Execution Plan's `plan_stages` kind cell, "Table (stage, weeks, body,
// output)" (matrix:95).
//
// HOW THE ROW-COUNT GUARD STAYS HONEST FOR A TYPE THE CLIENT DID NOT DESCRIBE.
// Every other pilot type is checked against a parsed section whose row count is
// pinned, so a parser that silently stopped matching fails loudly.
// platform_execution_plan_stage has no section of its own — it is a consequence of
// spec §7.3 dropping the `table` kind — so that guard cannot reach its four own
// fields. It still reaches its seventeen INHERITED ones through
// platformMatrixExpectations. The four are held by three things that are not
// transcriptions of each other:
//
//	this function, which PARSES the client's own cell rather than restating it,
//	so renaming a seeded field and its expectation together no longer passes;
//
//	the roll-up test, which fails if `weeks` is renamed, removed or made
//	non-numeric, because Execution Plan's total_weeks addresses it by key;
//
//	and the shape rules every seeded field of every type passes.
//
// It carries its own guard, like every other reading of the matrix: four names
// out of a parenthesis of a Table cell, or the row has changed shape and this
// proves nothing.
func platformStageMatrixFields(t *testing.T) []string {
	t.Helper()
	m := platformReadFieldMatrix(t)
	for _, r := range m[platformMatrixSections[platformExecutionPlanTypeKey]] {
		if r.Key != "plan_stages" {
			continue
		}
		if !strings.HasPrefix(r.Kind, "Table") {
			t.Fatalf("the `plan_stages` kind cell is %q; the stage child type exists because spec §7.3 drops the `table` kind, and this is no longer that row", r.Kind)
		}
		lo, hi := strings.Index(r.Kind, "("), strings.LastIndex(r.Kind, ")")
		if lo < 0 || hi < lo {
			t.Fatalf("the `plan_stages` kind cell is %q and names no columns in parentheses; the stage type's fields are described nowhere else", r.Kind)
		}
		var out []string
		for _, part := range strings.Split(r.Kind[lo+1:hi], ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
		if len(out) != 4 {
			t.Fatalf("the `plan_stages` kind cell %q names %d columns, want 4", r.Kind, len(out))
		}
		return out
	}
	t.Fatalf("the matrix has no `plan_stages` row under %q", platformMatrixSections[platformExecutionPlanTypeKey])
	return nil
}

// platformParentDerivedChildTypes are the pilot types whose reference extends their
// parent's, from the matrix's own patterns (addendum 4). They are EXEMPT from
// models.ValidateReferencePrefix and own no prefix.
var platformParentDerivedChildTypes = []string{
	platformExecutionPlanTypeKey, platformStageTypeKey, platformAssignmentTypeKey,
	platformObjectionTypeKey, platformReferralTypeKey,
}

// platformOwnSequenceChildTypes are the sub types that take a root sequence of their
// own — spec §7.9's two-mode case. Task is the sharp one: own numbering AND a
// parent.
var platformOwnSequenceChildTypes = map[string]string{
	platformDecisionTypeKey: "DEC",
	platformOutgoingTypeKey: "OUT",
	platformTaskTypeKey:     "TSK",
}

// Mutation: delete any entry from platformPilotChildTypes, or change
// platformAssignmentTypeKey's spec key to anything but "platform_assignment".
func TestSeedsEveryPilotChildType(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	base := platformRootType(t, db, platformBaseTypeKey)
	want := map[string]string{
		platformExecutionPlanTypeKey: "Execution Plan",
		platformStageTypeKey:         "Execution Plan Stage",
		platformAssignmentTypeKey:    "Assignment",
		platformObjectionTypeKey:     "Objection",
		platformDecisionTypeKey:      "Decision Record",
		platformReferralTypeKey:      "Referral",
		platformOutgoingTypeKey:      "Outgoing Reply",
		platformTaskTypeKey:          "Task",
	}
	if len(want) != 8 {
		t.Fatalf("the task seeds eight child types; this test names %d", len(want))
	}
	for key, name := range want {
		t.Run(key, func(t *testing.T) {
			ty := platformRootType(t, db, key)
			if ty.Name != name {
				t.Errorf("name = %q, want %q", ty.Name, name)
			}
			if ty.IsAbstract {
				t.Error("the type is abstract; a sub type holds records")
			}
			if !ty.IsActive {
				t.Error("the type is inactive")
			}
			// The type parent is the BASE type, not the matrix's "sub of"
			// parent: the record-type parent is field inheritance, and
			// pointing Execution Plan at the Directive type would give every
			// plan the Directive's thirteen fields.
			if ty.ParentTypeID == nil || *ty.ParentTypeID != base.ID {
				t.Errorf("parent type = %v, want the base type %v", ty.ParentTypeID, base.ID)
			}
			if ty.PartitionPending {
				t.Error("partition_pending is true although the seed creates this type's partition")
			}
			// TASK A5 NOW BINDS ONE, and the designer's copy of the
			// binding must agree with the one the engine reads
			// (workflows.record_type_id). The earlier reading of this
			// assertion was "want none until Task A5 binds one".
			if ty.WorkflowID == nil {
				t.Errorf("no workflow is bound, so services.ResolveWorkflowForType errors on every create of this type")
			}
			if strings.TrimSpace(ty.ReferencePattern) == "" {
				t.Error("no reference pattern: services.allocateReference refuses to create a record of a type without one")
			}
		})
	}
	// Task A2 left the Directive's completion_rate rolling up over
	// platformAssignmentTypeKey, a type that did not exist, so every Directive save
	// logged a broken-configuration error. The constant is the hand-off.
	if _, ok := want[platformAssignmentTypeKey]; !ok {
		t.Fatal("the Assignment type is not seeded under platformAssignmentTypeKey")
	}
}

// Addendum 4. A parent-derived type issues every reference inside its
// parent's, so it owns no prefix and ValidateReferencePrefix must not be asked
// of it — a blank prefix would be rejected outright and an invented one is
// then held in place by ValidateTypeEdit once records exist, correctable
// after that only as a §7.14 confirmed destructive edit.
// Mutation: set platformExecutionPlanTypeKey's mode to models.PlatformReferenceModeOwn.
func TestChildTypesUseParentDerivedReferences(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	for _, key := range platformParentDerivedChildTypes {
		t.Run(key, func(t *testing.T) {
			ty := platformRootType(t, db, key)
			if ty.ReferenceMode != models.PlatformReferenceModeParent {
				t.Errorf("reference mode = %q, want %q", ty.ReferenceMode, models.PlatformReferenceModeParent)
			}
			if ty.ReferencePrefix != "" {
				t.Errorf("reference prefix = %q; a parent-derived type owns none, and a truthful one would always overlap its parent's", ty.ReferencePrefix)
			}
			// The exemption is what lets a blank prefix through, so prove the
			// rule is still being applied and still accepts this type.
			var all []models.PlatformRecordType
			if err := db.Find(&all).Error; err != nil {
				t.Fatal(err)
			}
			others := make([]models.PlatformRecordType, 0, len(all))
			for _, o := range all {
				if o.ID != ty.ID {
					others = append(others, o)
				}
			}
			if err := models.ValidateReferencePrefix(ty, others); err != nil {
				t.Errorf("the parent-derived type was rejected by the prefix rule: %v", err)
			}
			// And the rule can still refuse: the same blank prefix on an
			// own-mode type is rejected, so the pass above is the exemption
			// and not a rule that accepts everything.
			own := ty
			own.ReferenceMode = models.PlatformReferenceModeOwn
			if err := models.ValidateReferencePrefix(own, others); err == nil {
				t.Error("a blank prefix was accepted on an own-mode type, so the exemption proves nothing")
			}
		})
	}
}

// Addendum 4 and spec §7.9's two-mode case: a child may take its own root
// sequence. These three are the ones the rule governs, and their prefixes must
// not overlap the roots' EO-DIR, DRF or IN in either direction.
// Mutation: change platformDecisionTypeKey's prefix to "DRF-DEC".
func TestOutgoingReplyAndDecisionRecordTakeTheirOwnSequence(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	var all []models.PlatformRecordType
	if err := db.Find(&all).Error; err != nil {
		t.Fatal(err)
	}
	patterns := map[string]string{
		platformDecisionTypeKey: "DEC-YYYY-NNN",
		platformOutgoingTypeKey: "OUT-YYYY-NNNN",
		platformTaskTypeKey:     "TSK-YYYY-NNNNN",
	}
	for key, prefix := range platformOwnSequenceChildTypes {
		t.Run(key, func(t *testing.T) {
			ty := platformRootType(t, db, key)
			if ty.ReferenceMode != models.PlatformReferenceModeOwn {
				t.Errorf("reference mode = %q, want %q", ty.ReferenceMode, models.PlatformReferenceModeOwn)
			}
			if ty.ReferencePrefix != prefix {
				t.Errorf("reference prefix = %q, want %q", ty.ReferencePrefix, prefix)
			}
			if ty.ReferencePattern != patterns[key] {
				t.Errorf("reference pattern = %q, want %q", ty.ReferencePattern, patterns[key])
			}
			others := make([]models.PlatformRecordType, 0, len(all))
			for _, o := range all {
				if o.ID != ty.ID {
					others = append(others, o)
				}
			}
			if err := models.ValidateReferencePrefix(ty, others); err != nil {
				t.Errorf("prefix %q is rejected against the rest of the register: %v", ty.ReferencePrefix, err)
			}
		})
	}
	// Task is the two-mode case and must not be collapsed into parent-derived
	// numbering: own sequence AND a parent.
	t.Run("Task keeps its own sequence although it hangs off a parent", func(t *testing.T) {
		ty := platformRootType(t, db, platformTaskTypeKey)
		if strings.Contains(ty.ReferencePattern, "#") {
			t.Errorf("pattern %q is parent-derived; the matrix gives the universal type its own TSK sequence", ty.ReferencePattern)
		}
	})
	// The negative half: a prefix extending one of these is refused, so the
	// acceptances above are a rule doing work.
	for _, tc := range []struct{ name, prefix string }{
		{"a longer prefix under DEC", "DEC-X"},
		{"a shorter prefix above OUT", "O"},
		{"the same prefix in another case", "tsk"},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			candidate := models.PlatformRecordType{
				Key: "platform_overlapping_child_candidate", Name: "Overlapping",
				ReferenceMode: models.PlatformReferenceModeOwn, ReferencePrefix: tc.prefix,
			}
			if err := models.ValidateReferencePrefix(candidate, all); err == nil {
				t.Errorf("prefix %q was accepted beside the seeded types", tc.prefix)
			}
		})
	}
}

// Spec §7.3 drops `table` from the kind catalogue, and the matrix's only table
// field becomes a child record type. This pins both halves: no seeded field is
// of a kind outside the catalogue (`table` least of all), and the type that
// replaces it exists with the four columns the matrix's cell names.
// Mutation: in platformPilotChildTypes, restore plan_stages as a field of kind
// "table" on Execution Plan; or delete the platform_execution_plan_stage spec.
func TestExecutionPlanHasNoTableField(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	var defs []models.PlatformFieldDef
	if err := db.Find(&defs).Error; err != nil {
		t.Fatal(err)
	}
	if len(defs) == 0 {
		t.Fatal("no field definitions at all; the test would pass vacuously")
	}
	for _, d := range defs {
		if d.Kind == "table" {
			t.Errorf("field %q is of kind `table`, which spec §7.3 drops from the catalogue", d.Key)
		}
		if !models.IsPlatformFieldKind(d.Kind) {
			t.Errorf("field %q is of kind %q, which is not in models.PlatformFieldKinds", d.Key, d.Kind)
		}
	}
	// `plan_stages` is a row of the matrix and must not be a field of any
	// name: a values-bag `plan_stages` of some other kind would satisfy the
	// loop above and still be the blob the stage type exists to replace.
	for _, d := range platformOwnFieldDefs(t, db, platformExecutionPlanTypeKey) {
		if d.Key == "plan_stages" {
			t.Errorf("Execution Plan declares a `plan_stages` field of kind %q; the stages are the child type %q", d.Kind, platformStageTypeKey)
		}
	}

	stage := platformRootType(t, db, platformStageTypeKey)
	if stage.ReferenceMode != models.PlatformReferenceModeParent {
		t.Errorf("the stage type's reference mode is %q; it is a child of the plan", stage.ReferenceMode)
	}
	got := map[string]models.PlatformFieldDef{}
	for _, d := range platformOwnFieldDefs(t, db, platformStageTypeKey) {
		got[d.Key] = d
	}
	stageFields := platformStageMatrixFields(t)
	for _, key := range stageFields {
		d, ok := got[key]
		if !ok {
			t.Errorf("the stage type has no %q field; the matrix's `plan_stages` cell names %v", key, stageFields)
			continue
		}
		// The whole cell is one row marked Required Yes, so every column of
		// it is required.
		if d.RequiredMode != models.PlatformRequiredAlways {
			t.Errorf("stage.%s required_mode = %q, want %q: the matrix marks the `plan_stages` row Required Yes",
				key, d.RequiredMode, models.PlatformRequiredAlways)
		}
	}
	if len(got) != len(stageFields) {
		t.Errorf("the stage type declares %d own fields, want exactly the %d of the matrix's `plan_stages` cell %v", len(got), len(stageFields), stageFields)
	}
}

// platformPatternRenders mirrors services.RenderReference's grammar (spec §7.9,
// internal/services/platform_numbering.go).
//
// IT RE-IMPLEMENTS THAT FUNCTION AND CANNOT CALL IT: package services imports
// package database (otpService.go, user_service.go, extension_service.go), so
// a test in package database that imported services would be an import cycle.
// The same constraint is why Task A2's designer-shape test re-implements
// handlers.platformValidateFieldShape. The two must be kept in step by hand — a
// change to the pattern grammar belongs here too.
//
// It returns an error for exactly the inputs the real parser rejects: a
// parent-derived pattern is the parent's segments plus one segment of letters
// then `#`; an own-sequence pattern ends with a run of N, optionally preceded
// by YYYY (a year-less pattern such as CON-NNNNN never restarts its counter);
// and a parent-derived pattern needs a parent reference of exactly the
// pattern's segment count less one.
func platformPatternRenders(pattern, parentRef string) error {
	segs := strings.Split(pattern, "-")
	if pattern == "" {
		return fmt.Errorf("reference pattern is empty")
	}
	last := segs[len(segs)-1]
	if strings.Contains(last, "#") {
		if !regexp.MustCompile(`^[A-Za-z]+#$`).MatchString(last) {
			return fmt.Errorf("suffix segment %q must be letters followed by a single #", last)
		}
		if len(segs) < 2 {
			return fmt.Errorf("a parent-derived pattern needs the parent's segments before the suffix")
		}
		if parentRef == "" {
			return fmt.Errorf("pattern %q is parent-derived but no parent reference was given", pattern)
		}
		if got, want := len(strings.Split(parentRef, "-")), len(segs)-1; got != want {
			return fmt.Errorf("pattern %q expects a parent reference of %d segments, %q has %d", pattern, want, parentRef, got)
		}
		return nil
	}
	if !regexp.MustCompile(`^N+$`).MatchString(last) {
		return fmt.Errorf("pattern %q: an own-sequence pattern must end with a run of N, optionally preceded by YYYY", pattern)
	}
	prefix := segs[:len(segs)-1]
	if len(segs) >= 3 && segs[len(segs)-2] == "YYYY" {
		prefix = segs[:len(segs)-2]
	}
	if len(prefix) == 0 {
		return fmt.Errorf("pattern %q: an own-sequence pattern needs at least one literal prefix segment", pattern)
	}
	for _, s := range prefix {
		if !regexp.MustCompile(`^[A-Za-z0-9]+$`).MatchString(s) || s == "YYYY" || regexp.MustCompile(`^N+$`).MatchString(s) {
			return fmt.Errorf("pattern %q: prefix segment %q must be a literal", pattern, s)
		}
	}
	return nil
}

// Every seeded pattern must be one the engine can actually render, because
// allocateReference runs on every create and a pattern it refuses makes the
// type UNCREATABLE — with no record ever reaching the database to show it.
// This is the test that caught the matrix's own `EO-DIR-YYYY-NNN-P`
// (matrix:90): written verbatim, no Execution Plan could ever be created.
// Mutation: drop the `#` from platform_execution_plan's pattern.
func TestEoPilotReferencePatternsRenderAndRefuse(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	// A plausible parent reference per parent-derived type, in the shape the
	// parent's own pattern renders.
	parents := map[string]string{
		platformExecutionPlanTypeKey: "EO-DIR-2026-001",
		platformStageTypeKey:         "EO-DIR-2026-001-P1",
		platformAssignmentTypeKey:    "EO-DIR-2026-001",
		platformObjectionTypeKey:     "DRF-2026-001",
		platformReferralTypeKey:      "IN-2026-0001",
	}
	for _, key := range platformPilotTypeKeys {
		t.Run(key, func(t *testing.T) {
			ty := platformRootType(t, db, key)
			if err := platformPatternRenders(ty.ReferencePattern, parents[key]); err != nil {
				t.Errorf("pattern %q cannot be rendered, so no record of this type can ever be created: %v", ty.ReferencePattern, err)
			}
			if ty.ReferenceMode == models.PlatformReferenceModeParent {
				// The refusal that stands in for `parent_ticket`'s
				// requiredness on these types: a parent-derived record cannot
				// be numbered without a parent, so it cannot be created.
				if err := platformPatternRenders(ty.ReferencePattern, ""); err == nil {
					t.Error("the pattern renders with no parent reference, so a parentless record of a parent-derived type would be created")
				}
				// And a parent of the wrong depth is refused too.
				if err := platformPatternRenders(ty.ReferencePattern, parents[key]+"-X9"); err == nil {
					t.Error("the pattern renders against a parent one level too deep")
				}
			} else if _, isChild := platformOwnSequenceChildTypes[key]; isChild {
				// The other side of platformEngineKeyDecisions' Task entry: an
				// own-sequence child numbers cleanly with NO parent, so
				// nothing in the engine refuses a parentless one. Recorded as
				// a gap, pinned here so it cannot be closed silently or
				// quietly worsen.
				if err := platformPatternRenders(ty.ReferencePattern, ""); err != nil {
					t.Errorf("an own-sequence type failed to render without a parent: %v", err)
				}
			}
		})
	}
	// The Assignment pattern counts the DIRECTIVE's segments, while the matrix
	// says an Assignment may be "sub of Execution Plan, or of Directive
	// directly". That is not a tension: the engine resolves the reference
	// against the nearest ancestor whose reference the pattern can render
	// against (services.platformRecordService.resolveParentReference), so a plan
	// parent is walked past to the directive. What is pinned here is the
	// premise that makes the walk necessary and sufficient: the pattern
	// renders against the directive's reference and not against the plan's.
	// The service-level behaviour is pinned in services' TestAllocateReference_*.
	t.Run("an Assignment pattern renders against the Directive's reference, not the plan's", func(t *testing.T) {
		ty := platformRootType(t, db, platformAssignmentTypeKey)
		if err := platformPatternRenders(ty.ReferencePattern, "EO-DIR-2026-001"); err != nil {
			t.Errorf("the pattern must render against a directive reference: %v", err)
		}
		if err := platformPatternRenders(ty.ReferencePattern, "EO-DIR-2026-001-P1"); err == nil {
			t.Error("it rendered against a plan's reference; the ancestor walk would then never be reached for a plan parent")
		}
	})
}

// Every row of each child type's own matrix table is seeded, under the ENGINE
// spelling, and nothing else is — with two recorded exceptions: a key the
// registry records as deliberately unseeded, and a narrowing of an inherited
// key.
// Mutation: delete any field from any spec in platformPilotChildTypes.
func TestEoChildTypeFieldsMatchTheMatrix(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	matrix := platformReadFieldMatrix(t)

	// The escape below is the keys each spec actually lists in `narrowed:`,
	// NOT every inherited key. Excusing the whole inherited seventeen would
	// mean a spurious own definition keyed `priority` or `source` — a
	// hand-written shadow of an inherited row, which is what `narrowed:`
	// exists to prevent — was reported by nothing.
	narrowedBySpec := map[string]bool{}
	for _, spec := range platformPilotChildTypes {
		for _, n := range spec.narrowed {
			key, _, _ := platformMatrixKey(n.matrixKey)
			narrowedBySpec[spec.key+"."+key] = true
		}
	}
	// A renamed cell is skipped from `want` under its matrix spelling, so its
	// ENGINE spelling must be allowed here — that is the whole point of the
	// rename. The registry's own test checks the field itself.
	for _, d := range platformEngineKeyDecisions {
		narrowedBySpec[d.TypeKey+"."+d.EngineKey] = true
	}
	for _, typeKey := range platformPilotChildTypeKeys() {
		if typeKey == platformStageTypeKey {
			continue // no matrix section; platformStageMatrixFields holds it
		}
		t.Run(typeKey, func(t *testing.T) {
			rows := matrix[platformMatrixSections[typeKey]]
			if len(rows) == 0 {
				t.Fatalf("no matrix rows parsed for %q", typeKey)
			}
			renamed := map[string]bool{}
			for _, d := range platformEngineKeyDecisions {
				renamed[d.TypeKey+"."+d.MatrixKey] = true
			}
			want := map[string]bool{}
			for _, r := range rows {
				if platformMatrixFieldIsNotSeeded(typeKey, r.Key) {
					continue
				}
				if renamed[typeKey+"."+r.Key] {
					// A column-backed cell is declared as its COLUMN, which
					// may or may not need a narrowing of its own (the base's
					// definition sometimes already says what the matrix
					// wants). TestEoEngineKeyDecisionsAreDeclaredAsTheEngineSpellsThem
					// checks the effective field for every one of them, which
					// is the question that matters; checking for a row ON
					// THIS TYPE would force a redundant override.
					continue
				}
				key, _, managed := platformMatrixKey(r.Key)
				if managed {
					continue
				}
				want[key] = true
			}
			got := map[string]bool{}
			for _, d := range platformOwnFieldDefs(t, db, typeKey) {
				got[d.Key] = true
			}
			for k := range want {
				if !got[k] {
					t.Errorf("field %q is in the matrix for this type but not seeded on it", k)
				}
			}
			for k := range got {
				if !want[k] && !narrowedBySpec[typeKey+"."+k] {
					t.Errorf("field %q is seeded but is neither in the matrix for this type nor listed in its `narrowed:`", k)
				}
			}
		})
	}

	// The registry's claim, checked against the database: a row recorded as
	// deliberately unseeded really is absent, and really is in the matrix.
	t.Run("the unseeded rows are recorded and absent", func(t *testing.T) {
		if len(platformMatrixFieldsNotSeeded) == 0 {
			t.Fatal("the registry is empty; the loop below proves nothing")
		}
		for _, e := range platformMatrixFieldsNotSeeded {
			if strings.TrimSpace(e.Why) == "" || strings.TrimSpace(e.Instead) == "" {
				t.Errorf("%s.%s is recorded as unseeded without saying why or what carries it instead", e.TypeKey, e.MatrixKey)
			}
			inMatrix := false
			for _, r := range matrix[platformMatrixSections[e.TypeKey]] {
				if r.Key == e.MatrixKey {
					inMatrix = true
				}
			}
			if !inMatrix {
				t.Errorf("%s.%s is recorded as deliberately unseeded, but the matrix has no such row for that type", e.TypeKey, e.MatrixKey)
			}
			key, _, _ := platformMatrixKey(e.MatrixKey)
			for _, d := range platformOwnFieldDefs(t, db, e.TypeKey) {
				if d.Key == key {
					t.Errorf("%s.%s is recorded as deliberately unseeded and is seeded anyway", e.TypeKey, e.MatrixKey)
				}
			}
		}
	})
}

// Addendum 1, generalised. A matrix cell whose value an engine mechanism
// writes to a COLUMN must be declared as that column's key, not as its matrix
// spelling — otherwise the clerk reads an empty values-bag field beside a
// column the engine has already written, and nothing reports the difference.
// Mutation: delete the `"deadline": {"due_date", true, false}` entry from
// platformMatrixKeys (the Referral's deadline then becomes a values-bag field of its
// own and the narrowing disappears).
func TestEoEngineKeyDecisionsAreDeclaredAsTheEngineSpellsThem(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	if len(platformEngineKeyDecisions) == 0 {
		t.Fatal("the registry is empty")
	}
	seen := map[string]bool{}
	for _, d := range platformEngineKeyDecisions {
		id := d.TypeKey + "." + d.MatrixKey
		if seen[id] {
			t.Errorf("two decisions for %s", id)
		}
		seen[id] = true
		t.Run(id, func(t *testing.T) {
			if strings.TrimSpace(d.Mechanism) == "" {
				t.Error("the decision does not name what writes the column")
			}
			if strings.TrimSpace(d.Why) == "" {
				t.Error("the decision does not say why")
			}
			// The key map must agree that this matrix key IS that column.
			key, isColumn, managed := platformMatrixKey(d.MatrixKey)
			if managed {
				t.Fatalf("%q is engine-managed; no type may declare it at all", d.MatrixKey)
			}
			// The registry and the key map must agree about WHERE the value
			// lives, in both directions: a column entry marked values-bag
			// would excuse the naive sweep for a field that really is
			// inherited, and a values-bag entry marked column would reinstate
			// exactly the column-only blindness that let the §7.11 visibility
			// control through.
			if isColumn != d.IsColumn {
				t.Errorf("platformMatrixKey says is_column=%v for %q; the decision says %v", isColumn, d.MatrixKey, d.IsColumn)
			}
			if key != d.EngineKey {
				t.Errorf("platformMatrixKey maps %q to %q; the decision says %q", d.MatrixKey, key, d.EngineKey)
			}
			// And no values-bag field is seeded under the MATRIX spelling:
			// that is the failure itself, not a near miss.
			for _, f := range platformOwnFieldDefs(t, db, d.TypeKey) {
				if f.Key == d.MatrixKey && d.MatrixKey != d.EngineKey {
					t.Errorf("a field keyed %q is seeded beside the column %q; one of the two is always empty", d.MatrixKey, d.EngineKey)
				}
			}
			got := platformEffectiveField(t, db, d.TypeKey, d.MatrixKey)
			if got.Key != d.EngineKey {
				t.Errorf("the effective field is keyed %q, want the column %q", got.Key, d.EngineKey)
			}
			if got.RequiredMode != d.SeededMode {
				t.Errorf("required_mode = %q, the decision says %q", got.RequiredMode, d.SeededMode)
			}
			if got.Provenance != d.SeededProvenance {
				t.Errorf("provenance = %q, the decision says %q", got.Provenance, d.SeededProvenance)
			}
		})
	}

	// The Referral's deadline is the one that cost Task A2 a fix round, so it
	// is pinned by name as well as by the registry: provenance `auto` is what
	// stops a clerk typing a deadline the matrix says is "not typed", and
	// `never` is what stops the form demanding one.
	t.Run("the Referral's deadline is the inherited due_date column", func(t *testing.T) {
		got := platformEffectiveField(t, db, platformReferralTypeKey, "deadline")
		base := platformEffectiveField(t, db, platformBaseTypeKey, "due_date")
		if got.Key != "due_date" {
			t.Fatalf("key = %q, want due_date", got.Key)
		}
		if got.ID == base.ID {
			t.Error("the Referral does not redefine due_date at all, so it carries the base's label rather than the matrix's")
		}
		if got.Kind != base.Kind {
			t.Errorf("kind = %q, want the inherited %q: a narrowing copies the base definition", got.Kind, base.Kind)
		}
		if got.Provenance == base.Provenance {
			t.Errorf("provenance is still %q; the matrix marks this field Derived and \"not typed\"", got.Provenance)
		}
		if got.Label != "Deadline" {
			t.Errorf("label = %q, want the matrix's %q", got.Label, "Deadline")
		}
	})
}

// A derived field's formula names a record type and a field by KEY, through
// the env key services.platformAddChildAggregates publishes
// (children_<type>_<aggregate>_<field>). Nothing resolves those keys until a
// record is saved, and a formula naming a type or field that does not exist
// resolves to nothing for ever — reported as waiting on data, or, for a
// missing TYPE, as broken configuration on every save. Both roll-ups in the
// pilot are checked here against the seeded types.
// Mutation: rename the stage type's `weeks` field to `duration_weeks`, or
// change platform_execution_plan's recompute_on type to "execution_plan_stage".
func TestEoDerivedRollUpsNameASeededTypeAndField(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	numeric := map[string]bool{
		models.PlatformKindNumber: true, models.PlatformKindPercent: true,
	}
	var defs []models.PlatformFieldDef
	if err := db.Where("provenance = ?", models.PlatformProvenanceDerived).Find(&defs).Error; err != nil {
		t.Fatal(err)
	}
	if len(defs) < 2 {
		t.Fatalf("%d derived fields seeded; the pilot has at least the Directive's completion_rate and the plan's total_weeks", len(defs))
	}
	checked := 0
	for _, d := range defs {
		var deps []struct {
			Scope      string   `json:"scope"`
			Type       string   `json:"type"`
			Field      string   `json:"field"`
			Aggregates []string `json:"aggregates"`
		}
		if err := json.Unmarshal(d.RecomputeOn, &deps); err != nil {
			t.Errorf("%s: recompute_on is not a dependency list: %v", d.Key, err)
			continue
		}
		if len(deps) == 0 {
			t.Errorf("%s is derived and declares no dependency, so nothing ever recomputes it", d.Key)
			continue
		}
		for _, dep := range deps {
			if dep.Scope != "child" {
				continue
			}
			checked++
			t.Run(d.Key+" over "+dep.Type, func(t *testing.T) {
				child := platformRootType(t, db, dep.Type) // fatal if not seeded
				var target models.PlatformFieldDef
				if err := db.Where("record_type_id = ? AND key = ?", child.ID, dep.Field).
					Limit(1).Find(&target).Error; err != nil {
					t.Fatal(err)
				}
				if target.ID == uuid.Nil {
					t.Fatalf("record type %q declares no field %q, so the aggregate key is never published and the roll-up resolves to nothing for ever", dep.Type, dep.Field)
				}
				if !numeric[target.Kind] {
					t.Errorf("%s.%s is of kind %q; a child aggregate skips children with no NUMERIC value, so a non-numeric field aggregates to nothing", dep.Type, dep.Field, target.Kind)
				}
				for _, a := range dep.Aggregates {
					want := "children_" + dep.Type + "_" + a + "_" + dep.Field
					if !strings.Contains(d.Formula, want) {
						t.Errorf("the dependency publishes %q and the formula %q never names it", want, d.Formula)
					}
				}
			})
		}
	}
	if checked < 2 {
		t.Errorf("checked %d child roll-ups, want at least 2 (the Directive's completion_rate over assignments, the plan's total_weeks over stages)", checked)
	}
}

// A link field says which record type it points at. NOTHING IN THE ENGINE
// READS THAT CONFIG TODAY — the rule that actually permits or refuses a link
// is models.PlatformLinkType's TargetTypeIDs, which Task A4 seeds — so the only
// property that can be asserted here is the one that would be silently false:
// that the type a link field names exists. A dangling key is a target the
// designer offers and nothing can resolve.
// Mutation: change `from_stage`'s target_type_key to "platform_plan_stage".
func TestEoLinkFieldTargetsNameASeededType(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	seededTypes := map[string]bool{}
	var all []models.PlatformRecordType
	if err := db.Find(&all).Error; err != nil {
		t.Fatal(err)
	}
	for _, ty := range all {
		seededTypes[ty.Key] = true
	}

	named := 0
	for _, typeKey := range platformPilotTypeKeys {
		for _, d := range platformOwnFieldDefs(t, db, typeKey) {
			if d.Kind != models.PlatformKindLink && d.Kind != models.PlatformKindMultiLink {
				continue
			}
			var cfg struct {
				TargetTypeKey string `json:"target_type_key"`
			}
			if err := json.Unmarshal(d.Config, &cfg); err != nil {
				t.Errorf("%s.%s: config: %v", typeKey, d.Key, err)
				continue
			}
			if cfg.TargetTypeKey == "" {
				continue // no claim made; nothing to check
			}
			named++
			if !seededTypes[cfg.TargetTypeKey] {
				t.Errorf("%s.%s points at record type %q, which is not seeded", typeKey, d.Key, cfg.TargetTypeKey)
			}
		}
	}
	// The link the eleventh type exists for must be one of them: without it
	// the whole reason for seeding Execution Plan Stage is unexpressed.
	t.Run("Assignment.from_stage points at the stage type", func(t *testing.T) {
		var cfg struct {
			TargetTypeKey string `json:"target_type_key"`
		}
		for _, d := range platformOwnFieldDefs(t, db, platformAssignmentTypeKey) {
			if d.Key == "from_stage" {
				if err := json.Unmarshal(d.Config, &cfg); err != nil {
					t.Fatal(err)
				}
			}
		}
		if cfg.TargetTypeKey != platformStageTypeKey {
			t.Errorf("from_stage points at %q, want %q — `Link (plan stage)` is why the stage is a record type at all", cfg.TargetTypeKey, platformStageTypeKey)
		}
	})
	if named < 4 {
		t.Errorf("%d link fields name a target type; the pilot's children seed four (supersedes twice, from_stage, parent_referral)", named)
	}
}

// The matrix's fifth Required value, "Yes at closure", is required_at_state —
// and the states are Task A5's. This pins what is true meanwhile: the fields
// are at_state with NO state ids, which requires them at no state at all, and
// the operation A5 calls fails closed.
// Mutation: make platformRequireAtClosureState return nil without updating, or drop
// one entry from platformAtClosureFields.
func TestEoAtClosureFieldsAwaitTheirState(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	matrix := platformReadFieldMatrix(t)
	// Read the set from the client's document rather than trusting the Go
	// list: a "Yes at closure" cell with no entry would otherwise be seeded
	// `always` and demand closing evidence at creation.
	wanted := map[string]bool{}
	for _, typeKey := range platformPilotTypeKeys {
		for _, r := range matrix[platformMatrixSections[typeKey]] {
			if r.Required == "Yes at closure" {
				wanted[typeKey+"."+r.Key] = true
			}
		}
	}
	if len(wanted) != 2 {
		t.Fatalf("the matrix yields %d \"Yes at closure\" cells across the pilot's types, want 2: %v", len(wanted), wanted)
	}
	declared := map[string]bool{}
	for _, f := range platformAtClosureFields {
		declared[f.TypeKey+"."+f.FieldKey] = true
	}
	for id := range wanted {
		if !declared[id] {
			t.Errorf("the matrix marks %s \"Yes at closure\" and platformAtClosureFields does not name it", id)
		}
	}
	for id := range declared {
		if !wanted[id] {
			t.Errorf("%s is named as at-closure and the matrix does not mark it so", id)
		}
	}

	for _, f := range platformAtClosureFields {
		def := platformEffectiveField(t, db, f.TypeKey, f.FieldKey)
		// TASK B2's ADDENDUM. Both of these hold Documenta file ids, so both
		// are relaxed to `never`: an at-closure demand no client can satisfy
		// does not protect the closure, it deadlocks it. THE STATE POINTER
		// BELOW IS DELIBERATELY STILL CHECKED — the step leaves
		// required_at_state_ids intact, the engine ignores it while the mode
		// is `never`, and it is what makes restoring the mode restore a
		// working control rather than an unarmed one.
		wantMode := models.PlatformRequiredAtState
		if platformIsRelaxedUntilDocumenta(f.TypeKey, f.FieldKey) {
			wantMode = models.PlatformRequiredNever
		}
		if def.RequiredMode != wantMode {
			t.Errorf("%s.%s required_mode = %q, want %q", f.TypeKey, f.FieldKey, def.RequiredMode, wantMode)
		}
		// TASK A5 HAS NOW POINTED THEM AT A STATE, and the empty list this
		// test used to assert is the thing that is gone. The original
		// paragraph read "already names states … Task A5 owns the workflow";
		// the state ids themselves are checked against the seeded terminal
		// state by TestEoClosureArtefactsNameTheirTypesTerminalState, which
		// is the test that would fail if the arming were removed.
		if s := strings.TrimSpace(string(def.RequiredAtStateIDs)); s == "" || s == "[]" || s == "null" {
			t.Errorf("%s.%s names NO state: ValidateRecordValues reads that as \"required at no state\", so the matrix's \"Yes at closure\" is enforced by nobody", f.TypeKey, f.FieldKey)
		}
	}

	closing := uuid.New()
	if err := platformRequireAtClosureState(db, platformAssignmentTypeKey, closing); err != nil {
		t.Fatalf("require the at-closure fields: %v", err)
	}
	def := platformEffectiveField(t, db, platformAssignmentTypeKey, "evidence")
	var ids []uuid.UUID
	if err := json.Unmarshal(def.RequiredAtStateIDs, &ids); err != nil {
		t.Fatalf("required_at_state_ids: %v", err)
	}
	if len(ids) != 1 || ids[0] != closing {
		t.Errorf("required_at_state_ids = %v, want [%v]", ids, closing)
	}
	// The other type is untouched: an operation that updated every at-closure
	// field everywhere would be a different, and wrong, operation. The Task's
	// evidence still names the state the SEED gave it, which is its own
	// workflow's terminal state and not the id above.
	other := platformEffectiveField(t, db, platformTaskTypeKey, "evidence")
	var otherIDs []uuid.UUID
	if err := json.Unmarshal(other.RequiredAtStateIDs, &otherIDs); err != nil {
		t.Fatalf("the Task's required_at_state_ids: %v", err)
	}
	if len(otherIDs) != 1 || otherIDs[0] == closing {
		t.Errorf("the Task's evidence names %v; a call naming the Assignment must not have touched it", otherIDs)
	}

	// Fails closed on both halves.
	if err := platformRequireAtClosureState(db, platformAssignmentTypeKey, uuid.Nil); err == nil {
		t.Error("the nil state was accepted; it would require nothing and report success")
	}
	// A type with NO closure artefact at all: neither a matrix "Yes at
	// closure" cell nor a "Yes" row Task A5 resolved as one.
	if err := platformRequireAtClosureState(db, platformObjectionTypeKey, closing); err == nil {
		t.Error("a type with no closure artefact was accepted")
	}
}

// platformSeedPilotTypes' own refusals, which platformPilotFieldDefs cannot make because
// they are about the TYPE rather than its fields. Each is a configuration that
// would be accepted silently and then misnumber every record of the type —
// and models.ValidateTypeEdit refuses to change a prefix or pattern once
// records exist, which after that takes a §7.14 confirmed destructive edit
// with a stated backfill rule. (A reference MODE is not one of §7.14's
// guarded attributes at all, so nothing refuses changing it.)
// Mutation: delete either guard at the top of platformSeedPilotTypes.
func TestEoSeedRefusesAnIncoherentTypeSpec(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	base, baseFields, err := platformPilotBase(db)
	if err != nil {
		t.Fatalf("read the base type: %v", err)
	}

	tests := []struct {
		name string
		spec platformPilotTypeSpec
	}{
		{"no reference mode at all", platformPilotTypeSpec{
			key: "platform_probe_no_mode", name: "Probe", prefix: "PRB", pattern: "PRB-YYYY-NNN"}},
		{"an unknown reference mode", platformPilotTypeSpec{
			key: "platform_probe_bad_mode", name: "Probe", mode: "inherited",
			prefix: "PRB", pattern: "PRB-YYYY-NNN"}},
		{"a parent-derived type carrying a prefix", platformPilotTypeSpec{
			key: "platform_probe_prefixed_child", name: "Probe", mode: models.PlatformReferenceModeParent,
			prefix: "PRB", pattern: "EO-DIR-YYYY-NNN-Z#"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := db.Transaction(func(tx *gorm.DB) error {
				return platformSeedPilotTypes(tx, []platformPilotTypeSpec{tc.spec}, base, baseFields)
			})
			if err == nil {
				t.Error("accepted")
			}
			var n int64
			if err := db.Model(&models.PlatformRecordType{}).Where("key = ?", tc.spec.key).Count(&n).Error; err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Error("the record type was created although the spec was refused")
			}
		})
	}

	// The control: a coherent spec of each mode IS accepted, so the guards
	// are not refusing everything. Rolled back, so it leaves nothing behind.
	for _, spec := range []platformPilotTypeSpec{
		{key: "platform_probe_own", name: "Probe", mode: models.PlatformReferenceModeOwn,
			prefix: "PRB", pattern: "PRB-YYYY-NNN"},
		{key: "platform_probe_child", name: "Probe", mode: models.PlatformReferenceModeParent,
			prefix: "", pattern: "EO-DIR-YYYY-NNN-Z#"},
	} {
		t.Run("accepts "+spec.key, func(t *testing.T) {
			errSentinel := fmt.Errorf("rollback")
			err := db.Transaction(func(tx *gorm.DB) error {
				if err := platformSeedPilotTypes(tx, []platformPilotTypeSpec{spec}, base, baseFields); err != nil {
					return err
				}
				return errSentinel
			})
			if err != errSentinel {
				t.Errorf("a coherent spec was refused: %v", err)
			}
		})
	}
}

// ── Task A3 fix round 1 ─────────────────────────────────────────────────────

// A type-specific rename in platformMatrixKeys is keyed by the MATRIX SPELLING
// alone, so it applies to every type that uses that word. Each of the five
// occurs exactly once in the client's document today — but `deadline`,
// `visibility` and `standing` are generic words, and a later CFF type meaning
// something else by one of them would be folded into the engine key of this
// one, silently, with the field it actually wanted never seeded.
//
// This is the cheap half of the fix: prove the premise the key map rests on.
// The expensive half — keying renames by (type, matrix key) — is not worth its
// weight while the premise holds, and this test is what tells the next task
// when it stops holding.
// Mutation: add `"standing": {"state_id", true, true}` to platformMatrixKeys
// (`standing` occurs in Decision Record and would then need a type scope), or
// re-spell any OTHER matrix section's row as one of the renamed keys.
func TestEoTypeSpecificRenamesAreUnambiguousAcrossTheMatrix(t *testing.T) {
	m := platformReadFieldMatrix(t)

	// The renames are the entries whose engine key differs from the matrix
	// key; the inherited block's identical entries are not renames.
	renames := map[string]string{}
	for matrixKey, e := range platformMatrixKeys {
		if e.engineKey != matrixKey {
			renames[matrixKey] = e.engineKey
		}
	}
	// Fourteen: Task A1's six Global Constraints renames (classification,
	// owner_department, assigned_user, closed_on, created_by, parent_ticket),
	// the two engine-managed keys whose engine name differs (ticket_type,
	// state), and the six TYPE-SPECIFIC ones — A2's sender_deadline and A3's
	// deadline, decision_number, out_ref, source_study and visibility. The
	// count is the guard on this test: a rename added without being listed
	// below would otherwise be checked by nothing.
	if len(renames) != 14 {
		t.Fatalf("platformMatrixKeys holds %d renames, want 14: %v", len(renames), renames)
	}

	// Where each matrix key appears, by section.
	where := map[string][]string{}
	for section, rows := range m {
		if section == platformMatrixInheritedSection {
			continue // the inherited block is every type's, by definition
		}
		for _, r := range rows {
			where[r.Key] = append(where[r.Key], section)
		}
	}

	// Only the TYPE-SPECIFIC renames are at risk: the inherited six are
	// declared once in the inherited block and mean the same thing on every
	// type by construction.
	typeSpecific := []string{"sender_deadline", "deadline", "decision_number", "out_ref", "source_study", "visibility"}
	for _, key := range typeSpecific {
		t.Run(key, func(t *testing.T) {
			if _, ok := renames[key]; !ok {
				t.Fatalf("%q is not a rename in platformMatrixKeys; this list and the map disagree", key)
			}
			sections := where[key]
			sort.Strings(sections)
			if len(sections) == 0 {
				t.Fatalf("no section of the matrix has a %q row, so the rename applies to nothing", key)
			}
			if len(sections) > 1 {
				t.Errorf("%q appears in %v; the rename is keyed by matrix spelling alone, so every one of those types is folded onto the engine key %q — key the rename by (type, matrix key) before seeding any of them",
					key, sections, renames[key])
			}
		})
	}
}

// platformReferralVisibilityEnv is the environment services.platformOwnEnv builds for a
// derived field: the record's own values. The formula on `visible_to` must
// RESOLVE against it — platformformula treats an identifier absent from the env as a
// hard error, so a formula naming a field the type does not have would fail at
// the first referral rather than here.
//
// It cannot call RecomputeDerived: package services imports package database,
// so this package cannot import services. The evaluator is the same one
// (platformformula.New(0)), which is what RecomputeDerived itself uses.
func platformReferralVisibilityEnv(t *testing.T, db *gorm.DB, body string) map[string]any {
	t.Helper()
	env := map[string]any{}
	for _, d := range platformOwnFieldDefs(t, db, platformBaseTypeKey) {
		env[d.Key] = ""
	}
	for _, d := range platformOwnFieldDefs(t, db, platformReferralTypeKey) {
		if d.Provenance == models.PlatformProvenanceDerived {
			continue // platformOwnEnv deletes derived keys from the env
		}
		env[d.Key] = ""
	}
	env["referred_body"] = body
	return env
}

// THE CRITICAL FIX. §7.11 row-level visibility is live in the repository and
// reads ONE values key, repository.platformVisibleToKey = "visible_to". A Referral
// seeded under the matrix's own `visibility` would be a confidentiality
// control that looks configured and enforces nothing.
//
// This proves the control end to end against the REAL clause — the repository
// is importable from here, unlike package services — rather than proving the
// key is spelled right. It also proves the clause can refuse, so a passing
// first half is not a filter that lets everything through.
// Mutation: change the platformMatrixKeys entry to `"visibility": {"visibility",
// false, false}`, or drop it altogether.
func TestEoReferralVisibilityIsEnforcedByTheLiveClause(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	def := platformEffectiveField(t, db, platformReferralTypeKey, "visibility")
	if def.Key != "visible_to" {
		t.Fatalf("the field is keyed %q; repository.applyPlatformRecordVisibility reads %q and nothing else", def.Key, "visible_to")
	}
	if def.Provenance != models.PlatformProvenanceDerived || strings.TrimSpace(def.Formula) == "" {
		t.Fatalf("provenance %q / formula %q: nothing writes the key, so every referral is unrestricted",
			def.Provenance, def.Formula)
	}

	// THE SINGLE FACT THE WHOLE CONTROL RESTS ON, asserted where the control
	// is tested rather than only in the matrix sweep, which lives in another
	// test that never mentions visibility.
	//
	// services.platformEnvValue DROPS a blank string from the derive environment,
	// so a Referral saved with an empty `referred_body` does not evaluate the
	// formula to "" — it raises platformformula.ErrUnresolvedReference, the derived
	// key is left out of the result, and platformApplyDerived LOGS AND CARRIES ON
	// (it never blocks a save). The record is then stored with no visible_to
	// at all, and repository.applyPlatformRecordVisibility treats an absent key as
	// UNRESTRICTED. The derivation therefore FAILS OPEN, and
	// `referred_body` being required at creation is the only thing standing
	// between a blank body and a referral the whole organisation can read.
	//
	// Mutation: change `referred_body`'s `required:` in platformPilotChildTypes
	// from models.PlatformRequiredAlways to models.PlatformRequiredNever.
	if src := platformEffectiveField(t, db, platformReferralTypeKey, "referred_body"); src.RequiredMode != models.PlatformRequiredAlways {
		t.Errorf("referred_body is %q, want %q: the visibility key is derived from it and a blank body derives NOTHING, which the repository reads as unrestricted",
			src.RequiredMode, models.PlatformRequiredAlways)
	}

	// The formula resolves against the type's own values.
	referred, other := uuid.New(), uuid.New()
	got, err := platformformula.New(0).Eval(def.Formula, platformReferralVisibilityEnv(t, db, referred.String()))
	if err != nil {
		t.Fatalf("formula %q over a referral's own values: %v", def.Formula, err)
	}
	if got != referred.String() {
		t.Errorf("the formula computed %v, want the referred body %v", got, referred)
	}

	// And the live clause restricts a record carrying what it computes. The
	// records are written directly: the save pipeline lives in package
	// services, which cannot be imported here, and the question is what the
	// REPOSITORY does with a stored value.
	ty := platformRootType(t, db, platformReferralTypeKey)
	office := uuid.New()
	mk := func(ref string, values string) {
		t.Helper()
		rec := models.PlatformRecord{
			ID: uuid.New(), RecordTypeID: ty.ID, Reference: ref,
			SubjectAr: "x", Priority: "normal", Sensitivity: "public", Source: "correspondence",
			CreatedByID: office, Values: datatypes.JSON(values),
		}
		if err := db.Create(&rec).Error; err != nil {
			t.Fatalf("insert %s: %v", ref, err)
		}
	}
	mk("IN-2026-0001-R1", `{"`+def.Key+`":"`+referred.String()+`"}`)
	mk("IN-2026-0001-R2", `{"`+def.Key+`":"`+other.String()+`"}`)

	repo := repository.NewPlatformRecordRepository(db)
	list := func(f models.PlatformRecordFilter) []string {
		t.Helper()
		f.RecordTypeID = []string{ty.ID.String()}
		// §7.11's per-type gate is a SEPARATE clause and this test is about
		// the row-level one: the caller holds the type's view code
		// throughout, or the register would answer empty for every row below
		// and each assertion would pass for the wrong reason.
		f.PermissionCodes = []string{models.PlatformTypePermissionCode(ty.Key, models.PlatformTypePermissionView)}
		f.SortBy, f.SortDir = "reference", "asc"
		recs, _, err := repo.List(context.Background(), &f)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		out := make([]string, 0, len(recs))
		for _, r := range recs {
			out = append(out, r.Reference)
		}
		return out
	}

	tests := []struct {
		name   string
		filter models.PlatformRecordFilter
		want   []string
	}{
		{"the referred body sees its own referral and nothing more",
			models.PlatformRecordFilter{UserID: uuid.New(), VisibleToDepartmentIDs: []uuid.UUID{referred}},
			[]string{"IN-2026-0001-R1"}},
		{"another body sees neither of them",
			models.PlatformRecordFilter{UserID: uuid.New(), VisibleToDepartmentIDs: []uuid.UUID{uuid.New()}},
			nil},
		{"the Office that issued them sees both, to consolidate",
			models.PlatformRecordFilter{UserID: office},
			[]string{"IN-2026-0001-R1", "IN-2026-0001-R2"}},
		{"an admin sees both",
			models.PlatformRecordFilter{IsAdmin: true},
			[]string{"IN-2026-0001-R1", "IN-2026-0001-R2"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := list(tc.filter)
			if len(got) != len(tc.want) {
				t.Fatalf("saw %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("saw %v, want %v", got, tc.want)
					break
				}
			}
		})
	}

	// The control that makes the rows above mean something: the SAME records
	// stored under the matrix's spelling are visible to everyone, because the
	// clause reads a key that is then not there. This is the bug the fix
	// closes, reproduced.
	//
	// IT IS AN ATTRIBUTION, NOT A REVERT DETECTOR. Reverting the production
	// fix trips the t.Fatalf at the top of this function and the subtest
	// below never runs; what it proves is that the passing rows above are
	// caused by the KEY NAME and not by some other property of the records.
	t.Run("stored under the matrix spelling, nothing is restricted", func(t *testing.T) {
		mk("IN-2026-0002-R1", `{"visibility":"`+referred.String()+`"}`)
		got := list(models.PlatformRecordFilter{UserID: uuid.New(), VisibleToDepartmentIDs: []uuid.UUID{uuid.New()}})
		found := false
		for _, r := range got {
			if r == "IN-2026-0002-R1" {
				found = true
			}
		}
		if !found {
			t.Error("a record keyed `visibility` was restricted, so the engine does read that key after all and the rename is wrong")
		}
	})
}

// ── Task A4: the link types and the rules they carry ────────────────────────

// platformSeededLinkTypes reads every link type in the database, by key. Fixture.
func platformSeededLinkTypes(t *testing.T, db *gorm.DB) map[string]models.PlatformLinkType {
	t.Helper()
	var rows []models.PlatformLinkType
	if err := db.Order("key").Find(&rows).Error; err != nil {
		t.Fatalf("read the link types: %v", err)
	}
	out := make(map[string]models.PlatformLinkType, len(rows))
	for _, lt := range rows {
		out[lt.Key] = lt
	}
	return out
}

// platformLinkTypeIDs decodes a link type's jsonb endpoint list. It accepts both
// spellings services.platformTypeAllowed accepts — a bare JSON string and an array —
// so a test reading it cannot be fooled by the one the seed does not use.
func platformLinkTypeIDs(t *testing.T, what string, raw []byte) []string {
	t.Helper()
	if len(raw) == 0 {
		return nil
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return []string{single}
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("%s is neither a JSON string nor an array of strings: %s", what, raw)
	}
	return list
}

// platformReadMatrixProse is the paragraph under each `### Type` heading of the
// client's matrix — the sentences that state the GOVERNANCE RULES ("Blocks the
// parent from closing", "Blocks the raising step, not closure", "Deadline
// derived from the parent, not typed", "Closes the parent"). The field tables
// say nothing about any of them, so the prose is the authority for everything
// Task A4 seeds.
//
// It carries the same guard as the table parser: every section the pilot reads
// must yield a paragraph, and every paragraph must carry the "Reference `...`"
// the matrix ends each one with. A prose reader that quietly matched nothing
// would make every expectation below vacuously true, which is the failure this
// programme keeps shipping.
func platformReadMatrixProse(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(platformFieldMatrixPath)
	if err != nil {
		t.Fatalf("read the client field matrix: %v", err)
	}
	out := map[string]string{}
	section := ""
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if h := strings.TrimLeft(line, "#"); len(line)-len(h) == 3 {
			section = strings.TrimSpace(h)
			continue
		}
		if section == "" || line == "" || strings.HasPrefix(line, "|") {
			continue
		}
		if _, ok := out[section]; !ok {
			out[section] = line
		}
	}
	for _, section := range platformMatrixSections {
		prose, ok := out[section]
		if !ok || !strings.Contains(prose, "Reference `") {
			t.Fatalf("parsed no type paragraph under %q (got %q): the matrix's layout has changed and every rule read from its prose is now proving nothing", section, prose)
		}
	}
	return out
}

// platformLinkProseRules is what the client's own paragraph says about one sub type,
// read from the matrix rather than written out here.
type platformLinkProseRules struct {
	blocksClosure   bool
	blocksRaiseStep bool
	derivesDeadline bool
	closesTheParent bool
}

func platformLinkRulesFromProse(prose string) platformLinkProseRules {
	low := strings.ToLower(prose)
	return platformLinkProseRules{
		blocksClosure: strings.Contains(low, "blocks the parent from closing") ||
			strings.Contains(low, "blocks its parent from closing"),
		blocksRaiseStep: strings.Contains(low, "blocks the raising step, not closure"),
		derivesDeadline: strings.Contains(low, "deadline derived from the parent"),
		closesTheParent: strings.Contains(low, "closes the parent"),
	}
}

// THE RULE TEST. Every seeded link type is compared with the CLIENT'S OWN
// SENTENCE for its type, so a rule cannot be seeded that the matrix does not
// state and a stated rule cannot be left off.
//
// Mutation: set `blocksClosure: false` on platformReferralLinkKey's spec (the matrix
// says "Blocks the parent from closing"), or give platformObjectionLinkKey
// `blocksClosure: true` (the matrix says "not closure").
func TestEoLinkRulesMatchTheMatrixProse(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	seeded := platformSeededLinkTypes(t, db)
	prose := platformReadMatrixProse(t)

	for _, spec := range platformPilotLinkTypes {
		t.Run(spec.childTypeKey, func(t *testing.T) {
			lt, ok := seeded[spec.key]
			if !ok {
				t.Fatalf("link type %q was not seeded", spec.key)
			}
			// The stage type has no section in the client's document, so its
			// link type must carry NO rule: an unstated rule is invented
			// client policy. platformMatrixSections has no entry for it, and no
			// section is named "", so want is the zero value.
			want := platformLinkRulesFromProse(prose[platformMatrixSections[spec.childTypeKey]])

			if lt.BlocksParentClosure != want.blocksClosure {
				t.Errorf("blocks_parent_closure = %v, the matrix says %v: %q",
					lt.BlocksParentClosure, want.blocksClosure, prose[platformMatrixSections[spec.childTypeKey]])
			}
			if named := lt.BlocksParentTransitionKey != ""; named != want.blocksRaiseStep {
				t.Errorf("blocks_parent_transition_key = %q, the matrix names a blocked step: %v",
					lt.BlocksParentTransitionKey, want.blocksRaiseStep)
			}
			if lt.DeriveDeadlineFromParent != want.derivesDeadline {
				t.Errorf("derive_deadline_from_parent = %v, the matrix says %v",
					lt.DeriveDeadlineFromParent, want.derivesDeadline)
			}
			// "Closes the parent" is the opposite of blocking it: a child
			// that closes its parent cannot also hold it open.
			if want.closesTheParent && (lt.BlocksParentClosure || lt.BlocksParentTransitionKey != "") {
				t.Errorf("the matrix says this type CLOSES its parent, but the link type blocks it (closure %v, transition %q)",
					lt.BlocksParentClosure, lt.BlocksParentTransitionKey)
			}
		})
	}
}

// The two block semantics are DISTINCT rules (services.BlockingChildren asks
// one question or the other, never both), so the closure blockers must leave
// the transition key empty and the Objection must leave closure alone.
//
// This is the same statement as the prose test above made against the engine's
// two fields directly, written out so that a change to either is caught by a
// test naming the type rather than only by the parser.
//
// Mutation: in platformPilotLinkTypes, give platformObjectionLinkKey `blocksClosure: true`
// alongside its transition code — the seed refuses it, which is the point.
func TestEoBlockingLinkTypesCarryTheRightSemantic(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	seeded := platformSeededLinkTypes(t, db)

	tests := []struct {
		name       string
		key        string
		closure    bool
		transition string
	}{
		{"an execution plan blocks its directive from closing", platformExecutionPlanLinkKey, true, ""},
		{"an assignment blocks its parent from closing", platformAssignmentLinkKey, true, ""},
		{"a referral blocks its letter from closing", platformReferralLinkKey, true, ""},
		{"a task always blocks its parent from closing", platformTaskLinkKey, true, ""},
		{"an objection blocks the raising step, not closure", platformObjectionLinkKey, false, platformDraftRaiseToHETransitionCode},
		{"a decision record closes its parent, so it blocks nothing", platformDecisionLinkKey, false, ""},
		{"an outgoing reply closes its parent, so it blocks nothing", platformOutgoingLinkKey, false, ""},
		{"a plan stage carries no rule the client's document states", platformStageLinkKey, false, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lt, ok := seeded[tc.key]
			if !ok {
				t.Fatalf("link type %q was not seeded", tc.key)
			}
			if lt.BlocksParentClosure != tc.closure {
				t.Errorf("blocks_parent_closure = %v, want %v", lt.BlocksParentClosure, tc.closure)
			}
			if lt.BlocksParentTransitionKey != tc.transition {
				t.Errorf("blocks_parent_transition_key = %q, want %q", lt.BlocksParentTransitionKey, tc.transition)
			}
		})
	}
}

// Only the Referral derives a deadline, and it derives it with an offset: a
// derivation flag with a zero offset would copy the letter's own deadline onto
// every referral, which is not "counted back" from anything.
//
// That a Referral CREATED UNDER A LETTER actually receives the derived date is
// proved where the save pipeline lives, in
// services.TestEoPilotReferralUnderALetterInheritsItsDeadline: package
// database cannot import services (services imports database).
//
// Mutation: set `deriveDeadline: false` on platformReferralLinkKey's spec.
func TestEoReferralLinkDerivesItsDeadlineFromTheLetter(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	seeded := platformSeededLinkTypes(t, db)

	for key, lt := range seeded {
		derives := key == platformReferralLinkKey
		if lt.DeriveDeadlineFromParent != derives {
			t.Errorf("link type %q derive_deadline_from_parent = %v, want %v", key, lt.DeriveDeadlineFromParent, derives)
		}
		if !derives && lt.DeadlineOffsetDays != 0 {
			t.Errorf("link type %q carries an offset of %d days that nothing reads: services.DeriveDeadlineFromParent returns before it unless the flag is set",
				key, lt.DeadlineOffsetDays)
		}
	}
	if got := seeded[platformReferralLinkKey].DeadlineOffsetDays; got != platformReferralDeadlineOffsetDays || got <= 0 {
		t.Errorf("the referral deadline offset is %d days, want %d: a zero or negative offset is not a deadline counted BACK from the letter's",
			got, platformReferralDeadlineOffsetDays)
	}
}

// Mutation: write `cardinality: "one"` instead of models.PlatformCardinalityOne on
// any spec in platformPilotLinkTypes.
func TestEoLinkCardinalityIsNamed(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	for key, lt := range platformSeededLinkTypes(t, db) {
		if key == platformSmokeLinkTypeKey {
			continue // Plan 1's, removed by the pilot seed; not under test here
		}
		switch lt.Cardinality {
		case models.PlatformCardinalityOne, models.PlatformCardinalityMany:
		default:
			t.Errorf("link type %q has cardinality %q, which is neither %q nor %q: the spec enumerates no values, so a free-form spelling is one each consumer invents differently",
				key, lt.Cardinality, models.PlatformCardinalityOne, models.PlatformCardinalityMany)
		}
	}

	// The value test above cannot tell a named constant from a literal that
	// happens to spell it the same way, so the source is read: every
	// `cardinality:` in platformPilotLinkTypes must be a models.PlatformCardinality*
	// selector.
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "seed_platform_pilot.go", nil, 0)
	if err != nil {
		t.Fatalf("parse seed_platform_pilot.go: %v", err)
	}
	seen := 0
	ast.Inspect(file, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		if id, ok := kv.Key.(*ast.Ident); !ok || id.Name != "cardinality" {
			return true
		}
		seen++
		sel, ok := kv.Value.(*ast.SelectorExpr)
		if !ok || !strings.HasPrefix(sel.Sel.Name, "PlatformCardinality") {
			t.Errorf("a cardinality is written as %T rather than a models.PlatformCardinality* constant", kv.Value)
		}
		return true
	})
	if seen != len(platformPilotLinkTypes) {
		t.Errorf("read %d cardinality assignments from the source, %d link types are seeded", seen, len(platformPilotLinkTypes))
	}
}

// Addendum 1, the defect this task is most likely to ship: an endpoint list
// that permits NOTHING while looking correct. services.platformTypeAllowed returns
// false for an empty list and the column's DB default is '[]'::jsonb, so a
// link type seeded without endpoints refuses every link of its type.
//
// Mutation: drop `parentTypeKeys` from any spec in platformPilotLinkTypes.
func TestEoLinkEndpointsNameSeededTypes(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	seeded := platformSeededLinkTypes(t, db)

	byID := map[string]string{}
	for _, key := range platformPilotTypeKeys {
		byID[platformRootType(t, db, key).ID.String()] = key
	}

	for _, spec := range platformPilotLinkTypes {
		t.Run(spec.key, func(t *testing.T) {
			lt, ok := seeded[spec.key]
			if !ok {
				t.Fatalf("link type %q was not seeded", spec.key)
			}
			sources := platformLinkTypeIDs(t, "source_type_ids", lt.SourceTypeIDs)
			if len(sources) != 1 || byID[sources[0]] != spec.childTypeKey {
				t.Errorf("source types = %v, want exactly the id of %q", sources, spec.childTypeKey)
			}
			targets := platformLinkTypeIDs(t, "target_type_ids", lt.TargetTypeIDs)
			if len(targets) == 0 {
				t.Fatalf("target types are empty: services.platformTypeAllowed refuses EVERY target for an empty list, so this link type permits nothing")
			}
			for _, got := range targets {
				if got == platformAnyTargetType {
					continue
				}
				if _, ok := byID[got]; !ok {
					t.Errorf("target type %q is not a seeded pilot record type", got)
				}
			}
		})
	}
}

// A parent-derived type with no link type is UNCREATABLE: it must be created
// with a parent (services.RenderReference refuses to number it otherwise), and
// platformRecordService.Create refuses a parent given with no link type key. So the
// set of link types is not a matter of taste — one per sub type is what makes
// the eight seeded types usable at all.
//
// TASK A7 ALSO RESTS ON THE "EXACTLY ONE" HALF OF THIS, so do not weaken it to
// "at least one". Plan 1 deferred models.PlatformLinkType's DefaultParentLinkTypeKey
// because a client chooses ParentLinkTypeKey on the create request and could
// name a permitted-but-ruleless link type instead of the one carrying the
// derived deadline or the blocks_parent_closure. A7 answered that the pilot
// does not need the server-side default, and THIS TEST IS THE WHOLE REASON:
// with one link type per child type there is no second key to name, and
// services.ValidateLink refuses every other. A second link type on any pilot
// child type makes that default owed.
//
// Mutation: delete any entry from platformPilotLinkTypes.
func TestEoEveryPilotChildTypeHasOneParentLinkType(t *testing.T) {
	bySource := map[string][]string{}
	for _, spec := range platformPilotLinkTypes {
		bySource[spec.childTypeKey] = append(bySource[spec.childTypeKey], spec.key)
	}
	for _, key := range platformPilotChildTypeKeys() {
		got := bySource[key]
		if len(got) != 1 {
			t.Errorf("record type %q has %d parent link types (%v), want exactly 1: with none it cannot be created with a parent at all, and with two the create request chooses which rules apply",
				key, len(got), got)
		}
	}
	if len(platformPilotLinkTypes) != len(platformPilotChildTypeKeys()) {
		t.Errorf("%d link types for %d sub types", len(platformPilotLinkTypes), len(platformPilotChildTypeKeys()))
	}
}

// The polymorphic target is the literal string services.platformAnyType carries, and
// that constant is UNEXPORTED in a package this one cannot import — so the
// seed repeats the literal and this test is the only thing tying the two
// together. Renaming the sentinel on either side turns the universal Task's
// link type into one that permits nothing.
//
// Mutation: change platformAnyTargetType to "ANY" (or to "*").
func TestEoAnyTargetSentinelMatchesTheEngineConstant(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "../services/platform_links.go", nil, 0)
	if err != nil {
		t.Fatalf("parse services/platform_links.go: %v", err)
	}
	got := ""
	ast.Inspect(file, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "platformAnyType" || len(vs.Values) != 1 {
			return true
		}
		if lit, ok := vs.Values[0].(*ast.BasicLit); ok {
			got = strings.Trim(lit.Value, `"`)
		}
		return true
	})
	if got == "" {
		t.Fatalf("services.platformAnyType was not found; the sentinel the Task link type is seeded with is tied to nothing")
	}
	if got != platformAnyTargetType {
		t.Errorf("services.platformAnyType = %q, the seed writes %q: the universal Task's link type permits nothing", got, platformAnyTargetType)
	}
}

// The seed's own refusals, which are what stop an inert link type reaching the
// database. No DB: platformLinkTypeRow is pure.
//
// Mutation: delete any one of the guards in platformLinkTypeRow.
func TestEoLinkTypeRowRefusesAnIncoherentSpec(t *testing.T) {
	ids := map[string]uuid.UUID{}
	for _, key := range platformPilotTypeKeys {
		ids[key] = uuid.New()
	}
	ok := platformLinkTypeSpec{
		key: "platform_test_parent", label: "Parent", childTypeKey: platformTaskTypeKey,
		parentTypeKeys: []string{platformDirectiveTypeKey}, cardinality: models.PlatformCardinalityOne,
	}
	with := func(f func(*platformLinkTypeSpec)) platformLinkTypeSpec {
		s := ok
		s.parentTypeKeys = append([]string{}, ok.parentTypeKeys...)
		f(&s)
		return s
	}

	tests := []struct {
		name string
		spec platformLinkTypeSpec
		want string
	}{
		{"a free-form cardinality", with(func(s *platformLinkTypeSpec) { s.cardinality = "1" }), "cardinality"},
		{"no cardinality at all", with(func(s *platformLinkTypeSpec) { s.cardinality = "" }), "cardinality"},
		{"a child type that is not seeded", with(func(s *platformLinkTypeSpec) { s.childTypeKey = "platform_nonesuch" }), "platform_nonesuch"},
		{"a parent type that is not seeded", with(func(s *platformLinkTypeSpec) { s.parentTypeKeys = []string{"platform_nonesuch"} }), "platform_nonesuch"},
		{"no parent types, which permits nothing", with(func(s *platformLinkTypeSpec) { s.parentTypeKeys = nil }), "permits nothing"},
		{"a polymorphic SOURCE, which no matrix row asks for", with(func(s *platformLinkTypeSpec) { s.childTypeKey = platformAnyTargetType }), "source"},
		{"both block rules at once", with(func(s *platformLinkTypeSpec) {
			s.blocksClosure = true
			s.blocksTransitionCode = platformDraftRaiseToHETransitionCode
		}), "one or the other"},
		{"an offset nothing reads", with(func(s *platformLinkTypeSpec) { s.deadlineOffsetDays = 2 }), "offset"},
		{"a derivation with no offset", with(func(s *platformLinkTypeSpec) { s.deriveDeadline = true }), "offset"},
		// The shape the derive/offset equality lets through, and it INVERTS
		// the rule instead of breaking it: DeriveDeadlineFromParent subtracts
		// the offset, so a negative one makes the child due LATER than the
		// parent it was counted back from.
		{"a derivation that moves the deadline later", with(func(s *platformLinkTypeSpec) {
			s.deriveDeadline = true
			s.deadlineOffsetDays = -3
		}), "counted back"},
		{"an empty key", with(func(s *platformLinkTypeSpec) { s.key = "" }), "key"},
		{"no label", with(func(s *platformLinkTypeSpec) { s.label = "" }), "label"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := platformLinkTypeRow(tc.spec, ids)
			if err == nil {
				t.Fatalf("the seed accepted %+v", tc.spec)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}

	if _, err := platformLinkTypeRow(ok, ids); err != nil {
		t.Errorf("a coherent spec was refused: %v", err)
	}
}

// Every link type's rule is a reading of one sentence of the client's
// document, and the registry is where that reading is written down —
// including for the two types whose rule is "none" and the one type the
// document does not mention at all. Without it a missing rule and a
// deliberately absent one look identical.
//
// Mutation: delete any entry from platformLinkRuleDecisions, or change an entry's
// MatrixProse to a sentence the matrix does not contain.
func TestEoLinkRuleDecisionsCoverEverySeededLinkType(t *testing.T) {
	prose := platformReadMatrixProse(t)
	byKey := map[string]platformLinkRuleDecision{}
	for _, d := range platformLinkRuleDecisions {
		if _, dup := byKey[d.LinkKey]; dup {
			t.Errorf("two decisions for link type %q", d.LinkKey)
		}
		byKey[d.LinkKey] = d
	}
	for _, spec := range platformPilotLinkTypes {
		t.Run(spec.key, func(t *testing.T) {
			d, ok := byKey[spec.key]
			if !ok {
				t.Fatalf("link type %q carries no stated decision", spec.key)
			}
			if d.ChildTypeKey != spec.childTypeKey {
				t.Errorf("the decision names child type %q, the spec seeds %q", d.ChildTypeKey, spec.childTypeKey)
			}
			if strings.TrimSpace(d.Mechanism) == "" || strings.TrimSpace(d.Why) == "" {
				t.Errorf("the decision names no mechanism (%q) or no reason (%q)", d.Mechanism, d.Why)
			}
			section := platformMatrixSections[spec.childTypeKey]
			if section == "" {
				// The stage type: the matrix has no section for it, so the
				// decision must say so rather than quote a sentence.
				if d.MatrixProse != "" {
					t.Errorf("the decision quotes %q, but the client's matrix has no section for %q", d.MatrixProse, spec.childTypeKey)
				}
				return
			}
			if d.MatrixProse == "" {
				t.Fatalf("the decision quotes nothing from the matrix's %q paragraph", section)
			}
			if !strings.Contains(prose[section], d.MatrixProse) {
				t.Errorf("the decision quotes %q, which is not in the matrix's %q paragraph: %q", d.MatrixProse, section, prose[section])
			}
		})
	}
	if len(platformLinkRuleDecisions) != len(platformPilotLinkTypes) {
		t.Errorf("%d decisions for %d link types", len(platformLinkRuleDecisions), len(platformPilotLinkTypes))
	}
}

// The labels of the seeded link types await the client's Arabic exactly as the
// field labels do — and there is nowhere to record it: platform_link_types has no
// ar_untranslated column, so platformUntranslatedFields cannot see them. This test
// is the only place the obligation is visible, so it states the rule it can:
// no Arabic is invented.
//
// Mutation: write a real Arabic label into platformUntranslatedLinkLabel.
func TestEoLinkLabelsAwaitArabicSignOff(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	for _, spec := range platformPilotLinkTypes {
		lt := platformSeededLinkTypes(t, db)[spec.key]
		if lt.Label == "" || lt.LabelAr == "" {
			t.Errorf("link type %q has an empty label (%q/%q); it would render as a blank row", spec.key, lt.Label, lt.LabelAr)
		}
		if lt.LabelAr != lt.Label {
			t.Errorf("link type %q carries Arabic (%q) the client has not signed off; the English stands in until it does", spec.key, lt.LabelAr)
		}
	}
}

// THE TEST THAT FORCES TASK A5'S HAND.
//
// A link type that names a blocked transition is only a rule while some
// workflow HAS a transition under that code: services.checkBlockingChildren
// compares BlocksParentTransitionKey with transition.Code by string equality,
// so a transition seeded under any other code leaves the rule matching nothing
// — an objection raised, recorded, and silently ignored by the step it exists
// to hold up. Nothing in the engine reports that, because an unmatched key is
// not an error, just a comparison that never comes out true. Four documents
// telling A5 to use the constant are four documents A5 need not open; this is
// the one that fails.
//
// IT IS VACUOUS TODAY, DELIBERATELY: the pilot seed binds no workflow to any
// of its types (Task A5 seeds the workflows), so the inner loop runs zero
// times and A4 does not ship a red test for work it does not own.
//
// IT BECOMES BINDING THE MOMENT A5 BINDS A WORKFLOW to the Draft Decision
// Study, and it cannot lapse back: A5's own acceptance requires a workflow on
// every pilot type. The guard below is what stops it going vacuous for the
// OTHER reason — a link type set that no longer names a transition at all.
//
// Mutation (once A5 has run): seed the raise step under any code other than
// platformDraftRaiseToHETransitionCode. Today: delete blocksTransitionCode from
// platformObjectionLinkKey's spec, and the guard fires.
func TestEoBlockedTransitionNamesATransitionItsWorkflowHas(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	named := 0
	bound := 0
	for key, lt := range platformSeededLinkTypes(t, db) {
		if lt.BlocksParentTransitionKey == "" {
			continue
		}
		named++
		for _, raw := range platformLinkTypeIDs(t, "target_type_ids", lt.TargetTypeIDs) {
			if raw == platformAnyTargetType {
				// A polymorphic target names every type, so there is no one
				// workflow to check. No pilot link type is in this position;
				// if one ever is, the rule needs a different guard.
				continue
			}
			parentTypeID, err := uuid.Parse(raw)
			if err != nil {
				t.Fatalf("link type %q has the unparseable target %q", key, raw)
			}
			// The binding services.ResolveWorkflowForType reads, and only it:
			// workflows.record_type_id. The record type's own workflow_id is
			// the designer's copy of the same fact.
			var workflows []models.Workflow
			if err := db.Where("record_type_id = ? AND is_active = ?", parentTypeID, true).Find(&workflows).Error; err != nil {
				t.Fatalf("read the workflows bound to %s: %v", parentTypeID, err)
			}
			for _, wf := range workflows {
				bound++
				var codes []string
				if err := db.Model(&models.WorkflowTransition{}).
					Where("workflow_id = ? AND is_active = ?", wf.ID, true).
					Pluck("code", &codes).Error; err != nil {
					t.Fatalf("read the transitions of workflow %q: %v", wf.Code, err)
				}
				found := false
				for _, c := range codes {
					if c == lt.BlocksParentTransitionKey {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("link type %q blocks the transition %q, and the workflow %q bound to its parent type %s has no active transition with that code (it has %v): the rule matches nothing, an objection is raised and silently ignored, and the engine reports neither",
						key, lt.BlocksParentTransitionKey, wf.Code, parentTypeID, codes)
				}
			}
		}
	}
	// The guard against the other kind of vacuity: a link type set that names
	// no transition at all would make the loop above prove nothing.
	if named == 0 {
		t.Fatalf("no seeded link type names a blocked transition; platform_objection_parent is supposed to, and without it this test checks nothing")
	}
	if bound == 0 {
		t.Logf("vacuous as expected: %d link type(s) name a blocked transition and no workflow is bound to any of their parent types yet. Task A5 binds them, and this test becomes binding then.", named)
	}
}

// platformIsResolvedClosureArtefact reports whether Task A5 resolved this matrix
// "Yes" cell as required at closure instead of at creation.
func platformIsResolvedClosureArtefact(typeKey, matrixKey string) bool {
	for _, a := range platformClosureArtefacts {
		if a.TypeKey == typeKey && a.FieldKey == matrixKey {
			return true
		}
	}
	return false
}

// ── Task B2: the file fields are not required while Documenta is off ────────

// TestEoFileFieldsAreNotRequiredWithoutDocumenta is the task's first
// requirement: after the real seed, none of the registered file fields demands
// a value.
//
// THE PRODUCT FACT IT ENCODES. B1's upload route refuses with 503 and mints no
// id while PLATFORM_DOCUMENTA_ENABLED=false, which is the pilot's default. A field
// that is `always` and holds a file is therefore a demand no user can meet:
// the form asks for a document id and nothing in the running system can issue
// one, so the register cannot be created at all. The ruling is to relax the
// requirement rather than weaken B1 into minting stubs, because a register
// that stores a fake document reference is worse than one that does not
// require a document yet.
//
// IT GOES THROUGH seedPlatformPilot, not through the writer. A test that called
// platformRelaxFileRequirednessUntilDocumenta directly would pass with the step
// absent from platformPilotSteps, which is this programme's recurring defect: a
// seed step that is never reached, proved correct by a test that bypassed the
// gate.
//
// Mutation: delete the platformRelaxFileRequirednessStepKey entry from platformPilotSteps.
func TestEoFileFieldsAreNotRequiredWithoutDocumenta(t *testing.T) {
	if len(platformFileFieldsRelaxedUntilDocumenta) == 0 {
		t.Fatal("platformFileFieldsRelaxedUntilDocumenta is empty; this test would prove nothing")
	}
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	for _, r := range platformFileFieldsRelaxedUntilDocumenta {
		t.Run(r.TypeKey+"."+r.FieldKey, func(t *testing.T) {
			got := platformEffectiveField(t, db, r.TypeKey, r.FieldKey)
			switch got.Kind {
			case models.PlatformKindFile, models.PlatformKindMultiFile:
			default:
				t.Fatalf("the registry relaxes %q on %q, whose kind is %q; this step is only about fields that hold a Documenta file id",
					r.FieldKey, r.TypeKey, got.Kind)
			}
			wantMode := models.PlatformRequiredNever
			if platformIsMovedToState(r.TypeKey, r.FieldKey) {
				// Task B6: required after creation, never at it. The
				// positive assertions are in TestSeedPlatformPilot_CreateTimeFileFieldsAreRequiredAtAState.
				wantMode = models.PlatformRequiredAtState
			}
			if got.RequiredMode != wantMode {
				t.Errorf("required_mode is %q, want %q; while EO Documenta is disabled no file id can be minted, so a %q file field makes the register uncreatable",
					got.RequiredMode, wantMode, got.RequiredMode)
			}
		})
	}
}

// TestNoPilotFileFieldIsDemandedAtAll is the COMPLETENESS half, and the
// reason a one-shot step is safe here.
//
// The objection to a one-shot step is that it cannot reach a field definition
// created after it ran. The only two things that create one are a later seed
// step and an administrator in the type designer; the second is a deliberate
// choice this step must not undo, and the first is what this test catches. A
// twelfth record type with a demanded file field fails CI here, with the
// registry named, long before it reaches a pilot database.
//
// IT ASKS FOR ANYTHING THAT IS NOT `never`, not for the modes this task
// happened to find. The first draft asked for `always` and would have missed
// the two `at_state` evidence fields it was written beside — a requirement
// satisfied at a CLOSING TRANSITION is no more satisfiable than one satisfied
// at creation when no file id can be minted either way, and it fails worse:
// the record is created and then deadlocks. A query for the modes already
// known would miss the next one too, so it asks the complement.
//
// It asks the DATABASE, over every seeded type, rather than the spec tables,
// so a field that arrives by any route at all is in scope.
//
// Mutation: add a `file` field with any required mode but `never` to a pilot
// type spec without registering it.
func TestNoPilotFileFieldIsDemandedAtAll(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	type row struct {
		TypeKey      string
		Key          string
		Kind         string
		RequiredMode string
	}
	var rows []row
	err := db.Table("platform_field_defs AS f").
		Select("t.key AS type_key, f.key AS key, f.kind AS kind, f.required_mode AS required_mode").
		Joins("JOIN platform_record_types t ON t.id = f.record_type_id AND t.deleted_at IS NULL").
		// COALESCE: the column defaults to 'never' but a row written before
		// it existed carries NULL, which is the same thing and must not be
		// reported.
		Where("f.deleted_at IS NULL AND f.kind IN ? AND COALESCE(f.required_mode, ?) NOT IN ?",
			[]string{models.PlatformKindFile, models.PlatformKindMultiFile}, models.PlatformRequiredNever,
			[]string{"", models.PlatformRequiredNever}).
		Order("t.key, f.key").Scan(&rows).Error
	if err != nil {
		t.Fatalf("look for file fields that are still demanded: %v", err)
	}
	for _, r := range rows {
		// Task B6 demands THREE of its four on purpose, each at a named
		// non-terminal state of its own workflow (attachments at analysis,
		// draft_file at submitted, study_report at with_he) — not simply the
		// first state after creation. The fourth, platform_objection.proof, stays
		// `never`: that workflow runs raised -> closed with no non-terminal
		// state to hold the requirement. The client decided it and the boot
		// report says what it costs. They are asserted positively in
		// TestSeedPlatformPilot_CreateTimeFileFieldsAreRequiredAtAState.
		if platformIsMovedToState(r.TypeKey, r.Key) && r.RequiredMode == models.PlatformRequiredAtState {
			continue
		}
		t.Errorf("%s.%s is kind %q and required_mode %q: no upload route can mint a file id while EO Documenta is disabled, so nothing can satisfy it — at creation or at a closing transition. Register it in platformFileFieldsRelaxedUntilDocumenta or seed it `never`.",
			r.TypeKey, r.Key, r.Kind, r.RequiredMode)
	}
}

// TestEoFileRelaxationDoesNotRevertAnAdministratorsRetightening is the
// ADMINISTRATOR'S EDIT guard, and the reason this step is NOT convergent.
//
// The ruling says re-tightening is a configuration change through the type
// designer once the client's Documenta is connected — and ONLY WHILE THE
// TYPE AND EVERY TYPE BENEATH IT HOLD NO RECORDS. That qualifier is not
// decoration: models.ValidateTypeEdit refuses `never -> always` and
// `never -> at_state` outright once records exist, so after the first
// filing it takes §7.14's confirm_destructive block, naming the type, the
// field and the change, with a stated backfill rule (platformFileFieldsRelaxedUntilDocumenta
// has the whole of it, and it is the version to copy if this needs restating
// anywhere else). What matters HERE is only that whatever an administrator
// managed to re-tighten inside that window must survive the next boot. A
// convergent step gated on "any registered field is not `never`" would see
// that change as work to do and undo it on the very next boot, silently, which
// is a defect this programme has shipped twice. A one-shot step cannot: its
// applied row is written on the boot that ran it and nothing asks again.
//
// Mutation: mark the step `convergent: true` with a pending check that looks
// for a field that is not `never`.
func TestEoFileRelaxationDoesNotRevertAnAdministratorsRetightening(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	// EVERY ENTRY, EACH RESTORED TO ITS OWN MODE. Asking only about entry
	// [0] was not enough and that is measured, not assumed: with the step
	// made convergent and its pending check recognising `at_state` alone,
	// the single-field version PASSED while this one fails on both evidence
	// fields. A guard that covers one mode of a two-mode registry is a
	// guard with a hole exactly where the newer half lives.
	for _, r := range platformFileFieldsRelaxedUntilDocumenta {
		def := platformEffectiveField(t, db, r.TypeKey, r.FieldKey)
		if def.RequiredMode != models.PlatformRequiredNever && !platformIsMovedToState(r.TypeKey, r.FieldKey) {
			t.Fatalf("fixture error: %s.%s is %q after the seed, so there is nothing for an administrator to restore", r.TypeKey, r.FieldKey, def.RequiredMode)
		}
		// What an administrator does, by whatever route is open to them.
		if err := db.Model(&models.PlatformFieldDef{}).Where("id = ?", def.ID).
			Update("required_mode", r.From).Error; err != nil {
			t.Fatalf("restore %s.%s to %q: %v", r.TypeKey, r.FieldKey, r.From, err)
		}
	}

	for i := 0; i < 3; i++ {
		seedPlatformPilot(db)
	}

	for _, r := range platformFileFieldsRelaxedUntilDocumenta {
		again := platformEffectiveField(t, db, r.TypeKey, r.FieldKey)
		if again.RequiredMode != r.From {
			t.Errorf("after three more boots %s.%s is %q; an administrator set it to %q and the seed reverted it",
				r.TypeKey, r.FieldKey, again.RequiredMode, r.From)
		}
	}
}

// TestEoAStrandedFileFieldIsReportedOnEveryBoot is the complement of the
// step's WHERE clause.
//
// platformRelaxFileRequirednessUntilDocumenta deliberately SKIPS a field that has
// been moved off the mode the seed wrote — that is how an administrator's
// edit stays theirs. But the step is one-shot and logs the skip once, on the
// boot it happened, so a field left at some third mode (`conditional`, say)
// was stranded in total silence: still demanded, still unsatisfiable while
// Documenta is off, and absent from every report for ever because the report
// listed only fields that were already `never`.
//
// Mutation: drop the `demanded` arm of platformLogFileFieldsAwaitingDocumenta, or
// make it report only when Documenta is enabled.
func TestEoAStrandedFileFieldIsReportedOnEveryBoot(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	r := platformFileFieldsRelaxedUntilDocumenta[0]
	def := platformEffectiveField(t, db, r.TypeKey, r.FieldKey)
	// A mode that is neither `never` nor the one the step relaxes, which is
	// exactly the case the step walks past.
	if err := db.Model(&models.PlatformFieldDef{}).Where("id = ?", def.ID).
		Update("required_mode", models.PlatformRequiredConditional).Error; err != nil {
		t.Fatalf("strand %s.%s: %v", r.TypeKey, r.FieldKey, err)
	}

	out := platformCaptureSeed(t, db)
	if strings.Contains(out, "Applying the EO pilot configuration") {
		t.Fatalf("fixture error: this boot applied seed steps, so it is not the every-boot report under test.\n--- output ---\n%s", out)
	}
	if !strings.Contains(out, "STILL DEMANDED") {
		t.Errorf("a field stranded at %q is not reported; the step skipped it once and nothing mentions it again, so the register stays unusable in silence.\n--- output ---\n%s", models.PlatformRequiredConditional, out)
	}
	if !strings.Contains(out, r.TypeKey+"."+r.FieldKey) {
		t.Errorf("the report does not name %s.%s.\n--- output ---\n%s", r.TypeKey, r.FieldKey, out)
	}
}

// TestEoFileFieldReportSurvivesANullRequiredMode: required_mode is NULLABLE,
// and the report read it into a string. One NULL row made the whole handler
// error and return, so EVERY remaining field went unreported and the
// obligation line vanished entirely — a report that goes silent in the one
// state it exists to describe.
//
// Mutation: drop the COALESCE, or turn the per-field `continue` back into a
// `return`.
func TestEoFileFieldReportSurvivesANullRequiredMode(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	r := platformFileFieldsRelaxedUntilDocumenta[0]
	def := platformEffectiveField(t, db, r.TypeKey, r.FieldKey)
	if err := db.Exec("UPDATE platform_field_defs SET required_mode = NULL WHERE id = ?", def.ID).Error; err != nil {
		t.Fatalf("null the required_mode of %s.%s: %v", r.TypeKey, r.FieldKey, err)
	}

	out := platformCaptureSeed(t, db)
	if !strings.Contains(out, "file field(s) are optional while EO Documenta is disabled") {
		t.Errorf("one NULL required_mode silenced the whole obligation report.\n--- output ---\n%s", out)
	}
	// A NULL mode IS `never`, so the field is reported as relaxed like the
	// rest rather than dropped or counted as demanded.
	if !strings.Contains(out, r.TypeKey+"."+r.FieldKey+" (restore: "+r.From+")") {
		t.Errorf("the field whose mode is NULL is not listed as relaxed; NULL and `never` are the same state.\n--- output ---\n%s", out)
	}
	if strings.Contains(out, "STILL DEMANDED") {
		t.Errorf("a NULL required_mode is reported as demanded.\n--- output ---\n%s", out)
	}
}

// TestEoAMissingFileFieldIsReportedAsMissing: no row at all is NOT the same
// as a row whose mode is empty, and the first draft could not tell them
// apart — a deleted definition read back as "" and was reported as relaxed
// for ever, which is a field that does not exist described as working.
//
// Mutation: fold the `missing` arm into the `relaxed` one.
func TestEoAMissingFileFieldIsReportedAsMissing(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	r := platformFileFieldsRelaxedUntilDocumenta[0]
	def := platformEffectiveField(t, db, r.TypeKey, r.FieldKey)
	if err := db.Unscoped().Where("id = ?", def.ID).Delete(&models.PlatformFieldDef{}).Error; err != nil {
		t.Fatalf("remove %s.%s: %v", r.TypeKey, r.FieldKey, err)
	}

	out := platformCaptureSeed(t, db)
	if !strings.Contains(out, "have NO definition at all") {
		t.Errorf("a removed field definition is not reported as missing.\n--- output ---\n%s", out)
	}
	if strings.Contains(out, r.TypeKey+"."+r.FieldKey+" (restore: ") {
		t.Errorf("a removed field definition is listed among the relaxed ones, so a field that does not exist is described as working.\n--- output ---\n%s", out)
	}
}

// TestEoFileRelaxationReachesADatabaseSeededBeforeIt is the OTHER trap: a step
// whose gate can never open on the databases it was written for.
//
// Every pilot database in existence has already applied the type-seeding
// steps, so editing a field spec would change nothing there; the step is the
// only thing that reaches them. This test puts a fully seeded database back
// into the state the previous release left — the fields `always`, the step's
// applied row absent — and requires the ordinary boot path to notice and fix
// it. Nothing here calls the writer.
//
// Mutation: gate the step on anything other than its applied row, or seed the
// relaxation from the field specs instead of from a step.
func TestEoFileRelaxationReachesADatabaseSeededBeforeIt(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	for _, r := range platformFileFieldsRelaxedUntilDocumenta {
		def := platformEffectiveField(t, db, r.TypeKey, r.FieldKey)
		// Each field goes back to ITS OWN previous mode, not to a single
		// one: four were `always` and two `at_state`, and a step that only
		// recognised `always` would leave the two at-closure fields behind.
		if err := db.Model(&models.PlatformFieldDef{}).Where("id = ?", def.ID).
			Update("required_mode", r.From).Error; err != nil {
			t.Fatalf("put %s.%s back as the previous release left it: %v", r.TypeKey, r.FieldKey, err)
		}
	}
	if err := db.Where("key = ?", platformRelaxFileRequirednessStepKey).
		Delete(&models.PlatformSeedStep{}).Error; err != nil {
		t.Fatalf("remove the applied row of %q: %v", platformRelaxFileRequirednessStepKey, err)
	}

	open, err := platformPilotSeedNeeded(db)
	if err != nil {
		t.Fatalf("ask whether the seed is needed: %v", err)
	}
	if !open {
		t.Fatalf("the boot fast path stays SHUT on a database that has not applied %q, so the step can never run on any existing pilot database", platformRelaxFileRequirednessStepKey)
	}

	seedPlatformPilot(db)

	for _, r := range platformFileFieldsRelaxedUntilDocumenta {
		if got := platformEffectiveField(t, db, r.TypeKey, r.FieldKey); got.RequiredMode != models.PlatformRequiredNever {
			t.Errorf("%s.%s is still %q on a database seeded before the step existed", r.TypeKey, r.FieldKey, got.RequiredMode)
		}
	}
}

// TestEoRelaxedFileFieldsAreAnObligationOnceDocumentaIsEnabled is the line the
// operator needs and the one a naive implementation cannot fire.
//
// The relaxation is UNCONDITIONAL — the seed reads no runtime configuration —
// and nothing re-tightens a deployment that later connects Documenta. That is
// accepted, and it is exactly why the boot report must say so: with Documenta
// enabled the relaxed fields stop being a workaround and become a gap in the
// client's matrix that NO ORDINARY DESIGNER EDIT CAN CLOSE once the registers
// hold records, because models.ValidateTypeEdit refuses it; closing it then
// takes §7.14's confirmed destructive edit, with a stated backfill rule and an
// audit row. The line is the only standing notice of that, which is why it
// must fire on every boot.
//
// The disabled wording is covered on every boot by
// TestSeedPlatformPilotReportsOnEveryBoot, through platformObligationReportLines. This
// test covers the OTHER branch, which no test run with the default
// environment can reach.
//
// Mutation: drop the enabled arm of platformLogFileFieldsAwaitingDocumenta, or read
// the flag at package init instead of per boot.
func TestEoRelaxedFileFieldsAreAnObligationOnceDocumentaIsEnabled(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	t.Setenv("PLATFORM_DOCUMENTA_ENABLED", "true")
	out := platformCaptureSeed(t, db)
	if strings.Contains(out, "Applying the EO pilot configuration") {
		t.Fatalf("fixture error: this boot applied seed steps, so it is not the every-boot report under test.\n--- output ---\n%s", out)
	}
	const want = "EO Documenta is ENABLED"
	if !strings.Contains(out, want) {
		t.Errorf("a boot with PLATFORM_DOCUMENTA_ENABLED=true does not report %q, so nothing tells the operator that the file fields relaxed for the pilot are still optional.\n--- output ---\n%s", want, out)
	}
	for _, r := range platformFileFieldsRelaxedUntilDocumenta {
		if !strings.Contains(out, r.TypeKey+"."+r.FieldKey) {
			t.Errorf("the obligation line does not name %s.%s, so the operator is not told which field to re-tighten.\n--- output ---\n%s", r.TypeKey, r.FieldKey, out)
		}
	}
}

// ── Plan 3 fix wave: the inert Platform grants announce themselves ────────────────

// platformSeedTheRealPlatformRoles creates the Platform platform's module-level permissions and
// its roles FROM THE TABLES Seed itself reads (platformModulePermissions,
// platformSeededRoles). It is deliberately not a hand-written copy: a copy would
// keep passing after somebody granted head_of_office a per-type code, which
// is the one change the test below exists to notice.
//
// Roles platformPilotDB has already created (admin, executive_office) get the
// permissions APPENDED rather than being skipped, so that executive_office
// ends the fixture holding what it holds in production — its module codes
// from here and its per-type codes from the pilot seed.
func platformSeedTheRealPlatformRoles(t *testing.T, db *gorm.DB) {
	t.Helper()
	byCode := make(map[string]models.Permission, len(platformModulePermissions))
	for _, p := range platformModulePermissions {
		perm := p
		perm.IsActive = true
		if err := db.Where("code = ?", perm.Code).FirstOrCreate(&perm).Error; err != nil {
			t.Fatalf("create permission %q: %v", perm.Code, err)
		}
		byCode[perm.Code] = perm
	}
	for _, r := range platformSeededRoles {
		perms := make([]models.Permission, 0, len(r.perms))
		for _, code := range r.perms {
			p, ok := byCode[code]
			if !ok {
				t.Fatalf("role %q is seeded with %q, which is not in platformModulePermissions", r.code, code)
			}
			perms = append(perms, p)
		}
		var role models.Role
		err := db.Where("code = ?", r.code).First(&role).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			role = models.Role{Name: r.name, NameAr: r.nameAr, Code: r.code, Description: r.desc, DescriptionAr: r.descAr, IsSystem: true, IsActive: true, Permissions: perms}
			if err := db.Create(&role).Error; err != nil {
				t.Fatalf("create role %q: %v", r.code, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("read role %q: %v", r.code, err)
		}
		if err := db.Model(&role).Association("Permissions").Append(perms); err != nil {
			t.Fatalf("grant the module codes to %q: %v", r.code, err)
		}
	}
}

// platformRolesTheSeedLeavesWithoutTypeCodes derives, from the real tables, which
// seeded roles hold a module-level Platform permission and no per-type code after
// the seed: those that are neither in models.PlatformTypePermissionRoleCodes nor in
// platformProcessRoleRegisters (Task B5). Today that is platform_admin alone, by design.
func platformRolesTheSeedLeavesWithoutTypeCodes() []string {
	holdsTypeCodes := make(map[string]bool, len(models.PlatformTypePermissionRoleCodes))
	for _, c := range models.PlatformTypePermissionRoleCodes {
		holdsTypeCodes[c] = true
	}
	for _, g := range platformProcessRoleRegisters {
		holdsTypeCodes[g.roleCode] = true
	}
	module := make(map[string]bool, len(platformModulePermissions))
	for _, p := range platformModulePermissions {
		module[p.Code] = true
	}
	out := []string{}
	for _, r := range platformSeededRoles {
		if holdsTypeCodes[r.code] {
			continue
		}
		for _, code := range r.perms {
			if module[code] {
				out = append(out, r.code)
				break
			}
		}
	}
	return out
}

// TestPlatformBootReportNamesRolesWithNoPerTypeCodes is the Plan 3 fix wave's
// CRITICAL 2.
//
// Five seeded roles — head_of_office, public_relations, protocol,
// department_user and escalation_manager — hold eo:view, eo:update and
// eo:transition and no per-type code at all, and platform_admin holds eo:view and
// eo:types:manage on the same terms. Since Task A2 that means an empty
// register on every route and a 403 on every record, with nothing in the UI
// or the log to explain it: platformLogTypesWithNoLiveCodes cannot fire, because
// the codes exist and are merely ungranted.
//
// The seed does NOT grant anything to fix it — §7.11 names two roles and who
// else should see what is the client's decision. What it owes is that the
// state is not silent, and that is what this asserts.
//
// IT GOES THROUGH seedPlatformPilot, not through the reporter: a report that is
// written and never called is the defect this programme has shipped twice,
// and calling platformLogRolesWithNoTypeCodes directly could not see it.
//
// Mutation that makes it fail: drop the platformLogRolesWithNoTypeCodes call from
// platformReportPilotObligations, or move it back under seedPlatformPilot's `!needed`
// return.
func TestPlatformBootReportNamesRolesWithNoPerTypeCodes(t *testing.T) {
	db := platformPilotDB(t)
	platformSeedTheRealPlatformRoles(t, db)
	platformSeedWorkflowsViewPermission(t, db)
	seedPlatformPilot(db)

	want := platformRolesTheSeedLeavesWithoutTypeCodes()
	if len(want) != 1 || want[0] != "platform_admin" {
		t.Fatalf("fixture error: the only role the seed should leave without per-type codes is platform_admin (by design), derived: %v. If another role was left out, the report must name it; if one was GRANTED, that is a client decision and this list records it.", want)
	}

	var buf bytes.Buffer
	out, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(out); log.SetFlags(flags) })

	// The SECOND boot: the seed is fully applied, so this is the boot every
	// real deployment does, and the one on which the line must still appear.
	seedPlatformPilot(db)
	got := buf.String()
	if strings.Contains(got, "Applying the EO pilot configuration") {
		t.Fatalf("fixture error: the second boot applied seed steps.\n--- output ---\n%s", got)
	}

	for _, role := range want {
		line := `role "` + role + `" holds EO module permissions`
		if !strings.Contains(got, line) {
			t.Errorf("the boot log does not carry %q: nothing else in the system says this role sees no register.\n--- output ---\n%s", line, got)
		}
	}
	// platform_admin's line must say it is deliberate, and must NOT tell the reader
	// to grant it codes: that advice is the "fix" its seed comment forbids.
	if !strings.Contains(got, "BY DESIGN") {
		t.Errorf("the platform_admin line does not say the absence is by design.\n--- output ---\n%s", got)
	}
	if strings.Contains(got, "grant eo:<type_key>:view|create|update to this role through the permissions UI") {
		t.Errorf("the boot log tells an operator to grant per-type codes to a role that is deliberately without them.\n--- output ---\n%s", got)
	}

	// The other direction: a role that DOES hold the per-type codes must not
	// be named, or the line is noise on every boot of every deployment. That
	// is the two roles of §7.11 AND the five process roles Task B5 granted.
	granted := append([]string(nil), models.PlatformTypePermissionRoleCodes...)
	for _, g := range platformProcessRoleRegisters {
		granted = append(granted, g.roleCode)
	}
	for _, r := range granted {
		if strings.Contains(got, `role "`+r+`" holds EO module permissions`) {
			t.Errorf("the boot log names %q, which holds per-type codes: its register is not empty.\n--- output ---\n%s", r, got)
		}
	}
}

// And the report still fires for a role outside both lists, with the grant
// advice, so extending the table cannot turn the report off for the rest.
func TestPlatformBootReportStillWarnsForAnUnmappedPlatformRole(t *testing.T) {
	db := platformPilotDB(t)
	platformSeedTheRealPlatformRoles(t, db)
	platformSeedWorkflowsViewPermission(t, db)
	var view models.Permission
	if err := db.Where("code = ?", "platform:view").First(&view).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.Role{Name: "Stray", Code: "stray_eo", IsActive: true, Permissions: []models.Permission{view}}).Error; err != nil {
		t.Fatal(err)
	}
	seedPlatformPilot(db)
	var buf bytes.Buffer
	out, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(out); log.SetFlags(flags) })
	platformLogRolesWithNoTypeCodes(db)
	got := buf.String()
	if !strings.Contains(got, `role "stray_eo" holds EO module permissions`) ||
		!strings.Contains(got, "grant eo:<type_key>:view|create|update to this role through the permissions UI") {
		t.Errorf("an unmapped role is not warned about with the grant advice:\n%s", got)
	}
}

// ── Task B5 (remediation): every process role reads its registers ───────────

// platformSeedWorkflowsViewPermission creates the workflows:view permission, which
// Seed creates in production and platformSeedTheRealPlatformRoles (module codes only)
// does not.
func platformSeedWorkflowsViewPermission(t *testing.T, db *gorm.DB) {
	t.Helper()
	p := models.Permission{Name: "View Workflows", Code: "workflows:view", Module: "workflows", Action: "view", IsActive: true}
	if err := db.Where("code = ?", p.Code).FirstOrCreate(&p).Error; err != nil {
		t.Fatalf("create workflows:view: %v", err)
	}
}

// platformB5Grants is how many role_permissions rows Task B5 adds on a fresh seed:
// 22 view + 9 update codes across the five process roles (counted from
// platformWantRegisterView/Update below, which TestSeedPlatformPilot_EveryPlatformRoleCanRead-
// Something holds the seed to) plus workflows:view for platform_admin.
//
// It was 21 view while head_of_office's platform_referral view grant was withheld
// (row-level visibility meant it could never return a row); the client decided
// on 2026-11-25 that oversight bypasses body-scoping, and it is 22 again. See
// the head_of_office paragraph on platformProcessRoleRegisters.
//
// On a fresh seed the oversight step adds ONE further row on top of this:
// platformOversightGrants (the permission; the referral view is already granted
// here, and Append is idempotent).
const platformB5Grants = 22 + 9 + 1

// platformOversightGrants is the role_permissions rows platformGrantHeadOfOfficeOversight
// adds on a fresh seed: eo:records:view_all_bodies for head_of_office.
const platformOversightGrants = 1

const platformClassificationGrants = 4

// platformSeedOversightPermission creates the oversight permission, which Seed
// creates in production from platformModulePermissions.
func platformSeedOversightPermission(t *testing.T, db *gorm.DB) {
	t.Helper()
	p := models.Permission{Name: "EO Records Across Bodies (Oversight)", Code: models.PlatformPermissionViewAllBodies, Module: "platform", Action: "records:view_all_bodies", IsActive: true}
	if err := db.Where("code = ?", p.Code).FirstOrCreate(&p).Error; err != nil {
		t.Fatalf("create %s: %v", p.Code, err)
	}
}

func platformSeedClassificationPermission(t *testing.T, db *gorm.DB) {
	t.Helper()
	p := models.Permission{Name: "EO Records of Every Classification", Code: models.PlatformPermissionViewAllClassifications, Module: "platform", Action: "records:view_all_classifications", IsActive: true}
	if err := db.Where("code = ?", p.Code).FirstOrCreate(&p).Error; err != nil {
		t.Fatalf("create %s: %v", p.Code, err)
	}
}

// platformWantRegisterView / platformWantRegisterUpdate are WRITTEN OUT here, not derived
// from platformProcessRoleRegisters, so editing the seed table without editing the
// sign-off mapping fails a test.
var platformWantRegisterView = map[string][]string{
	// All eleven: platform_referral was withheld until the client decided on
	// 2026-11-25 that oversight bypasses body-scoping (eo:records:view_all_bodies).
	"head_of_office":     {"platform_assignment", "platform_decision_record", "platform_directive", "platform_draft_decision_study", "platform_execution_plan", "platform_execution_plan_stage", "platform_incoming_correspondence", "platform_objection", "platform_outgoing_reply", "platform_referral", "platform_task"},
	"escalation_manager": {"platform_assignment", "platform_directive", "platform_execution_plan", "platform_task"},
	"department_user":    {"platform_assignment", "platform_execution_plan_stage", "platform_referral", "platform_task"},
	"public_relations":   {"platform_incoming_correspondence", "platform_task"},
	"protocol":           {"platform_task"},
}
var platformWantRegisterUpdate = map[string][]string{
	"head_of_office":     {},
	"escalation_manager": {"platform_assignment", "platform_directive", "platform_execution_plan", "platform_task"},
	"department_user":    {"platform_assignment", "platform_referral", "platform_task"},
	"public_relations":   {"platform_task"},
	"protocol":           {"platform_task"},
}

// platformSessionFor builds what a login builds: a user carrying the role, with its
// permissions preloaded, whose PermissionCodes the route guard and the
// register filter both read.
func platformSessionFor(t *testing.T, db *gorm.DB, roleCode string) *models.User {
	t.Helper()
	var role models.Role
	if err := db.Preload("Permissions").Where("code = ?", roleCode).First(&role).Error; err != nil {
		t.Fatalf("read role %q: %v", roleCode, err)
	}
	return &models.User{Roles: []models.Role{role}}
}

func platformB5Fixture(t *testing.T) *gorm.DB {
	db := platformPilotDB(t)
	platformSeedTheRealPlatformRoles(t, db)
	platformSeedWorkflowsViewPermission(t, db)
	// The generic platform-wide role: holds eo:view and workflows:view in
	// production, and must come out of the seed with no register.
	var view, wf models.Permission
	db.Where("code = ?", "platform:view").First(&view)
	db.Where("code = ?", "workflows:view").First(&wf)
	if err := db.Create(&models.Role{Name: "User", Code: "user", IsActive: true, Permissions: []models.Permission{view, wf}}).Error; err != nil {
		t.Fatal(err)
	}
	return db
}

// Mutation: drop a register from platformProcessRoleRegisters; grant protocol a
// second type; empty the table; delete the workflows:view step; grant
// platform_admin a per-type code; grant `user` any per-type code.
func TestSeedPlatformPilot_EveryPlatformRoleCanReadSomething(t *testing.T) {
	db := platformB5Fixture(t)
	seedPlatformPilot(db)

	for role, view := range platformWantRegisterView {
		u := platformSessionFor(t, db, role)
		codes := u.PermissionCodes()
		gotView := models.PlatformTypeKeysFromPermissionCodes(codes, models.PlatformTypePermissionView)
		gotUpdate := models.PlatformTypeKeysFromPermissionCodes(codes, models.PlatformTypePermissionUpdate)
		gotCreate := models.PlatformTypeKeysFromPermissionCodes(codes, models.PlatformTypePermissionCreate)
		sort.Strings(gotView)
		sort.Strings(gotUpdate)
		if len(gotView) == 0 {
			t.Errorf("%s holds eo:view and no per-type view code: it opens a register and reads no row", role)
		}
		if !reflect.DeepEqual(gotView, view) {
			t.Errorf("%s can view %v, want %v", role, gotView, view)
		}
		if len(gotUpdate) != len(platformWantRegisterUpdate[role]) || (len(gotUpdate) > 0 && !reflect.DeepEqual(gotUpdate, platformWantRegisterUpdate[role])) {
			t.Errorf("%s can update %v, want %v", role, gotUpdate, platformWantRegisterUpdate[role])
		}
		if len(gotCreate) != 0 {
			t.Errorf("%s was granted create on %v; none of these roles holds eo:create", role, gotCreate)
		}
		if !contains(codes, "platform:view") {
			t.Errorf("%s lost eo:view", role)
		}
	}

	// Platform Administrator: workflows:view yes, and NO per-type code, on purpose.
	admin := platformSessionFor(t, db, "platform_admin").PermissionCodes()
	if !contains(admin, "workflows:view") {
		t.Errorf("platform_admin lacks workflows:view: the workflow picker is disabled for it")
	}
	if n := len(models.PlatformTypeKeysFromPermissionCodes(admin, "view")) + len(models.PlatformTypeKeysFromPermissionCodes(admin, "update")) + len(models.PlatformTypeKeysFromPermissionCodes(admin, "create")); n != 0 {
		t.Errorf("platform_admin holds %d per-type codes; it must hold none (configures the platform, does not read correspondence)", n)
	}

	// The generic User role must not gain any register.
	user := platformSessionFor(t, db, "user").PermissionCodes()
	for _, a := range []string{"view", "create", "update"} {
		if k := models.PlatformTypeKeysFromPermissionCodes(user, a); len(k) != 0 {
			t.Errorf("the generic user role gained %s on %v", a, k)
		}
	}
	if !contains(user, "platform:view") || !contains(user, "workflows:view") {
		t.Errorf("fixture error: user lost its own codes: %v", user)
	}
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// Executive Office's 33 and admin's are untouched, and a re-run adds nothing.
// Mutation: make the grant step Replace rather than Append; drop the applied
// row's guard so the step re-runs and duplicates (the join table is keyed on
// the pair, so a duplicate would be an error, which also fails this).
func TestSeedPlatformPilot_B5IsIdempotentAndLeavesExistingGrants(t *testing.T) {
	db := platformB5Fixture(t)
	seedPlatformPilot(db)
	perTypeFor := func(role string) int {
		return len(models.PlatformTypeKeysFromPermissionCodes(platformSessionFor(t, db, role).PermissionCodes(), "view")) +
			len(models.PlatformTypeKeysFromPermissionCodes(platformSessionFor(t, db, role).PermissionCodes(), "update")) +
			len(models.PlatformTypeKeysFromPermissionCodes(platformSessionFor(t, db, role).PermissionCodes(), "create"))
	}
	if got := perTypeFor("executive_office"); got != 33 {
		t.Errorf("executive_office holds %d per-type codes, want 33", got)
	}
	if got := perTypeFor("admin"); got != 33 {
		t.Errorf("admin holds %d per-type codes, want 33", got)
	}
	before := platformCountRaw(t, db, "role_permissions")

	// Force all three grant steps to run again, and the whole seed to be asked.
	if err := db.Where("key IN ?", []string{platformGrantWorkflowsViewStepKey, platformGrantProcessRoleRegistersStepKey, platformGrantHeadOfOfficeOversightStepKey}).Delete(&models.PlatformSeedStep{}).Error; err != nil {
		t.Fatal(err)
	}
	seedPlatformPilot(db)
	if after := platformCountRaw(t, db, "role_permissions"); after != before {
		t.Errorf("re-running the grant steps changed the grant count from %d to %d", before, after)
	}
	var steps int64
	db.Model(&models.PlatformSeedStep{}).Where("key IN ?", []string{platformGrantWorkflowsViewStepKey, platformGrantProcessRoleRegistersStepKey, platformGrantHeadOfOfficeOversightStepKey}).Count(&steps)
	if steps != 3 {
		t.Errorf("%d B5 step rows after the re-run, want 3", steps)
	}
}

// A database whose roles are not there yet grants nothing and says so, then
// grants once they are: the step must not record itself done for a grant that
// did not happen. Mutation: return true on the missing-role path.
func TestSeedPlatformPilot_B5RetriesWhenARoleIsMissing(t *testing.T) {
	db := platformPilotDB(t)
	// Only admin + executive_office, as a database that predates the roles.
	for _, code := range []string{"head_of_office", "public_relations", "protocol", "department_user", "escalation_manager", "platform_admin"} {
		if err := db.Unscoped().Where("code = ?", code).Delete(&models.Role{}).Error; err != nil {
			t.Fatal(err)
		}
	}
	seedPlatformPilot(db)
	var n int64
	db.Model(&models.PlatformSeedStep{}).Where("key IN ?", []string{platformGrantWorkflowsViewStepKey, platformGrantProcessRoleRegistersStepKey, platformGrantHeadOfOfficeOversightStepKey}).Count(&n)
	if n != 0 {
		t.Fatalf("%d B5 steps recorded as applied with the roles missing", n)
	}
	platformSeedTheRealPlatformRoles(t, db)
	seedPlatformPilot(db)
	if got := models.PlatformTypeKeysFromPermissionCodes(platformSessionFor(t, db, "protocol").PermissionCodes(), "view"); len(got) != 1 || got[0] != "platform_task" {
		t.Errorf("after the roles appeared, protocol can view %v, want [platform_task]", got)
	}
	if !contains(platformSessionFor(t, db, "platform_admin").PermissionCodes(), "workflows:view") {
		t.Errorf("platform_admin did not receive workflows:view on the retry")
	}
}

// ── Task B1 (remediation): the subject taxonomy ─────────────────────────────

// platformWantSubjectTaxonomy is the fixed set the category must hold, written out
// here rather than derived from platformSubjectTaxonomyValues so that dropping or
// renaming a value in the seed fails this test.
var platformWantSubjectTaxonomy = []string{
	"parking", "tariffs", "central_district", "food_trucks", "licensing",
	"building_permits", "road_safety", "drainage", "street_lighting", "food_safety",
}

func platformTaxonomyValues(t *testing.T, db *gorm.DB) ([]models.LookupCategory, []models.LookupValue) {
	t.Helper()
	var cats []models.LookupCategory
	if err := db.Where("code = ?", platformSubjectTaxonomyCode).Find(&cats).Error; err != nil {
		t.Fatal(err)
	}
	var vals []models.LookupValue
	if len(cats) == 1 {
		if err := db.Where("category_id = ?", cats[0].ID).Order("sort_order").Find(&vals).Error; err != nil {
			t.Fatal(err)
		}
	}
	return cats, vals
}

// Mutation: remove the step from platformPilotSteps; drop a value from
// platformSubjectTaxonomyValues; remove "provisional" from the description; blank a
// name_ar.
func TestSeedPlatformPilot_SeedsSubjectTaxonomy(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	cats, vals := platformTaxonomyValues(t, db)
	if len(cats) != 1 {
		t.Fatalf("category %q count = %d, want 1", platformSubjectTaxonomyCode, len(cats))
	}
	if !strings.Contains(strings.ToLower(cats[0].Description), "provisional") ||
		!strings.Contains(strings.ToLower(cats[0].Description), "sign-off") {
		t.Errorf("description %q does not say the list is provisional pending client sign-off", cats[0].Description)
	}
	if cats[0].Name == "" || cats[0].NameAr == "" || !cats[0].IsActive {
		t.Errorf("category lacks a name, an Arabic name, or is inactive: %+v", cats[0])
	}
	var got []string
	for _, v := range vals {
		got = append(got, v.Code)
		if v.Name == "" || v.NameAr == "" || !v.IsActive {
			t.Errorf("value %q lacks an English or Arabic name or is inactive: %+v", v.Code, v)
		}
	}
	want := append([]string(nil), platformWantSubjectTaxonomy...)
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("values = %v, want %v", got, want)
	}
}

// The demo script and the seed are two producers of the same vocabulary; this
// reads the script's slugs as data so they cannot drift. It also fails if it
// finds none, so a changed script format cannot make it vacuous.
// Mutation: add a slug to a keywords list in scripts/platform-demo-data.py that the
// taxonomy lacks.
func TestSubjectTaxonomyCoversTheDemoScriptSlugs(t *testing.T) {
	src, err := os.ReadFile("../../scripts/platform-demo-data.py")
	if err != nil {
		t.Fatal(err)
	}
	lists := regexp.MustCompile(`"keywords":\s*\[([^\]]*)\]`).FindAllStringSubmatch(string(src), -1)
	if len(lists) == 0 {
		t.Fatal("found no \"keywords\" list in the demo script; the pattern no longer matches it")
	}
	in := map[string]bool{}
	for _, c := range platformWantSubjectTaxonomy {
		in[c] = true
	}
	seen := 0
	for _, l := range lists {
		for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(l[1], -1) {
			seen++
			if !in[m[1]] {
				t.Errorf("the demo script stores keyword %q, which is not in the subject taxonomy", m[1])
			}
		}
	}
	if seen == 0 {
		t.Fatal("the demo script's keywords lists held no slugs")
	}
}

// Mutation: make the step create unconditionally, or make pending always true
// while the run does not check for an existing row.
func TestSeedPlatformPilot_SubjectTaxonomyIsIdempotent(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	seedPlatformPilot(db)
	seedPlatformPilot(db)
	cats, vals := platformTaxonomyValues(t, db)
	if len(cats) != 1 || len(vals) != len(platformWantSubjectTaxonomy) {
		t.Fatalf("after three seeds: %d categories, %d values; want 1 and %d", len(cats), len(vals), len(platformWantSubjectTaxonomy))
	}
	if open, err := platformSubjectTaxonomyPending(db); err != nil || open {
		t.Errorf("pending after seeding = %v (err %v), want false", open, err)
	}
}

// The convergent half: a value missing from an existing category is added
// back, and an administrator's rename is not undone.
// Mutation: gate the step on the category's existence alone.
func TestSeedPlatformPilot_SubjectTaxonomyAddsAMissingValueAndKeepsEdits(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	cats, _ := platformTaxonomyValues(t, db)
	if len(cats) != 1 {
		t.Fatalf("fixture: category count = %d", len(cats))
	}
	if err := db.Unscoped().Where("category_id = ? AND code = ?", cats[0].ID, "drainage").Delete(&models.LookupValue{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&models.LookupValue{}).Where("category_id = ? AND code = ?", cats[0].ID, "parking").
		Update("name", "Car parking (edited)").Error; err != nil {
		t.Fatal(err)
	}
	if open, err := platformSubjectTaxonomyPending(db); err != nil || !open {
		t.Fatalf("pending with a value missing = %v (err %v), want true", open, err)
	}
	seedPlatformPilot(db)
	_, vals := platformTaxonomyValues(t, db)
	if len(vals) != len(platformWantSubjectTaxonomy) {
		t.Errorf("values after re-seed = %d, want %d (the missing one added back)", len(vals), len(platformWantSubjectTaxonomy))
	}
	for _, v := range vals {
		if v.Code == "parking" && v.Name != "Car parking (edited)" {
			t.Errorf("an edited value was overwritten: %q", v.Name)
		}
	}
}

// A value soft-deleted through DeleteValue (which has no is_system guard) must
// come back, restored rather than duplicated.
// Mutation: make pending Unscoped again, or make the step insert.
func TestSeedPlatformPilot_SubjectTaxonomyRestoresASoftDeletedValue(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	cats, _ := platformTaxonomyValues(t, db)
	if len(cats) != 1 {
		t.Fatalf("fixture: category count = %d", len(cats))
	}
	if err := db.Where("category_id = ? AND code = ?", cats[0].ID, "drainage").Delete(&models.LookupValue{}).Error; err != nil {
		t.Fatal(err)
	}
	if _, vals := platformTaxonomyValues(t, db); len(vals) != len(platformWantSubjectTaxonomy)-1 {
		t.Fatalf("fixture: soft delete left %d live values", len(vals))
	}
	if open, err := platformSubjectTaxonomyPending(db); err != nil || !open {
		t.Fatalf("pending with a soft-deleted value = %v (err %v), want true", open, err)
	}
	seedPlatformPilot(db)
	_, vals := platformTaxonomyValues(t, db)
	if len(vals) != len(platformWantSubjectTaxonomy) {
		t.Errorf("live values after re-seed = %d, want %d", len(vals), len(platformWantSubjectTaxonomy))
	}
	var all int64
	db.Unscoped().Model(&models.LookupValue{}).Where("category_id = ? AND code = ?", cats[0].ID, "drainage").Count(&all)
	if all != 1 {
		t.Errorf("rows for drainage = %d, want 1 (restored, not duplicated)", all)
	}
}

// ── Task B2 (oversight): Head of Office reads Referral across bodies ────────

// Head of Office holds the oversight permission and all eleven view codes, and
// the oversight permission is held by NO other seeded role but admin (which
// receives every module permission from Seed, not from this step). Mutation:
// drop platformGrantHeadOfOfficeOversightStepKey from platformPilotSteps; grant the
// permission to another process role; leave platform_referral out of the view set.
func TestSeedPlatformPilot_HeadOfOfficeSeesReferrals(t *testing.T) {
	db := platformB5Fixture(t)
	seedPlatformPilot(db)

	hoo := platformSessionFor(t, db, "head_of_office").PermissionCodes()
	if !contains(hoo, models.PlatformPermissionViewAllBodies) {
		t.Errorf("head_of_office lacks %s: it can list Referral and see none", models.PlatformPermissionViewAllBodies)
	}
	got := models.PlatformTypeKeysFromPermissionCodes(hoo, models.PlatformTypePermissionView)
	sort.Strings(got)
	want := append([]string{}, platformPilotRegisterKeys...)
	sort.Strings(want)
	if len(got) != 11 || !reflect.DeepEqual(got, want) {
		t.Errorf("head_of_office can view %v, want all eleven %v", got, want)
	}
	if n := len(models.PlatformTypeKeysFromPermissionCodes(hoo, models.PlatformTypePermissionUpdate)); n != 0 {
		t.Errorf("head_of_office can update %d registers; oversight is read-only", n)
	}

	// Additive: nobody else gained it.
	for _, role := range []string{"escalation_manager", "department_user", "public_relations", "protocol", "platform_admin", "user", "executive_office"} {
		if contains(platformSessionFor(t, db, role).PermissionCodes(), models.PlatformPermissionViewAllBodies) {
			t.Errorf("%s holds the oversight permission", role)
		}
	}
}

// Already-seeded databases ran the register step before this decision. The
// oversight step must still reach them: simulate one by removing the new
// step's row and the two grants, and re-seed. Mutation: fold the oversight
// grant into platformProcessRoleRegisters only (it would never reach this database).
func TestSeedPlatformPilot_OversightReachesADatabaseAlreadySeeded(t *testing.T) {
	db := platformB5Fixture(t)
	seedPlatformPilot(db)

	if err := db.Exec(`DELETE FROM role_permissions WHERE role_id = (SELECT id FROM roles WHERE code = 'head_of_office')
		AND permission_id IN (SELECT id FROM permissions WHERE code IN (?, ?))`,
		models.PlatformPermissionViewAllBodies, "platform:platform_referral:view").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("key = ?", platformGrantHeadOfOfficeOversightStepKey).Delete(&models.PlatformSeedStep{}).Error; err != nil {
		t.Fatal(err)
	}
	before := platformCountRaw(t, db, "role_permissions")
	seedPlatformPilot(db)
	if after := platformCountRaw(t, db, "role_permissions"); after != before+2 {
		t.Errorf("the oversight step added %d rows, want 2 (the permission and platform_referral:view)", after-before)
	}
	hoo := platformSessionFor(t, db, "head_of_office").PermissionCodes()
	if !contains(hoo, models.PlatformPermissionViewAllBodies) || !contains(hoo, "platform:platform_referral:view") {
		t.Errorf("head_of_office after the step: %v", hoo)
	}
	// And a third run adds nothing.
	db.Where("key = ?", platformGrantHeadOfOfficeOversightStepKey).Delete(&models.PlatformSeedStep{})
	seedPlatformPilot(db)
	if again := platformCountRaw(t, db, "role_permissions"); again != before+2 {
		t.Errorf("re-running the oversight step changed the count to %d", again)
	}
}

// DB-FREE checks of the oversight seed tables, runnable without
// AUTOMAX_TEST_DB_DSN. Mutation: drop platform_referral from head_of_office's view
// set; remove the permission from platformModulePermissions; move the step before
// the register step.
func TestPlatformOversightSeedTablesWithoutADatabase(t *testing.T) {
	var hoo *platformRegisterGrant
	for i := range platformProcessRoleRegisters {
		if platformProcessRoleRegisters[i].roleCode == "head_of_office" {
			hoo = &platformProcessRoleRegisters[i]
		}
	}
	if hoo == nil {
		t.Fatal("no head_of_office entry")
	}
	got := append([]string{}, hoo.view...)
	want := append([]string{}, platformPilotRegisterKeys...)
	sort.Strings(got)
	sort.Strings(want)
	if len(got) != 11 || !reflect.DeepEqual(got, want) || len(hoo.update) != 0 {
		t.Errorf("head_of_office view %v update %v, want all eleven and no update", got, hoo.update)
	}
	// The oversight grant goes to head_of_office alone: no other process role
	// entry may carry it, and it is a registered permission.
	found := 0
	for _, p := range platformModulePermissions {
		if p.Code == models.PlatformPermissionViewAllBodies {
			found++
		}
	}
	if found != 1 {
		t.Errorf("%s appears %d times in platformModulePermissions, want 1", models.PlatformPermissionViewAllBodies, found)
	}
	for _, r := range platformSeededRoles {
		if contains(r.perms, models.PlatformPermissionViewAllBodies) {
			t.Errorf("seeded role %q is created holding the oversight permission; it is granted by the one-shot step", r.code)
		}
	}
	idx := map[string]int{}
	for i, st := range platformPilotSteps {
		idx[st.key] = i
	}
	reg, ok1 := idx[platformGrantProcessRoleRegistersStepKey]
	ov, ok2 := idx[platformGrantHeadOfOfficeOversightStepKey]
	if !ok1 || !ok2 || ov <= reg {
		t.Errorf("the oversight step must be registered after the register step: %v %v", idx[platformGrantProcessRoleRegistersStepKey], idx[platformGrantHeadOfOfficeOversightStepKey])
	}
}
