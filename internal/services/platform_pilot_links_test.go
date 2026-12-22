package services

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/automax/backend/internal/database"
	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
)

// ── Task A4's link rules, in front of the engine that reads them ────────────
//
// WHY THESE TESTS LIVE HERE rather than beside the seed in package database:
// every rule Task A4 seeds is read by a function in THIS package —
// ValidateLink (the endpoints and the cardinality), DeriveDeadlineFromParent
// (the Referral's deadline), BlockingChildren (both block semantics) — and
// package database cannot import package services, because services imports
// database. A test over there can only assert that a column holds the value
// somebody typed into the seed; it cannot show the rule refusing anything.
//
// The configuration under test is the SEEDED one, through database.SeedPlatformPilot
// (database.SeedPlatformEngine's precedent), never a hand-built copy.
//
// The KEYS are repeated here as literals because they are unexported in
// package database. Every fixture below fails loudly when one does not
// resolve, which is what a rename would do.
const (
	platformPilotDirectiveTypeKey  = "platform_directive"
	platformPilotDraftTypeKey      = "platform_draft_decision_study"
	platformPilotIncomingTypeKey   = "platform_incoming_correspondence"
	platformPilotPlanTypeKey       = "platform_execution_plan"
	platformPilotStageTypeKey      = "platform_execution_plan_stage"
	platformPilotAssignmentTypeKey = "platform_assignment"
	platformPilotObjectionTypeKey  = "platform_objection"
	platformPilotDecisionTypeKey   = "platform_decision_record"
	platformPilotReferralTypeKey   = "platform_referral"
	platformPilotOutgoingTypeKey   = "platform_outgoing_reply"
	platformPilotTaskTypeKey       = "platform_task"

	platformPilotPlanLinkKey       = "platform_execution_plan_parent"
	platformPilotStageLinkKey      = "platform_execution_plan_stage_parent"
	platformPilotAssignmentLinkKey = "platform_assignment_parent"
	platformPilotObjectionLinkKey  = "platform_objection_parent"
	platformPilotDecisionLinkKey   = "platform_decision_record_parent"
	platformPilotReferralLinkKey   = "platform_referral_parent"
	platformPilotOutgoingLinkKey   = "platform_outgoing_reply_parent"
	platformPilotTaskLinkKey       = "platform_task_parent"

	// The transition code the Objection's rule names, which TASK A5 must
	// seed on the Draft Decision Study's workflow. Until it does, the
	// workflows below are this test's own: they are the only thing that lets
	// the rule be executed at all, and they are scaffolding, not
	// configuration under test.
	platformPilotRaiseToHECode = "raise_to_he"
)

// platformPilotTypeKeysUnderTest is every pilot record type the fixture gives a
// workflow, so that any of them can be created and transitioned.
var platformPilotTypeKeysUnderTest = []string{
	platformPilotDirectiveTypeKey, platformPilotDraftTypeKey, platformPilotIncomingTypeKey,
	platformPilotPlanTypeKey, platformPilotStageTypeKey, platformPilotAssignmentTypeKey,
	platformPilotObjectionTypeKey, platformPilotDecisionTypeKey, platformPilotReferralTypeKey,
	platformPilotOutgoingTypeKey, platformPilotTaskTypeKey,
}

type platformPilotFixture struct {
	db        *gorm.DB
	records   PlatformRecordService
	transits  PlatformTransitionService
	repo      repository.PlatformRecordRepository
	types     repository.PlatformRecordTypeRepository
	actor     *models.User
	bodyID    uuid.UUID
	typeIDs   map[string]uuid.UUID
	linkTypes map[string]models.PlatformLinkType
	// closeID and raiseID are the transition ids per record type key.
	closeID map[string]uuid.UUID
	raiseID map[string]uuid.UUID
}

// platformPilotNewFixture seeds the platform, then the pilot, then gives every pilot
// type a three-state workflow so the real Create and Execute pipelines can run
// on it. The workflows are TEST SCAFFOLDING — Task A5 seeds the real ones —
// and nothing below asserts anything about them.
func platformPilotNewFixture(t *testing.T) *platformPilotFixture {
	t.Helper()
	db := platformServicesTestDB(t)

	for _, r := range []models.Role{
		{Name: "Administrator", Code: "admin", IsSystem: true, IsActive: true},
		{Name: "Executive Office", Code: "executive_office", IsSystem: true, IsActive: true},
	} {
		if err := db.Create(&r).Error; err != nil {
			t.Fatalf("create role %s: %v", r.Code, err)
		}
	}
	database.SeedPlatformEngine(db)
	// The pilot seed records which of its steps have run in a durable table
	// that MigratePlatformEngine does not create (it is the SEED's bookkeeping,
	// not the engine's storage) and platformE2ETables therefore does not list. It
	// is created here rather than there so that Plan 1's acceptance fixture
	// is left exactly as it was.
	if err := db.AutoMigrate(&models.PlatformSeedStep{}); err != nil {
		t.Fatalf("create the pilot seed's applied-step table: %v", err)
	}
	// TASK A6 gave the seeded types capability entries, and
	// CapabilitiesFor errors on a key nothing registered — so without
	// this call every create and every transition on the Draft Decision
	// Study and on Incoming Correspondence fails. main.go registers them
	// at startup; this is the same wiring, scoped to one test.
	platformPilotRegisterCapabilities(t)
	database.SeedPlatformPilot(db)

	body := models.Department{Name: "Executive Office", Code: "EO", IsActive: true}
	if err := db.Create(&body).Error; err != nil {
		t.Fatalf("create owning body: %v", err)
	}
	var platformRole models.Role
	if err := db.Where("code = ?", "executive_office").First(&platformRole).Error; err != nil {
		t.Fatalf("read the executive_office role: %v", err)
	}
	actor := &models.User{
		ID: uuid.New(), Email: "eo.link@example.test", Username: "platform_link",
		Password: "x", FirstName: "Office", LastName: "Officer", IsActive: true,
		Roles: []models.Role{platformRole},
	}
	if err := db.Omit("Roles", "Departments", "Locations", "Classifications").Create(actor).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	actor.Roles = []models.Role{platformRole}

	f := &platformPilotFixture{
		db:        db,
		repo:      repository.NewPlatformRecordRepository(db),
		types:     repository.NewPlatformRecordTypeRepository(db),
		actor:     actor,
		bodyID:    body.ID,
		typeIDs:   map[string]uuid.UUID{},
		linkTypes: map[string]models.PlatformLinkType{},
		closeID:   map[string]uuid.UUID{},
		raiseID:   map[string]uuid.UUID{},
	}
	f.records = NewPlatformRecordServiceWithSLA(f.repo, f.types, repository.NewPlatformSequenceRepository(db), repository.NewWorkflowRepository(db), repository.NewEscalationPolicyRepository(db))
	f.transits = NewPlatformTransitionServiceWithSLA(f.repo, f.types, repository.NewWorkflowRepository(db), nil, repository.NewEscalationPolicyRepository(db))

	f.platformPilotDeactivateTheSeededWorkflows(t)
	for _, key := range platformPilotTypeKeysUnderTest {
		ty, err := f.types.GetByKey(context.Background(), key)
		if err != nil || ty == nil {
			t.Fatalf("the pilot seed did not create record type %q: %v", key, err)
		}
		f.typeIDs[key] = ty.ID
		f.platformPilotWorkflow(t, ty, platformRole)
	}
	var lts []models.PlatformLinkType
	if err := db.Find(&lts).Error; err != nil {
		t.Fatalf("read the seeded link types: %v", err)
	}
	for _, lt := range lts {
		f.linkTypes[lt.Key] = lt
	}
	for _, key := range []string{
		platformPilotPlanLinkKey, platformPilotStageLinkKey, platformPilotAssignmentLinkKey,
		platformPilotObjectionLinkKey, platformPilotDecisionLinkKey, platformPilotReferralLinkKey,
		platformPilotOutgoingLinkKey, platformPilotTaskLinkKey,
	} {
		if _, ok := f.linkTypes[key]; !ok {
			t.Fatalf("the pilot seed did not create link type %q", key)
		}
	}
	return f
}

// platformPilotDeactivateTheSeededWorkflows takes Task A5's real machines out of the
// way of this file's scaffolding ones.
//
// WHY, AND WHY NOT INSTEAD USE THEM. Every test in this file is about a LINK
// rule — the endpoints, the cardinality, the derived deadline, the two block
// semantics — and each needs the SMALLEST machine in which the two block
// semantics can be told apart: one `close` into a terminal state and one
// non-terminal transition coded platformPilotRaiseToHECode, both out of the state a
// new record is created in. A5's machines are the real ones and have neither
// shape: a Directive closes from `verification`, four states along, and only
// the Draft Decision Study has a raise at all. Walking each of eleven machines
// to its terminal state here would make every link-rule assertion depend on
// the whole of A5's configuration, which is the opposite of what these tests
// isolate.
//
// A5's machines are exercised, through the real pipelines and with nothing
// deactivated, in platform_pilot_workflows_test.go — including the objection's
// raise-to-H.E., which is the one rule this file and that one both reach.
//
// services.ResolveWorkflowForType matches on record_type_id AND is_active, so
// deactivating is enough and nothing is deleted. It is checked rather than
// hoped for: a day when the pilot seeds no workflow is a day this helper is a
// silent no-op and the comment above is a lie.
func (f *platformPilotFixture) platformPilotDeactivateTheSeededWorkflows(t *testing.T) {
	t.Helper()
	res := f.db.Model(&models.Workflow{}).
		Where("record_type_id IS NOT NULL AND is_active = ?", true).
		Update("is_active", false)
	if res.Error != nil {
		t.Fatalf("deactivate the seeded pilot workflows: %v", res.Error)
	}
	if res.RowsAffected < int64(len(platformPilotTypeKeysUnderTest)) {
		t.Fatalf("deactivated %d bound workflows and the pilot seeds %d; this helper is no longer doing what its comment says",
			res.RowsAffected, len(platformPilotTypeKeysUnderTest))
	}
}

// platformPilotWorkflow gives one record type open -> raised -> closed, with a
// `close` transition into the terminal state and a transition coded
// platformPilotRaiseToHECode that is NOT terminal — which is the only arrangement in
// which the two block semantics can be told apart.
func (f *platformPilotFixture) platformPilotWorkflow(t *testing.T, ty *models.PlatformRecordType, role models.Role) {
	t.Helper()
	wf := models.Workflow{
		ID: uuid.New(), Name: "Test " + ty.Key, Code: "test_" + ty.Key,
		RecordType: "platform", RecordTypeID: &ty.ID, IsActive: true,
	}
	if err := f.db.Create(&wf).Error; err != nil {
		t.Fatalf("create workflow for %q: %v", ty.Key, err)
	}
	open := models.WorkflowState{ID: uuid.New(), WorkflowID: wf.ID, Name: "Open", Code: "open", StateType: "initial", SortOrder: 1, IsActive: true}
	raised := models.WorkflowState{ID: uuid.New(), WorkflowID: wf.ID, Name: "Raised", Code: "raised", StateType: "normal", SortOrder: 2, IsActive: true}
	closed := models.WorkflowState{ID: uuid.New(), WorkflowID: wf.ID, Name: "Closed", Code: "closed", StateType: "terminal", SortOrder: 3, IsActive: true}
	for _, st := range []models.WorkflowState{open, raised, closed} {
		if err := f.db.Create(&st).Error; err != nil {
			t.Fatalf("create state %q: %v", st.Code, err)
		}
	}
	raise := models.WorkflowTransition{
		ID: uuid.New(), WorkflowID: wf.ID, Name: "Raise to H.E.", Code: platformPilotRaiseToHECode,
		FromStateID: open.ID, ToStateID: raised.ID, IsActive: true, SortOrder: 1,
		AllowedRoles: []models.Role{role},
	}
	closeIt := models.WorkflowTransition{
		ID: uuid.New(), WorkflowID: wf.ID, Name: "Close", Code: "close",
		FromStateID: open.ID, ToStateID: closed.ID, IsActive: true, SortOrder: 2,
		AllowedRoles: []models.Role{role},
	}
	for _, tr := range []models.WorkflowTransition{raise, closeIt} {
		if err := f.db.Create(&tr).Error; err != nil {
			t.Fatalf("create transition %q: %v", tr.Code, err)
		}
	}
	f.raiseID[ty.Key] = raise.ID
	f.closeID[ty.Key] = closeIt.ID
	if err := f.db.Model(&models.PlatformRecordType{}).Where("id = ?", ty.ID).Update("workflow_id", wf.ID).Error; err != nil {
		t.Fatalf("bind the workflow to %q: %v", ty.Key, err)
	}
}

// platformPilotValues is a submission that satisfies every field the SEEDED
// configuration requires at creation of typeKey, and nothing else: the
// definitions are read back from the database, so a field added to the pilot
// cannot leave this helper behind, and an `auto` or `derived` field is never
// submitted (ValidateRecordValues refuses one).
func (f *platformPilotFixture) platformPilotValues(t *testing.T, typeKey string) map[string]any {
	t.Helper()
	out := map[string]any{}
	for _, d := range platformPilotEffectiveDefs(t, f.db, typeKey) {
		if d.Provenance != models.PlatformProvenanceUser || d.RequiredMode != models.PlatformRequiredAlways {
			continue
		}
		out[d.Key] = platformPilotFieldValue(d, f.bodyID, f.actor.ID)
	}
	out["subject_ar"] = "اختبار"
	return out
}

// platformPilotEffectiveDefs is typeKey's field definitions as the engine resolves
// them: a type's own definition of an inherited key REPLACES the ancestor's
// (services.ResolveEffectiveFields), so the Directive's derived `source` is
// never mistaken for the base's user-entered one.
func platformPilotEffectiveDefs(t *testing.T, db *gorm.DB, typeKey string) []models.PlatformFieldDef {
	t.Helper()
	var defs []models.PlatformFieldDef
	err := db.Raw(`
		WITH RECURSIVE chain AS (
			SELECT id, parent_type_id, 0 AS depth FROM platform_record_types WHERE key = ?
			UNION ALL
			SELECT p.id, p.parent_type_id, c.depth + 1 FROM platform_record_types p JOIN chain c ON p.id = c.parent_type_id
		)
		SELECT f.* FROM platform_field_defs f JOIN chain c ON c.id = f.record_type_id
		WHERE f.deleted_at IS NULL ORDER BY c.depth DESC`, typeKey).
		Scan(&defs).Error
	if err != nil {
		t.Fatalf("read the field definitions of %q: %v", typeKey, err)
	}
	if len(defs) == 0 {
		t.Fatalf("record type %q has no field definitions", typeKey)
	}
	byKey := map[string]int{}
	var out []models.PlatformFieldDef
	for _, d := range defs { // ancestors first, so the nearest definition wins
		if i, seen := byKey[d.Key]; seen {
			out[i] = d
			continue
		}
		byKey[d.Key] = len(out)
		out = append(out, d)
	}
	return out
}

// platformPilotFieldValue is a placeholder submission value of the right SHAPE for
// one field definition, read from the seeded configuration.
//
// "x" satisfies a text field and nothing else.
//
// IT NO LONGER MINTS DOCUMENTA FILE IDS. It used to carry a `file` and a
// `multi_file` arm standing in for the id an upload would have returned.
// All three callers select `Provenance == user && RequiredMode == always`,
// and after Task B2 no file field of the pilot is `always`
// (database.TestNoPilotFileFieldIsDemandedAtAll pins that), so both arms
// were unreachable — replacing them with a panic left the suite green.
// They are removed rather than kept "for the day the fields are
// re-tightened": if a file field ever becomes `always` again, falling
// through to "x" fails the shape check loudly and names the field, which is
// what should happen. A fixture that silently fabricates a document
// reference is the thing B2 refused to let the UPLOAD ROUTE do.
func platformPilotFieldValue(d models.PlatformFieldDef, bodyID, userID uuid.UUID) any {
	switch {
	case d.Key == "owning_body_id":
		return bodyID.String()
	// A column of type uuid: the acting user, so a transition reserved to
	// the assignee is runnable by the fixture's own actor.
	case d.Key == "assigned_user_id":
		return userID.String()
	case d.Key == "due_date":
		return time.Now().Add(30 * 24 * time.Hour).Format(time.RFC3339)
	default:
		return "x"
	}
}

// platformPilotCreate creates one record of typeKey, under parent when given.
func (f *platformPilotFixture) platformPilotCreate(t *testing.T, typeKey string, parent *models.PlatformRecord, linkTypeKey string, overrides map[string]any) *models.PlatformRecord {
	t.Helper()
	rec, err := f.platformPilotTryCreate(t, typeKey, parent, linkTypeKey, overrides)
	if err != nil {
		t.Fatalf("create %s: %v", typeKey, err)
	}
	return rec
}

func (f *platformPilotFixture) platformPilotTryCreate(t *testing.T, typeKey string, parent *models.PlatformRecord, linkTypeKey string, overrides map[string]any) (*models.PlatformRecord, error) {
	t.Helper()
	values := f.platformPilotValues(t, typeKey)
	for k, v := range overrides {
		values[k] = v
	}
	req := &models.PlatformRecordCreateRequest{RecordTypeID: f.typeIDs[typeKey], Values: values}
	if parent != nil {
		req.ParentRecordID = &parent.ID
		req.ParentLinkTypeKey = linkTypeKey
	}
	return f.records.Create(context.Background(), req, f.actor)
}

// ── the Referral's derived deadline ─────────────────────────────────────────

// THE RULE TASK A3 LEFT UNARMED. A Referral's `deadline` is the inherited
// due_date column, narrowed to provenance `auto` so no clerk may type one, and
// services.DeriveDeadlineFromParent is the only thing that can fill it — which
// it does only when the LINK TYPE carries derive_deadline_from_parent. This
// creates a real Referral under a real letter through the real save pipeline
// and reads the stored row back.
//
// Mutation: set `deriveDeadline: false` on platformReferralLinkKey in
// database.platformPilotLinkTypes (the referral then stores no deadline at all,
// which is what shipped before this task).
func TestEoPilotReferralUnderALetterInheritsItsDeadline(t *testing.T) {
	f := platformPilotNewFixture(t)
	ctx := context.Background()

	letterDue := time.Now().Add(20 * 24 * time.Hour).Truncate(time.Second)
	letter := f.platformPilotCreate(t, platformPilotIncomingTypeKey, nil, "", map[string]any{
		"due_date": letterDue.Format(time.RFC3339),
	})
	if letter.DueDate == nil {
		t.Fatalf("the letter stored no deadline; the matrix's sender_deadline IS the due_date column")
	}

	referral := f.platformPilotCreate(t, platformPilotReferralTypeKey, letter, platformPilotReferralLinkKey, nil)
	stored, err := f.repo.GetByID(ctx, referral.ID, referral.RecordTypeID)
	if err != nil || stored == nil {
		t.Fatalf("re-read the referral: %v", err)
	}
	if stored.DueDate == nil {
		t.Fatalf("the referral has NO deadline: nothing armed services.DeriveDeadlineFromParent, and an absent deadline is not an error anywhere in the engine")
	}
	offset := f.linkTypes[platformPilotReferralLinkKey].DeadlineOffsetDays
	want := letter.DueDate.AddDate(0, 0, -offset)
	if !stored.DueDate.Equal(want) {
		t.Errorf("the referral is due %s, want %s (the letter's %s counted back %d days)",
			stored.DueDate.Format(time.RFC3339), want.Format(time.RFC3339),
			letter.DueDate.Format(time.RFC3339), offset)
	}
	if !stored.DueDate.Before(*letter.DueDate) {
		t.Errorf("the referral's deadline (%s) is not BEFORE the letter's (%s); it is not counted back from anything",
			stored.DueDate, letter.DueDate)
	}

	// The other half of "derived, not typed": a clerk cannot supply one.
	t.Run("a clerk may not type a referral deadline", func(t *testing.T) {
		_, err := f.platformPilotTryCreate(t, platformPilotReferralTypeKey, letter, platformPilotReferralLinkKey, map[string]any{
			"due_date": time.Now().Add(400 * 24 * time.Hour).Format(time.RFC3339),
		})
		var invalid *PlatformValidationError
		if !errors.As(err, &invalid) {
			t.Fatalf("a typed deadline was accepted: %v", err)
		}
		if _, ok := invalid.Fields["due_date"]; !ok {
			t.Errorf("the refusal does not name due_date: %v", invalid.Fields)
		}
	})

	// EVERY referral counts back from the LETTER, sub-referrals included: the
	// seeded link type targets the letter alone, and the matrix carries the
	// sub-referral on the `parent_referral` link field instead. A referral
	// under a referral is refused by the LINK RULE (ValidateLink: the link
	// type does not allow a referral as target). Create applies the link rules
	// before drawing a reference, so the refusal burns no number. This pins
	// the refusal, so the narrow target list is a decision on record rather
	// than an omission.
	t.Run("a referral cannot be a record child of another referral", func(t *testing.T) {
		_, err := f.platformPilotTryCreate(t, platformPilotReferralTypeKey, stored, platformPilotReferralLinkKey, nil)
		if err == nil {
			t.Fatalf("a sub-referral was created under a referral; the seeded target list should be widened to match")
		}
		if !strings.Contains(err.Error(), "does not allow a target record of type") {
			t.Errorf("refused for an unexpected reason: %v", err)
		}
	})
}

// ── the polymorphic Task ────────────────────────────────────────────────────

// Addendum 1. "Hangs off anything, including across subsystems" is the literal
// sentinel "any", NOT an empty target list — an empty one permits nothing. So
// this hangs a Task off two UNRELATED types through the real create pipeline
// and asserts both succeed.
//
// Mutation: remove `parentTypeKeys` from platformTaskLinkKey's spec in
// database.platformPilotLinkTypes (the seed refuses it); or change platformAnyTargetType
// to any other string, which is accepted by the seed and refuses every Task.
func TestEoPilotTaskLinkAcceptsAnyTarget(t *testing.T) {
	f := platformPilotNewFixture(t)

	directive := f.platformPilotCreate(t, platformPilotDirectiveTypeKey, nil, "", nil)
	letter := f.platformPilotCreate(t, platformPilotIncomingTypeKey, nil, "", nil)

	for _, tc := range []struct {
		name   string
		parent *models.PlatformRecord
	}{
		{"a task under a directive (EO-DIR)", directive},
		{"a task under an incoming letter (EO-COM)", letter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, err := f.platformPilotTryCreate(t, platformPilotTaskTypeKey, tc.parent, platformPilotTaskLinkKey, nil)
			if err != nil {
				t.Fatalf("the universal task could not be hung off %s: %v", tc.parent.Reference, err)
			}
			links, err := f.repo.LinksFrom(context.Background(), task.ID)
			if err != nil {
				t.Fatalf("read the task's links: %v", err)
			}
			if len(links) != 1 || links[0].ToRecordID != tc.parent.ID || links[0].LinkTypeKey != platformPilotTaskLinkKey {
				t.Errorf("the task's links = %+v, want one %q link to %s", links, platformPilotTaskLinkKey, tc.parent.ID)
			}
		})
	}

	// The sentinel is on the TARGET only: the source is the Task type, so the
	// link type refuses a record of any other type trying to use it.
	t.Run("but the source is still only a task", func(t *testing.T) {
		_, err := f.platformPilotTryCreate(t, platformPilotReferralTypeKey, letter, platformPilotTaskLinkKey, nil)
		if err == nil {
			t.Fatalf("a referral was allowed to use the task's link type")
		}
		// The MESSAGE, not merely a failure: a create has many ways to fail
		// (a missing required field, a pattern that will not render), and any
		// of them would satisfy `err != nil` while proving nothing about the
		// source list. ValidateLink's own wording is what says the SOURCE was
		// what refused it.
		if !strings.Contains(err.Error(), "does not allow a source record of type") {
			t.Errorf("refused, but not by the link type's source list: %v", err)
		}
	})
}

// ── what the seeded endpoints and cardinality refuse ────────────────────────

// Every refusal here is services.ValidateLink reading a SEEDED row. A link
// type that permits nothing and one that permits everything both look
// plausible in the database; only a refusal and a permission together say
// which was seeded.
//
// Mutation: in database.platformPilotLinkTypes, give platformReferralLinkKey the parent
// type platformDirectiveTypeKey (or add it), and the first case stops refusing.
func TestEoPilotLinkTypesRefuseTheWrongEndpoints(t *testing.T) {
	f := platformPilotNewFixture(t)

	rec := func(typeKey string) *models.PlatformRecord {
		return &models.PlatformRecord{ID: uuid.New(), RecordTypeID: f.typeIDs[typeKey]}
	}

	tests := []struct {
		name    string
		link    string
		from    *models.PlatformRecord
		to      *models.PlatformRecord
		refused bool
	}{
		{"a referral under its letter", platformPilotReferralLinkKey, rec(platformPilotReferralTypeKey), rec(platformPilotIncomingTypeKey), false},
		{"a referral under another referral, which the numbering cannot express", platformPilotReferralLinkKey, rec(platformPilotReferralTypeKey), rec(platformPilotReferralTypeKey), true},
		{"a referral under a DIRECTIVE, which the matrix does not allow", platformPilotReferralLinkKey, rec(platformPilotReferralTypeKey), rec(platformPilotDirectiveTypeKey), true},
		{"an objection using the referral's link type", platformPilotReferralLinkKey, rec(platformPilotObjectionTypeKey), rec(platformPilotIncomingTypeKey), true},
		{"an assignment under a directive", platformPilotAssignmentLinkKey, rec(platformPilotAssignmentTypeKey), rec(platformPilotDirectiveTypeKey), false},
		{"an assignment under an execution plan", platformPilotAssignmentLinkKey, rec(platformPilotAssignmentTypeKey), rec(platformPilotPlanTypeKey), false},
		{"an assignment under a letter", platformPilotAssignmentLinkKey, rec(platformPilotAssignmentTypeKey), rec(platformPilotIncomingTypeKey), true},
		{"an execution plan under its directive", platformPilotPlanLinkKey, rec(platformPilotPlanTypeKey), rec(platformPilotDirectiveTypeKey), false},
		{"an execution plan under a draft study", platformPilotPlanLinkKey, rec(platformPilotPlanTypeKey), rec(platformPilotDraftTypeKey), true},
		{"a stage under its plan", platformPilotStageLinkKey, rec(platformPilotStageTypeKey), rec(platformPilotPlanTypeKey), false},
		{"a stage under the directive, skipping the plan", platformPilotStageLinkKey, rec(platformPilotStageTypeKey), rec(platformPilotDirectiveTypeKey), true},
		{"an objection under its draft study", platformPilotObjectionLinkKey, rec(platformPilotObjectionTypeKey), rec(platformPilotDraftTypeKey), false},
		{"a decision record under its draft study", platformPilotDecisionLinkKey, rec(platformPilotDecisionTypeKey), rec(platformPilotDraftTypeKey), false},
		{"a decision record under a letter", platformPilotDecisionLinkKey, rec(platformPilotDecisionTypeKey), rec(platformPilotIncomingTypeKey), true},
		{"an outgoing reply under its letter", platformPilotOutgoingLinkKey, rec(platformPilotOutgoingTypeKey), rec(platformPilotIncomingTypeKey), false},
		{"an outgoing reply under a draft study", platformPilotOutgoingLinkKey, rec(platformPilotOutgoingTypeKey), rec(platformPilotDraftTypeKey), true},
		{"a task under a stage, three levels down another subsystem", platformPilotTaskLinkKey, rec(platformPilotTaskTypeKey), rec(platformPilotStageTypeKey), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lt := f.linkTypes[tc.link]
			err := ValidateLink(&lt, tc.from, tc.to, nil)
			if tc.refused && err == nil {
				t.Errorf("link type %q permitted it", tc.link)
			}
			if !tc.refused && err != nil {
				t.Errorf("link type %q refused it: %v", tc.link, err)
			}
		})
	}

	// Cardinality: every pilot link type is `one`, counted per source record,
	// so a child cannot acquire a SECOND parent of the same link type.
	//
	// Mutation: write models.PlatformCardinalityMany on any spec.
	t.Run("a second parent of the same link type is refused", func(t *testing.T) {
		lt := f.linkTypes[platformPilotReferralLinkKey]
		child, first, second := rec(platformPilotReferralTypeKey), rec(platformPilotIncomingTypeKey), rec(platformPilotIncomingTypeKey)
		existing := []models.PlatformRecordLink{{
			ID: uuid.New(), FromRecordID: child.ID, FromRecordTypeID: child.RecordTypeID,
			ToRecordID: first.ID, ToRecordTypeID: first.RecordTypeID, LinkTypeKey: lt.Key,
		}}
		if err := ValidateLink(&lt, child, second, existing); err == nil {
			t.Errorf("cardinality %q let one referral hang off two letters", lt.Cardinality)
		}
		if err := ValidateLink(&lt, child, first, existing); err == nil {
			t.Errorf("the same link was accepted twice")
		}
	})
}

// ── what the seeded blocking rules refuse ───────────────────────────────────

// services.BlockingChildren over the SEEDED link types, asked both of spec
// §7.6's questions. The two are not interchangeable: the closure question is
// asked only on a move into a terminal state, the named one on every coded
// transition, and a child that blocks one does not block the other.
//
// Mutation: set `blocksClosure: false` on platformExecutionPlanLinkKey (or any of
// the four), or move platformObjectionLinkKey's rule to blocksClosure.
func TestEoPilotBlockingRulesRefuseUsingTheSeededLinkTypes(t *testing.T) {
	f := platformPilotNewFixture(t)

	tests := []struct {
		name string
		// childTypeKey hangs off parentTypeKey through link.
		childTypeKey string
		link         string
		blocksClose  bool
		blocksRaise  bool
	}{
		{"an open execution plan holds its directive open", platformPilotPlanTypeKey, platformPilotPlanLinkKey, true, false},
		{"an open assignment holds its parent open", platformPilotAssignmentTypeKey, platformPilotAssignmentLinkKey, true, false},
		{"an open referral holds its letter open", platformPilotReferralTypeKey, platformPilotReferralLinkKey, true, false},
		{"an open task holds its parent open", platformPilotTaskTypeKey, platformPilotTaskLinkKey, true, false},
		{"an open objection holds the RAISE, not the closure", platformPilotObjectionTypeKey, platformPilotObjectionLinkKey, false, true},
		{"a decision record holds nothing: it closes its parent", platformPilotDecisionTypeKey, platformPilotDecisionLinkKey, false, false},
		{"an outgoing reply holds nothing: it closes its parent", platformPilotOutgoingTypeKey, platformPilotOutgoingLinkKey, false, false},
		{"a plan stage holds nothing the client's document asks for", platformPilotStageTypeKey, platformPilotStageLinkKey, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lt := f.linkTypes[tc.link]
			parent := models.PlatformRecord{ID: uuid.New(), Reference: "PARENT"}
			child := models.PlatformRecord{ID: uuid.New(), RecordTypeID: f.typeIDs[tc.childTypeKey], Reference: "CHILD"}
			children := []models.PlatformRecord{child}
			links := []models.PlatformRecordLink{{
				ID: uuid.New(), FromRecordID: child.ID, FromRecordTypeID: child.RecordTypeID,
				ToRecordID: parent.ID, LinkTypeKey: lt.Key,
			}}
			lts := map[string]models.PlatformLinkType{lt.Key: lt}

			if got := len(BlockingChildren(children, links, lts, "")) > 0; got != tc.blocksClose {
				t.Errorf("blocks closure = %v, want %v", got, tc.blocksClose)
			}
			if got := len(BlockingChildren(children, links, lts, platformPilotRaiseToHECode)) > 0; got != tc.blocksRaise {
				t.Errorf("blocks %q = %v, want %v", platformPilotRaiseToHECode, got, tc.blocksRaise)
			}
			// A CLOSED child blocks nothing, whichever rule it carries: that
			// is how the parent is ever released.
			closedChild := child
			now := time.Now()
			closedChild.ClosedAt = &now
			if got := BlockingChildren([]models.PlatformRecord{closedChild}, links, lts, ""); len(got) != 0 {
				t.Errorf("a closed child still blocks closure")
			}
			if got := BlockingChildren([]models.PlatformRecord{closedChild}, links, lts, platformPilotRaiseToHECode); len(got) != 0 {
				t.Errorf("a closed child still blocks %q", platformPilotRaiseToHECode)
			}
		})
	}
}

// The closure rule through the WHOLE transition pipeline: an open Referral
// really does refuse to let its letter close, and closing the referral
// releases it.
//
// Mutation: set `blocksClosure: false` on platformReferralLinkKey.
func TestEoPilotOpenReferralBlocksTheLetterClosing(t *testing.T) {
	f := platformPilotNewFixture(t)
	ctx := context.Background()

	letter := f.platformPilotCreate(t, platformPilotIncomingTypeKey, nil, "", nil)
	referral := f.platformPilotCreate(t, platformPilotReferralTypeKey, letter, platformPilotReferralLinkKey, nil)

	_, err := f.transits.Execute(ctx, letter, f.closeID[platformPilotIncomingTypeKey], f.actor, models.PlatformTransitionInput{Comment: "closing"})
	if !errors.Is(err, ErrPlatformTransitionBlocked) {
		t.Fatalf("closing a letter with an open referral returned %v, want ErrPlatformTransitionBlocked", err)
	}

	if _, err := f.transits.Execute(ctx, referral, f.closeID[platformPilotReferralTypeKey], f.actor, models.PlatformTransitionInput{Comment: "answered"}); err != nil {
		t.Fatalf("close the referral: %v", err)
	}
	fresh, err := f.repo.GetByID(ctx, letter.ID, letter.RecordTypeID)
	if err != nil || fresh == nil {
		t.Fatalf("re-read the letter: %v", err)
	}
	if _, err := f.transits.Execute(ctx, fresh, f.closeID[platformPilotIncomingTypeKey], f.actor, models.PlatformTransitionInput{Comment: "closing"}); err != nil {
		t.Fatalf("closing the letter once its referral is closed: %v", err)
	}
}

// The closure rule through the whole pipeline a SECOND time, for the
// polymorphic link type — because the mechanism differs by target type: the
// Referral's letter is permitted by an id in the list, a Task's parent by the
// "any" sentinel, which is a different branch of services.platformTypeAllowed. A
// task holding a DIRECTIVE open is also the matrix's own example of
// "partial closure is not closure" (spec §7.6, EO-DIR).
//
// Mutation: set `blocksClosure: false` on platformTaskLinkKey in
// database.platformPilotLinkTypes.
func TestEoPilotOpenTaskBlocksTheDirectiveClosing(t *testing.T) {
	f := platformPilotNewFixture(t)
	ctx := context.Background()

	directive := f.platformPilotCreate(t, platformPilotDirectiveTypeKey, nil, "", nil)
	task := f.platformPilotCreate(t, platformPilotTaskTypeKey, directive, platformPilotTaskLinkKey, nil)

	_, err := f.transits.Execute(ctx, directive, f.closeID[platformPilotDirectiveTypeKey], f.actor, models.PlatformTransitionInput{Comment: "closing"})
	if !errors.Is(err, ErrPlatformTransitionBlocked) {
		t.Fatalf("closing a directive with an open task returned %v, want ErrPlatformTransitionBlocked", err)
	}
	if !strings.Contains(err.Error(), task.Reference) {
		t.Errorf("the refusal does not name the task holding it open (%s): %v", task.Reference, err)
	}

	if _, err := f.transits.Execute(ctx, task, f.closeID[platformPilotTaskTypeKey], f.actor, models.PlatformTransitionInput{Comment: "done"}); err != nil {
		t.Fatalf("close the task: %v", err)
	}
	fresh, err := f.repo.GetByID(ctx, directive.ID, directive.RecordTypeID)
	if err != nil || fresh == nil {
		t.Fatalf("re-read the directive: %v", err)
	}
	if _, err := f.transits.Execute(ctx, fresh, f.closeID[platformPilotDirectiveTypeKey], f.actor, models.PlatformTransitionInput{Comment: "closing"}); err != nil {
		t.Fatalf("closing the directive once its task is closed: %v", err)
	}
}

// THE BRANCH THAT HAS NEVER RUN. blocks_parent_transition_key was implemented
// in Plan 1 and left unseeded, so no seeded configuration has ever exercised
// it. This drives it through the real transition pipeline: an open Objection
// refuses the raise to H.E. and does NOT refuse the study's closure, which is
// exactly what the client's matrix says and the opposite of what
// blocks_parent_closure would do.
//
// THE WORKFLOW IS THIS TEST'S OWN — Task A5 seeds the real one — but the
// transition CODE is the shared constant the seed names, so a disagreement
// between the two tasks shows up here as a rule that stops refusing.
//
// Mutation: change the seed's platformDraftRaiseToHETransitionCode to anything else
// (the first half stops refusing); or give the link type blocksClosure instead
// (the second half starts refusing).
func TestEoPilotOpenObjectionBlocksTheRaiseToHEAndNotTheClosure(t *testing.T) {
	f := platformPilotNewFixture(t)
	ctx := context.Background()

	study := f.platformPilotCreate(t, platformPilotDraftTypeKey, nil, "", nil)
	if _, err := f.platformPilotTryCreate(t, platformPilotObjectionTypeKey, study, platformPilotObjectionLinkKey, nil); err != nil {
		t.Fatalf("create the objection: %v", err)
	}

	_, err := f.transits.Execute(ctx, study, f.raiseID[platformPilotDraftTypeKey], f.actor, models.PlatformTransitionInput{Comment: "raising"})
	if !errors.Is(err, ErrPlatformTransitionBlocked) {
		t.Fatalf("raising a study with an open objection returned %v, want ErrPlatformTransitionBlocked", err)
	}

	fresh, err := f.repo.GetByID(ctx, study.ID, study.RecordTypeID)
	if err != nil || fresh == nil {
		t.Fatalf("re-read the study: %v", err)
	}
	if _, err := f.transits.Execute(ctx, fresh, f.closeID[platformPilotDraftTypeKey], f.actor, models.PlatformTransitionInput{Comment: "withdrawn"}); err != nil {
		t.Fatalf("an open objection blocked the study's CLOSURE, which the matrix says it must not: %v", err)
	}
}
