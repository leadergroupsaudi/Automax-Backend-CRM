package database

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"reflect"
	"sort"
	"strings"

	"github.com/automax/backend/internal/config"
	"github.com/automax/backend/internal/database/migrations"
	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ── the matrix-to-engine key map ────────────────────────────────────────────

// platformMatrixKeyEntry is one row of the translation table.
type platformMatrixKeyEntry struct {
	engineKey string
	// isColumn: the engine stores the value in a column of platform_records, not in
	// the values bag.
	isColumn bool
	// isEngineManaged: the engine owns this key — record identity
	// (ticket_type) or workflow state (state). The BASE type does seed
	// definitions named record_type_id and state_id (both engine-written), so
	// this does NOT mean "there is no definition"; it means a pilot type must
	// never declare one, because the engine, not a form, decides the value.
	isEngineManaged bool
}

// platformMatrixKeys is the client field matrix's spelling of the seventeen
// inherited keys, mapped to the engine's, PLUS the type-specific renames a
// pilot type needs. The inherited block is deliberately TOTAL over the
// seventeen — the keys spelled identically are listed too — so that
// TestPlatformMatrixKeyCoversTheBaseType can prove it covers exactly the keys the
// base type seeds; that test reads the inherited seventeen and is unaffected
// by entries below them. The six renames are the plan's Global Constraints
// table.
var platformMatrixKeys = map[string]platformMatrixKeyEntry{
	"reference":  {"reference", true, false},
	"subject_ar": {"subject_ar", true, false},
	"subject_en": {"subject_en", true, false},
	"priority":   {"priority", true, false},
	"source":     {"source", true, false},
	"due_date":   {"due_date", true, false},

	"change_reason": {"change_reason", true, false},
	"delay_reason":  {"delay_reason", true, false},

	// The six renames.
	"classification":   {"sensitivity", true, false},
	"owner_department": {"owning_body_id", true, false},
	"assigned_user":    {"assigned_user_id", true, false},
	"closed_on":        {"closed_at", true, false},
	"created_by":       {"created_by_id", true, false},
	"parent_ticket":    {"parent_record_id", true, false},

	// The two with no field of their own. The engine key is still reported
	// so a caller can say what the matrix key MEANS.
	"ticket_type": {"record_type_id", true, true},
	"state":       {"state_id", true, true},

	// `attachments` is a VALUES-BAG key like any other, and a pilot type may
	// declare it. It was marked engine-managed in Task A1 and that was wrong:
	// it is absent from services.platformEngineOwnedKeys, from
	// services.platformRecordColumnWriters and from services.platformFlattenStored, so
	// platformApplyValues routes it into the bag exactly as it routes a user field.
	// models.PlatformTransitionInput.Attachments is the same field reached another
	// way: services.platformFileAttachments merges the ids a transition carries
	// INTO this bag key (Task C3; until then they were checked for presence
	// and dropped). The
	// consequence of the old marking was concrete: the matrix marks
	// `attachments` **Yes** on Incoming Correspondence and the seed could not
	// say so, so the pilot would file a government letter with no letter
	// attached. Corrected in A2's fix round.
	"attachments": {"attachments", false, false},

	// TYPE-SPECIFIC RENAMES. The table above is total over the seventeen
	// INHERITED keys; these are keys one pilot type spells its own way for a
	// field the engine already has. A type-specific key is normally the
	// engine's key already (the fall-through below), so an entry here is a
	// deliberate statement that two names are one field.
	//
	// TASK A3's five. Each is a matrix cell an ENGINE MECHANISM reads or
	// writes UNDER A DIFFERENT SPELLING — four of them an platform_records COLUMN,
	// and one (`visibility`) a values-bag key the repository reads by a name
	// of its own. Seeded under the matrix spelling, the four WRITTEN ones
	// would be values-bag keys that shadow nothing, sitting empty beside the
	// column the engine had already written; the one READ one would be a
	// confidentiality control that looks configured while the mechanism
	// searches for a word that is not there. Nothing reports either. See
	// platformEngineKeyDecisions, which names the mechanism for each, says which
	// direction the value travels, and is checked against the seeded rows.
	//
	// Referral's `deadline` is "Derived / Counted back from the sender's
	// deadline" (matrix:300) and services.DeriveDeadlineFromParent, the only
	// mechanism that derives one, writes the child's rec.DueDate COLUMN.
	"deadline": {"due_date", true, false},
	// Decision Record's `decision_number` and Outgoing Reply's `out_ref` are
	// both "Auto number / Auto" with the type's OWN reference pattern in the
	// Options cell (DEC-YYYY-NNN at matrix:171, OUT-YYYY-NNNN at matrix:316).
	// That is the engine's `reference`: platformRecordService.allocateReference
	// renders the type's ReferencePattern into rec.Reference on create. A
	// second auto-number field beside it would be a number nothing allocates.
	"decision_number": {"reference", true, false},
	"out_ref":         {"reference", true, false},
	// Decision Record's `source_study` is "Link (ticket) / Auto / The parent
	// draft study" (matrix:179) — the record's parent, which is
	// parent_record_id, taken from the create request.
	"source_study": {"parent_record_id", true, false},
	// Referral's `visibility` is the one rename that is NOT a column, and it
	// is why this table's rule is "a different SPELLING" rather than "a
	// column". Spec §7.11's row-level visibility is LIVE and reads one values
	// key: repository.platformVisibleToKey = "visible_to"
	// (internal/repository/platform_record_repository.go:295), enforced by
	// applyPlatformRecordVisibility against PlatformRecordFilter.VisibleToDepartmentIDs,
	// which the record handler sets from the caller's bodies on every list
	// path. That constant's own doc comment quotes this matrix row: "the
	// values key a record carries when it is restricted to one body".
	//
	// Seeded as `visibility` the field is a values-bag key the engine has
	// never heard of: the configuration would LOOK like a confidentiality
	// control while every Referral shipped unrestricted, in a government
	// register, with nothing reporting it — and models.ValidateTypeEdit makes
	// the key permanent at the first Referral record, short of §7.14's
	// confirmed destructive edit.
	"visibility": {"visible_to", false, false},

	// `sender_deadline` IS the engine's due_date for Incoming Correspondence.
	// The matrix says of it "every internal clock is derived from this date"
	// (eo-field-matrix.md:282) and of its Referral child "Deadline derived
	// from the parent, not typed" — and the only mechanism that derives a
	// child's deadline, services.DeriveDeadlineFromParent, reads
	// parent.DueDate, THE COLUMN, and nothing else. Seeded as a values-bag key
	// it would be a second date the clerk types beside due_date, with every
	// derived child deadline silently absent. See platformConditionalDecisions.
	"sender_deadline": {"due_date", true, false},
}

// platformMatrixKey translates a key as the client's field matrix spells it into the
// engine's. A pilot type's fields must be seeded under engineKey.
//
// WHAT GOES WRONG WITHOUT IT depends on which way the value travels, and the
// column story is only one of the two. A key the engine WRITES, seeded under
// the matrix spelling, lands in the values bag and shadows nothing: the clerk
// reads an empty field beside the column the engine already filled. A key the
// engine READS — Referral's `visibility`, which the repository knows as
// `visible_to` — is worse: the configuration looks enforced while the
// mechanism searches for a word that is not there. See platformEngineKeyDecisions.
//
//	isColumn        — the value lives in an platform_records column.
//	isEngineManaged — the engine owns the key (see platformMatrixKeyEntry).
//
// THE RULE: declare a field for a matrix key iff !isColumn && !isEngineManaged.
// Every column key is already declared by the base type (override it only to
// narrow it, under engineKey); an engine-managed key is never declared.
//
// A key the table does not know passes through unchanged as a values-bag key
// (isColumn false, isEngineManaged false): type-specific matrix keys are the
// engine's keys already.
func platformMatrixKey(matrixKey string) (engineKey string, isColumn bool, isEngineManaged bool) {
	if e, ok := platformMatrixKeys[matrixKey]; ok {
		return e.engineKey, e.isColumn, e.isEngineManaged
	}
	return matrixKey, false, false
}

// ── the untranslated-label marker ───────────────────────────────────────────

// platformUntranslatedLabel sets a field's Label and LabelAr from ONE English
// string and marks it as awaiting Arabic sign-off. The English text stands in
// for the Arabic: a visibly-English label is findable by a person and by the
// query below, where an empty one would render as a blank form row.
//
// The marker is the platform_field_defs.ar_untranslated column; see
// platformUntranslatedFields for the query and the report for why a column rather
// than a help-text prefix.
func platformUntranslatedLabel(d models.PlatformFieldDef, english string) models.PlatformFieldDef {
	d.Label = english
	d.LabelAr = english
	d.ArUntranslated = true
	return d
}

// platformUntranslatedField names one field awaiting Arabic sign-off.
//
// ID and Label are here for the SIGN-OFF ROUTE (handlers.PlatformSignoffHandler),
// which answers the same question over HTTP and must name a row the operator
// can then discharge; the boot report prints only the count. They come from
// the SAME query so that the log line and the route cannot drift apart —
// which is the whole reason PlatformUntranslatedLabels below is a wrapper rather
// than a second copy of this SQL.
type platformUntranslatedField struct {
	ID       uuid.UUID
	TypeKey  string
	FieldKey string
	Label    string
}

// platformUntranslatedFields is the set, in a stable order.
func platformUntranslatedFields(db *gorm.DB) ([]platformUntranslatedField, error) {
	var out []platformUntranslatedField
	err := db.Table("platform_field_defs AS f").
		Select("f.id AS id, t.key AS type_key, f.key AS field_key, f.label AS label").
		Joins("JOIN platform_record_types t ON t.id = f.record_type_id AND t.deleted_at IS NULL").
		Where("f.ar_untranslated = ? AND f.deleted_at IS NULL", true).
		Order("t.key, f.sort_order, f.key").
		Scan(&out).Error
	if err != nil {
		return nil, fmt.Errorf("list untranslated field labels: %w", err)
	}
	return out, nil
}

// ── the pilot seed ──────────────────────────────────────────────────────────

// platformSmokeTypeKeys are the two record types of Plan 1's smoke configuration.
var platformSmokeTypeKeys = []string{platformSmokeParentTypeKey, platformSmokeChildTypeKey}

// seedPlatformPilot applies Plan 2's configuration on top of the platform seed. In
// this task that is the scaffolding only: it removes Plan 1's smoke
// configuration and marks the inherited labels as awaiting Arabic sign-off.
// Later tasks add their types as further steps of platformSeedPilotTx.
//
// Same shape as seedPlatformEngine and for the same reason: a cheap check outside
// the transaction is the boot fast path, and everything else runs inside one
// transaction with every step returning its error, so a half-applied pilot
// seed cannot leave a marker that says it is done.
//
// It must run AFTER seedPlatformEngine (it removes what that seed wrote).
func seedPlatformPilot(db *gorm.DB) {
	// Nothing to build on until the platform seed has written the base type.
	var base int64
	if err := db.Model(&models.PlatformRecordType{}).Where("key = ?", platformBaseTypeKey).Count(&base).Error; err != nil {
		log.Printf("EO pilot seed: could not check for record type %q: %v", platformBaseTypeKey, err)
		return
	}
	if base == 0 {
		return
	}
	// THE OBLIGATION REPORTS RUN ON EVERY BOOT. They are DEFERRED, and
	// deliberately: every return below this line is a path on which no seed
	// step applied, and those are exactly the boots — every boot after the
	// first — on which an operator still needs the lists. They used to sit
	// at the bottom of this function, under the `!needed` return, so the
	// three sign-off lists the client round depends on could be read only
	// from the log of the day the database was created. Three separate tasks
	// each added a report and each inherited the same one-shot gate.
	//
	// DO NOT MOVE THEM BACK BELOW A RETURN, and do not fold them into
	// platformSeedPilotTx. They READ; they write nothing, so there is no
	// transaction to join and nothing to be idempotent about.
	// (TestSeedPlatformPilotReportsOnEveryBoot calls seedPlatformPilot twice and requires
	// all three lines the second time, which no test on a fresh database can
	// catch.)
	//
	// The defer covers the failure path too. A seed that rolled back leaves
	// the database as it was, and the lists then describe what is really
	// configured — which is what an operator reading the failure needs.
	defer platformReportPilotObligations(db)

	needed, err := platformPilotSeedNeeded(db)
	if err != nil {
		log.Printf("EO pilot seed: could not check whether it is needed: %v", err)
		return
	}
	if !needed {
		return
	}
	log.Println("Applying the EO pilot configuration...")
	if err := db.Transaction(platformSeedPilotTx); err != nil {
		log.Printf("EO pilot seed FAILED and was rolled back: %v", err)
		log.Printf("EO pilot: PILOT CONFIGURATION WAS NOT APPLIED. This will repeat on every boot until the cause is removed.")
		return
	}
}

// platformReportPilotObligations writes the boot-time lists the client sign-off
// round reads: the field labels awaiting Arabic, the workflow states and
// transitions awaiting confirmation, the capability inputs the configuration
// does not yet provide, the record types whose capability configuration an
// administrator has edited, the types with no live permission codes, the
// roles that hold an Platform module permission and no per-type code — and will
// therefore see an empty register — and the file fields relaxed for want of
// Documenta.
//
// It is SEPARATE FROM THE SEED because it is not part of it: it answers "what
// does this database still owe the client", which is a question about the
// database as it stands, not about what this boot happened to apply. Each
// report reports its own error and none can stop another.
func platformReportPilotObligations(db *gorm.DB) {
	if set, err := platformUntranslatedFields(db); err != nil {
		log.Printf("EO pilot seed: %v", err)
	} else if len(set) > 0 {
		log.Printf("EO pilot: %d field labels await Arabic sign-off (platform_field_defs.ar_untranslated)", len(set))
	}
	platformLogUnconfirmedStateMachines(db)
	platformLogCapabilityInputGaps(db)
	platformLogCapabilitiesAnAdministratorHasEdited(db)
	platformLogTypesWithNoLiveCodes(db)
	platformLogRolesWithNoTypeCodes(db)
	platformLogFileFieldsAwaitingDocumenta(db)
}

// platformPilotStep is one unit of the pilot seed.
//
// Whether a step has run is recorded in a DURABLE row (models.PlatformSeedStep, one
// per step key), written in the same transaction as the step's own work. It is
// never inferred from what the database currently contains: an inference such
// as "a smoke type exists" is true only until the step has run once, after
// which the fast path would shut and every step added later would never
// execute on a database that had already booted an earlier version.
//
// ADDING A STEP: append it to platformPilotSteps. That is the whole of it — the fast
// path compares applied rows with the number of ONE-SHOT steps, so a new step
// reopens it on every existing database by construction, and there is no
// predicate to forget. (TestPlatformPilotRunsAStepAddedAfterTheOthersWereApplied
// pins this.)
//
// ADDING A RECORD TYPE: appending a step is also how a twelfth record type
// arrives, and the applied row is then the wrong gate for the two steps whose
// JOB IS TO COVER EVERY TYPE. `seed_type_permissions` and
// `enable_capabilities` already have applied rows on every existing database,
// so under a pure one-shot gate the new type would silently get no permission
// codes and no capability configuration — everywhere except CI. Those two are
// marked CONVERGENT: they are never gated on an applied row, they are asked
// `pending` instead, and they run whenever the answer is yes. The class is
// the one Task A6 fixed a single instance of (see the comment on
// TestEoEveryConcreteTypeHasItsThreePermissions); this is the class.
//
// WHICH KIND IS A NEW STEP? One-shot, unless the step's own description is
// "every X must have a Y". A one-shot step does something ONCE to the
// database as it was (re-marking labels an administrator has since approved
// is the harm it prevents); a convergent step restates a rule that must hold
// for whatever the configuration now contains, and must therefore be
// idempotent, incremental, and cheap to ask.
//
// THE KEY IS A PERMANENT IDENTIFIER, NOT A DESCRIPTION, AND MUST NEVER BE
// RENAMED. It is the whole of what "this step has run" means: the applied row
// is keyed on it, nothing else is compared, and a renamed key is therefore a
// step that has never run. On every existing database the step would execute
// again — for "mark_base_labels_unsigned" that means re-marking labels the
// client has since approved, and for a type-seeding step it means a key
// collision that rolls the whole pilot seed back on every boot. Reword the
// comment, never the key. Two entries sharing a key are the same failure seen
// from the other side: len(platformPilotSteps) then exceeds the number of applied
// rows that can ever exist, so the fast path stays open for ever with no log
// and no error (TestPlatformPilotStepKeysAreUnique).
//
// run returns done=false when it deliberately did nothing and wants to be
// asked again next boot (smoke types kept because they hold records). A
// convergent step's done is ignored: `pending` is the only thing that decides
// whether it runs, and there is no row for it to write.
type platformPilotStep struct {
	key string
	run func(tx *gorm.DB) (done bool, err error)

	// convergent marks a step that must cover whatever the configuration now
	// contains rather than happen once. It is NEVER gated on an applied row
	// and never writes one; `pending` is its whole gate. See ADDING A RECORD
	// TYPE above. (TestEveryConvergentStepIsAskedWhetherItHasWork pins the
	// pairing with `pending`.)
	convergent bool

	// pending reports whether a convergent step has work to do. It must be
	// CHEAP — it is on the boot fast path — and it must answer from the
	// database's own content, which is the point: content is what a new
	// record type changes. Required for a convergent step, and nil for a
	// one-shot one. It is given the transaction when the seed runs, so a
	// convergent step sees what the steps before it wrote in the same
	// transaction.
	pending func(db *gorm.DB) (bool, error)
}

var platformPilotSteps = []platformPilotStep{
	{key: "remove_smoke_configuration", run: platformRemoveSmokeConfiguration},
	{key: "mark_base_labels_unsigned", run: func(tx *gorm.DB) (bool, error) { return true, platformMarkBaseLabelsUnsigned(tx) }},
	{key: "seed_root_types", run: platformSeedRootTypes},
	{key: "seed_child_types", run: platformSeedChildTypes},
	{key: "seed_link_types", run: platformSeedLinkTypes},
	// ADDENDUM 1: the workflows MUST be seeded from here. Task A4's
	// TestEoBlockedTransitionNamesATransitionItsWorkflowHas calls
	// seedPlatformPilot and checks only the workflows that call creates, so a
	// workflow seeded from a function this list does not reach would leave
	// that guard vacuous for ever — and the guard exists precisely to catch a
	// raise-to-H.E. transition seeded under the wrong code.
	{key: platformSeedWorkflowsStepKey, run: platformSeedPilotWorkflows},
	// TASK A6. The per-type permission codes come FIRST because they are
	// independent of everything after them and must exist for every concrete
	// type the seed has created by now; the capability enablement comes LAST
	// because it is the step that decides whether those types are usable, and
	// it removes a field definition an earlier step wrote.
	{key: platformSeedTypePermissionsStepKey, run: platformSeedPilotTypePermissions,
		convergent: true, pending: platformTypePermissionsPending},
	{key: platformEnableCapabilitiesStepKey, run: platformEnableCapabilities,
		convergent: true, pending: platformCapabilitiesPending},
	// TASK A7. A STEP OF ITS OWN, not a field on platformTransitionSpec: the
	// `seed_workflows` applied row already exists on every database that has
	// booted Task A5, so a spawn_record action folded into that step would be
	// written on a fresh database and on no real one. It comes LAST because it
	// reads what every step before it wrote — the transition A5 seeded, the
	// link type A4 seeded, and the field definitions of the target type AS
	// TASK A6 LEFT THEM, which is the check the plan names.
	{key: platformSeedSpawnActionsStepKey, run: platformSeedPilotSpawnActions},
	// TASK B2. ONE-SHOT, and appended LAST because it edits what the type
	// steps wrote and must see their final requiredness — including the
	// at-closure arming platformRequireAtClosureState performs inside
	// seed_workflows. It relaxes the six file fields that B1's upload route
	// cannot supply an id for while Platform Documenta is disabled, four demanded
	// at creation and two at a closing transition; see
	// platformFileFieldsRelaxedUntilDocumenta for the ruling and for how to
	// re-tighten, including what only a §7.14 confirmed edit can do and what
	// no route can do at all.
	// It is deliberately NOT convergent: restoring one of these fields is an
	// administrator's edit, and a convergent step would undo it on the next
	// boot.
	{key: platformRelaxFileRequirednessStepKey, run: platformRelaxFileRequirednessUntilDocumenta},
	// TASK B1 (remediation). CONVERGENT: platform_decision_record.keywords names the
	// lookup category `platform_subject_taxonomy` as its option source, and without
	// that category no Decision Record can be created. The step restates a
	// rule that must hold for whatever the database now contains ("the
	// category, and each of these values, exists"), so it is gated on
	// `pending`, never on an applied row, and adds only what is missing.
	{key: platformSeedSubjectTaxonomyStepKey, run: platformSeedSubjectTaxonomy,
		convergent: true, pending: platformSubjectTaxonomyPending},
	// TASK B5 (remediation). TWO ONE-SHOT STEPS, deliberately not convergent:
	// each is a GRANT, and a grant an administrator later revokes is a
	// deliberate act the next boot must not reinstate. They come after
	// seed_type_permissions, whose codes the second one hands out.
	{key: platformGrantWorkflowsViewStepKey, run: platformGrantWorkflowsViewToPlatformAdmin},
	{key: platformGrantProcessRoleRegistersStepKey, run: platformGrantProcessRoleRegisters},
	// ONE-SHOT, after the step above, for the same reason: a grant. The client
	// decided on 2026-11-25 that oversight bypasses body-scoping; this grants
	// Head of Office the permission AND restores eo:platform_referral:view.
	{key: platformGrantHeadOfOfficeOversightStepKey, run: platformGrantHeadOfOfficeOversight},
	// TASK B6 (remediation). ONE-SHOT, and after the relaxation it follows:
	// it moves the create-time file fields B2 relaxed to `at_state`, each
	// required at a named non-terminal state of its OWN workflow, derived
	// per field from the client's matrix rather than from a position in the
	// machine. Three of the four moved; platform_objection.proof did not, for want
	// of a non-terminal state to attach it to. See platformFileFieldsMovedToState
	// for the ruling and its operational cost.
	{key: platformMoveFileRequirementToStateStepKey, run: platformMoveFileRequirementToState},
	// ONE-SHOT. The Directive's inherited `source` is overridden by a field
	// derived from `directive_origin`, so its create form asks the question
	// once. See platformDeriveDirectiveSource.
	{key: platformDeriveDirectiveSourceStepKey, run: platformDeriveDirectiveSource},
	// ONE-SHOT. The Execution Plan's approval record is asked for when the
	// plan is approved, not when it is drafted. See platformPlanApprovalAtState.
	{key: platformPlanApprovalAtStateStepKey, run: platformPlanApprovalAtState},
	// ONE-SHOT. plan_route on the Directive, for databases whose Directive
	// was configured before the entry existed. See platformEnableDirectivePlanRoute.
	{key: platformEnableDirectivePlanRouteStepKey, run: platformEnableDirectivePlanRoute},
	// ONE-SHOT. The Directive keeps Assigned user and drops Responsible
	// officer; the Directive -> Task map follows. See
	// platformDirectiveAssigneeReplacesResponsibleOfficer.
	{key: platformDirectiveAssigneeStepKey, run: platformDirectiveAssigneeReplacesResponsibleOfficer},
	// ONE-SHOT, after the step above, which still rewrites the map's
	// `source` on a database that has not run it. The inherited `source`
	// field is removed; Directive source is the only one. See
	// platformRemoveInheritedSource.
	{key: platformRemoveInheritedSourceStepKey, run: platformRemoveInheritedSource},
	{key: platformGrantClassificationClearanceStepKey, run: platformGrantClassificationClearance},
	{key: platformPlanInheritsDirectiveStepKey, run: platformPlanInheritsDirectiveFields},
	{key: platformPlanInheritsSubjectSourceStepKey, run: platformPlanInheritsDirectiveSubjectAndSource},
	{key: platformPlanSubjectsEditableStepKey, run: platformPlanSubjectsEditable},
	{key: platformAssignmentInheritsDirectiveStepKey, run: platformAssignmentInheritsDirectiveFields},
	{key: platformTaskInheritsDirectiveStepKey, run: platformTaskInheritsDirectiveFields},
	{key: platformTaskCompletionFromStateStepKey, run: platformTaskCompletionFromState},
	{key: platformAssignmentCompletionFromTasksStepKey, run: platformAssignmentCompletionFromTasks},
	{key: platformTaskDueDateEnteredStepKey, run: platformTaskDueDateEntered},
	{key: platformScheduleDueDatesStepKey, run: platformScheduleDueDates},
	{key: platformEscalationLadderStepKey, run: platformEscalationLadder},
	// Client's 2026-11-27 Arabic sign-off. CONVERGENT, and placed LAST so it
	// reads the catalogue as every step above has shaped it: overwrites
	// label_ar only where it still equals the English placeholder, so a
	// translation an administrator has since edited by hand stays. See
	// seed_platform_arabic.go for the map and the per-table queries.
	{key: platformApplyArabicLabelsStepKey, run: platformApplyArabicLabels,
		convergent: true, pending: platformApplyArabicLabelsPending},
}

// The two step keys Task A6 adds. They are PERMANENT identifiers, like every
// other key in the list above, and they MUST NOT BE REUSED for anything else.
//
// Both steps are CONVERGENT, so nothing reads their applied rows any more.
// Databases that booted Task A6 under the one-shot gate still carry a row for
// each; those rows are inert, and are deliberately left in place rather than
// deleted — a key that is never compared cannot be wrong, and a delete would
// be a migration bought for nothing. What it does mean is that neither key may
// later become a one-shot step: its row already exists, so such a step would
// be skipped on every database that has booted today's code.
const (
	platformSeedTypePermissionsStepKey = "seed_type_permissions"
	platformEnableCapabilitiesStepKey  = "enable_capabilities"
)

// platformPilotSeedNeeded is the fast path: one count of applied-step rows for the
// one-shot steps, and then each convergent step's own cheap question.
//
// The convergent steps are asked ONLY when every one-shot step has applied.
// When one has not, the seed is running anyway and there is nothing to decide.
func platformPilotSeedNeeded(db *gorm.DB) (bool, error) {
	keys := make([]string, 0, len(platformPilotSteps))
	for _, st := range platformPilotSteps {
		if st.convergent {
			continue
		}
		keys = append(keys, st.key)
	}
	var applied int64
	if err := db.Model(&models.PlatformSeedStep{}).Where("key IN ?", keys).Count(&applied).Error; err != nil {
		return false, err
	}
	if applied < int64(len(keys)) {
		return true, nil
	}
	for _, st := range platformPilotSteps {
		if !st.convergent {
			continue
		}
		open, err := st.pending(db)
		if err != nil {
			return false, fmt.Errorf("ask step %q whether it has work to do: %w", st.key, err)
		}
		if open {
			return true, nil
		}
	}
	return false, nil
}

func platformSeedPilotTx(tx *gorm.DB) error {
	for _, st := range platformPilotSteps {
		// A convergent step has no applied row to consult and writes none:
		// it is asked, in the transaction, whether the configuration as the
		// steps before it have just left it still needs it.
		if st.convergent {
			if err := platformRunConvergentStep(tx, st); err != nil {
				return err
			}
			continue
		}
		var n int64
		if err := tx.Model(&models.PlatformSeedStep{}).Where("key = ?", st.key).Count(&n).Error; err != nil {
			return fmt.Errorf("check step %q: %w", st.key, err)
		}
		if n > 0 {
			continue
		}
		done, err := st.run(tx)
		if err != nil {
			return fmt.Errorf("step %q: %w", st.key, err)
		}
		if !done {
			continue
		}
		if err := tx.Create(&models.PlatformSeedStep{Key: st.key}).Error; err != nil {
			return fmt.Errorf("record step %q: %w", st.key, err)
		}
	}

	// THE SECOND CONVERGENT PASS, and why there are two.
	//
	// A convergent step is asked once AT ITS POSITION in the list, because
	// `seed_spawn_actions` reads the field definitions `enable_capabilities`
	// leaves behind and must therefore run after it.
	//
	// It is asked again AFTER THE WHOLE LIST, because appending a step is how
	// the mechanism says a later change is made — including a twelfth record
	// type — and an appended step comes after both convergent steps. Without
	// this pass the new type would wait for the NEXT boot to get its
	// permission codes and its capability configuration, which is a database
	// that is briefly wrong in a way nothing announces. Asking twice costs
	// two cheap queries when there is nothing to do.
	for _, st := range platformPilotSteps {
		if !st.convergent {
			continue
		}
		if err := platformRunConvergentStep(tx, st); err != nil {
			return err
		}
	}
	return nil
}

// platformRunConvergentStep asks a convergent step whether it has work and runs it
// if so. Its `done` is discarded: there is no applied row to write, and a
// step that did nothing will simply be asked again.
func platformRunConvergentStep(tx *gorm.DB, st platformPilotStep) error {
	open, err := st.pending(tx)
	if err != nil {
		return fmt.Errorf("ask step %q whether it has work to do: %w", st.key, err)
	}
	if !open {
		return nil
	}
	if _, err := st.run(tx); err != nil {
		return fmt.Errorf("step %q: %w", st.key, err)
	}
	return nil
}

// platformMarkBaseLabelsUnsigned marks the base type's inherited labels as awaiting
// sign-off: the Arabic on them was written by an implementer, not supplied by
// the client (docs/superpowers/eo-plan1-carry-forward.md). It is a one-shot
// step guarded ONLY by its applied-step row, so it fills in a database that
// predates the column and can never re-mark a label an administrator has since
// approved, however many labels remain marked. (A fresh database is marked at
// creation by platformBaseFieldDefs; this is then a harmless first run.)
func platformMarkBaseLabelsUnsigned(tx *gorm.DB) error {
	var base models.PlatformRecordType
	if err := tx.Where("key = ?", platformBaseTypeKey).Limit(1).Find(&base).Error; err != nil {
		return fmt.Errorf("read base record type: %w", err)
	}
	if base.ID == uuid.Nil {
		return nil
	}
	if err := tx.Model(&models.PlatformFieldDef{}).Where("record_type_id = ?", base.ID).
		Update("ar_untranslated", true).Error; err != nil {
		return fmt.Errorf("mark inherited labels: %w", err)
	}
	return nil
}

// ── Task B2: the file fields that nothing can fill ──────────────────────────

// platformRelaxFileRequirednessStepKey is a PERMANENT identifier, like every key in
// platformPilotSteps, and must never be renamed or reused: the applied row keyed on
// it is the whole of what "this step has run" means, and the step must run
// exactly once per database.
const platformRelaxFileRequirednessStepKey = "relax_file_requiredness_until_documenta"

// platformFileRequirednessRelaxation is one field definition the pilot seeded as
// `always` and this step relaxes to `never`.
//
// It is keyed by the ENGINE key, which for all four is the client matrix's
// spelling too. The registry is read by the step, by the obligation report
// that names these fields on every boot, and by
// TestSeededRequiredModesMatchTheMatrix, which would otherwise read the
// matrix's "Yes" and find `never` with nothing to explain it.
type platformFileRequirednessRelaxation struct {
	TypeKey  string
	FieldKey string
	// From is the required_mode the SEED wrote and this step is entitled to
	// change. It is the step's WHERE clause and the mode the boot report
	// tells an administrator to RESTORE, which are the same fact and must
	// not be written twice: `always` and `at_state` are different controls
	// and re-tightening an at-closure field to `always` would demand closing
	// evidence at creation.
	From string
}

// platformFileFieldsRelaxedUntilDocumenta is the whole of it: every field definition
// the pilot seeds as `always` whose value is a Documenta file id.
//
// WHY THEY ARE RELAXED. B1's upload route (POST /platform-records/:id/files) refuses
// with 503 and mints NO id while PLATFORM_DOCUMENTA_ENABLED=false, which is what the
// pilot deploys. A `file` or `multi_file` field that is required at creation
// is then a demand no user can meet — the form asks for a document id and
// nothing in the running system can issue one — so the register cannot be
// created at all. Three record types and four fields were in that state:
// Incoming Correspondence, Draft Decision Study (two fields) and Objection.
// Two more, on Assignment and Task, were demanded at a closing transition
// instead; see IT COVERS `at_state` TOO below.
//
// WHY NOT MINT A STUB ID INSTEAD. That was the alternative and it was refused
// as a product decision: a statutory register that quietly stores a fake
// document reference is worse than one that does not require a document yet.
// The reference would be indistinguishable from a real filing and nothing
// would ever reconcile it.
//
// HOW TO RE-TIGHTEN, AND WHAT NO ROUTE CAN DO. The task
// that authorised this relaxation said re-tightening was "a configuration
// change through the type designer that does not need a release". THAT IS
// NOT TRUE ONCE THE REGISTER IS IN USE, and the correction is recorded here
// rather than left to be discovered by the operator who tries it:
//
//	models.ValidateTypeEdit refuses `never -> always` AND `never -> at_state`
//	outright while records exist ("making field %q required is destructive
//	while records exist"). Its one caller is the type designer's own
//	handlers.platformGuardTypeEdit, which asks platformTypeHasRecords — a count over the
//	type AND EVERY TYPE BENEATH IT — so the designer answers 400 from the
//	moment the register holds its first record. Which is precisely what this
//	step enables.
//
// So the UNCONFIRMED designer route is open only while the type and its
// descendants hold no records: on a fresh deployment, before go-live.
//
// AFTER THE FIRST RECORD, §7.14'S OTHER HALF IS NOW BUILT (Plan 4, task B1).
// The same designer request carries a `confirm_destructive` block naming this
// type, this field and the change `field_required`, together with the backfill
// rule the operator states for the records already filed. The edit is then
// applied, and an action-log row carrying all four — plus the refusal it
// overrode — is written in the same transaction. A confirmation naming
// another type or another field does not authorise it, which matters here
// because the record count behind the refusal is taken over the type AND
// EVERY TYPE BENEATH IT.
//
// WHAT THAT DOES NOT MAKE POSSIBLE, and it is the part still open to the
// client: restoring a create-time `always` on a FILE field is unsatisfiable
// by any route, because POST /platform-records/:id/files needs a record id and no
// client can mint a file id before the record exists. For the four fields
// whose From is `always`, the restoration that means anything is `at_state`
// — the document demanded at a transition after the record exists — or
// staged upload. Which of those the client wants is not answered here.
//
// Nothing in this seed will re-tighten them either: the step is one-shot and
// its applied row already exists. platformLogFileFieldsAwaitingDocumenta therefore
// says on every boot what is true, including that the designer refuses once
// records exist.
//
// IT COVERS `at_state` TOO, and the addendum that extended it says why. The
// ruling was first written against the CREATE path because that was the
// failure that had been measured. `platform_assignment.evidence` and
// `platform_task.evidence` are `multi_file` required AT A CLOSING TRANSITION, and
// no client can produce a file id for them either; the consequence is worse,
// not lesser, because the record is created and then DEADLOCKS at its last
// step — for EO-DIR, directives whose tasks can never close. The principle
// does not change at the boundary of the original wording: A REQUIREMENT
// THAT CANNOT BE SATISFIED IS NOT A CONTROL, IT IS A DEADLOCK.
//
// THEY ARE RELAXED TO `never` LIKE THE REST, not to some weaker at-state
// variant, so there is ONE state to re-tighten from rather than two. What
// tells an administrator which mode to restore is `From`, which the boot
// report prints per field: restoring an at-closure field to `always` would
// demand closing evidence at creation, which is a different and wrong
// control. `required_at_state_ids` is deliberately LEFT INTACT — the engine
// reads it only when the mode is `at_state`, so it is inert meanwhile, and
// it means re-tightening does not have to rediscover the terminal state.
var platformFileFieldsRelaxedUntilDocumenta = []platformFileRequirednessRelaxation{
	{platformIncomingTypeKey, "attachments", models.PlatformRequiredAlways},
	{platformDraftStudyTypeKey, "draft_file", models.PlatformRequiredAlways},
	{platformDraftStudyTypeKey, "study_report", models.PlatformRequiredAlways},
	{platformObjectionTypeKey, "proof", models.PlatformRequiredAlways},
	// THE TWO CLOSING-TRANSITION FIELDS. The matrix marks both "Yes at
	// closure"; platformAtClosureFields names them and platformRequireAtClosureState has
	// already pointed them at their type's terminal state by the time this
	// step runs, which is why it runs last and why it leaves those state ids
	// alone.
	{platformAssignmentTypeKey, "evidence", models.PlatformRequiredAtState},
	{platformTaskTypeKey, "evidence", models.PlatformRequiredAtState},
}

// ── Task B6: a required document is one an officer can attach ───────────────

// platformMoveFileRequirementToStateStepKey is a PERMANENT identifier; see the
// comment on platformPilotSteps. Never rename or reuse it.
const platformMoveFileRequirementToStateStepKey = "move_create_time_file_requirement_to_state"

// platformFileFieldMovedToState is one create-time file field and the state of its
// OWN type's workflow at which it is now required.
type platformFileFieldMovedToState struct {
	TypeKey   string
	FieldKey  string
	StateCode string
}

// platformFileFieldsMovedToState is the client's ruling on what "Required" means for
// a document an officer cannot attach yet. A file is attached through
// POST /platform-records/:id/files, which needs a record id, and a create form has
// none — so `always` on a file field is an unfillable form whatever Documenta
// is doing. Each is therefore `at_state`, at a state derived from the
// matrix's own step numbers (docs/superpowers/specs/eo-field-matrix.md):
//
//	incoming.attachments  1.2 (registration)        -> analysis, the earliest
//	                      state after creation, once the letter is registered
//	draft_file            1.4 ("stamped and locked on receipt") -> submitted.
//	                      INFERRED FROM RECEIPT: the matrix names receipt and
//	                      `received` is this machine's INITIAL state, which a
//	                      record is created into and which nothing transitions
//	                      it to, so the requirement is read onto the next
//	                      transition, submitted. Put to the client.
//	study_report          4.2, after Q2 and before Q3 -> with_he. THIS ONE IS
//	                      AN INFERENCE: the matrix gives a step number and no
//	                      state, so it is the state the Office raises the
//	                      finished report to H.E. in. Put to the client.
//
// A REQUIREMENT IS NEVER ATTACHED TO A TERMINAL STATE: nothing leaves one, so
// the record could never be resolved, and ValidateRecordValues reads the
// current state on an update, so it would also make every already-completed
// record uneditable. platformMoveFileRequirementToState refuses one.
//
// THAT RULE DOES NOT CONTRADICT platformRequireAtClosureState, which deliberately
// points the closure artefacts at a TERMINAL state (seven of them sit live on
// `closed` as `at_state` today): there the matrix asks
// for the artefact as the price of entering closure, so the state the
// requirement names is the one the record is moving INTO and the record has
// somewhere to go; here the requirement is being newly placed on a state a
// record must still move OUT of, so naming a terminal one would leave it
// nowhere to go — same column, opposite edge of the same state.
//
// platform_objection.proof IS DELIBERATELY NOT HERE. The matrix says "every
// objection carries proof" at 3.1 (when it is raised), and the objection's
// machine is raised -> resolved with nothing between, so no non-terminal
// state after creation exists to require it at. It stays `never` until the
// client chooses: an intermediate state, or a staged upload at creation.
//
// THE OPERATIONAL COST IS REAL AND IS THE CLIENT'S DECISION. While
// PLATFORM_DOCUMENTA_ENABLED is false no file can be attached, so the transition
// into that state is unsatisfiable for every record that has not yet made it,
// and so is any edit of a record that currently sits in it
// (services.ValidateRecordValues is given the current state on an update).
// The boot report says so on every boot.
var platformFileFieldsMovedToState = []platformFileFieldMovedToState{
	{platformIncomingTypeKey, "attachments", "analysis"},
	{platformDraftStudyTypeKey, "draft_file", "submitted"},
	{platformDraftStudyTypeKey, "study_report", "with_he"},
}

func platformIsMovedToState(typeKey, fieldKey string) bool {
	_, ok := platformMovedToStateCode(typeKey, fieldKey)
	return ok
}

// platformMovedToStateCode is platformIsMovedToState plus the state the field was moved
// to, so the boot report can NAME it instead of describing a position in the
// workflow that is not true of every field (study_report sits at with_he, the
// fourth state of its machine, not the first after creation).
func platformMovedToStateCode(typeKey, fieldKey string) (string, bool) {
	for _, m := range platformFileFieldsMovedToState {
		if m.TypeKey == typeKey && m.FieldKey == fieldKey {
			return m.StateCode, true
		}
	}
	return "", false
}

// platformMoveFileRequirementToState is ONE-SHOT, for the reason
// platformRelaxFileRequirednessUntilDocumenta is: it is a one-time remediation of
// what the seed wrote, and an administrator's later edit of these fields must
// survive the next boot. It touches a field only while it is still `never`
// (what B2 left), and says so when it leaves one alone. Fail-closed: a type,
// workflow state or field that does not exist rolls the seed back.
func platformMoveFileRequirementToState(tx *gorm.DB) (bool, error) {
	for _, m := range platformFileFieldsMovedToState {
		var ty models.PlatformRecordType
		if err := tx.Where("key = ?", m.TypeKey).Limit(1).Find(&ty).Error; err != nil {
			return false, fmt.Errorf("find record type %q: %w", m.TypeKey, err)
		}
		if ty.ID == uuid.Nil {
			return false, fmt.Errorf("field %q is moved to a state on record type %q, which is not seeded", m.FieldKey, m.TypeKey)
		}
		var states []models.WorkflowState
		if err := tx.
			Joins("JOIN workflows w ON w.id = workflow_states.workflow_id").
			Where("w.code = ? AND workflow_states.code = ?", platformWorkflowCode(m.TypeKey), m.StateCode).
			Find(&states).Error; err != nil {
			return false, fmt.Errorf("read state %q of workflow %q: %w", m.StateCode, platformWorkflowCode(m.TypeKey), err)
		}
		if len(states) != 1 {
			return false, fmt.Errorf("workflow %q has %d states coded %q, want exactly 1", platformWorkflowCode(m.TypeKey), len(states), m.StateCode)
		}
		if states[0].StateType == platformStateTerminal {
			return false, fmt.Errorf("%s.%s cannot be required at %q, a terminal state: nothing leaves it, and an update validates against the current state, so completed records would become uneditable", m.TypeKey, m.FieldKey, m.StateCode)
		}
		ids, err := json.Marshal([]uuid.UUID{states[0].ID})
		if err != nil {
			return false, fmt.Errorf("encode the state of %s.%s: %w", m.TypeKey, m.FieldKey, err)
		}
		res := tx.Model(&models.PlatformFieldDef{}).
			Where("record_type_id = ? AND key = ? AND required_mode = ?", ty.ID, m.FieldKey, models.PlatformRequiredNever).
			Updates(map[string]any{
				"required_mode":         models.PlatformRequiredAtState,
				"required_at_state_ids": datatypes.JSON(ids),
			})
		if res.Error != nil {
			return false, fmt.Errorf("move %s.%s to state %q: %w", m.TypeKey, m.FieldKey, m.StateCode, res.Error)
		}
		if res.RowsAffected == 0 {
			log.Printf("EO pilot: %s.%s is not `never`, which is what this step moves to a state; left as it is", m.TypeKey, m.FieldKey)
			continue
		}
		log.Printf("EO pilot: %s.%s is now required at state %q: a document cannot be attached at creation (no record id yet). While EO Documenta is disabled the transition into that state is unsatisfiable.", m.TypeKey, m.FieldKey, m.StateCode)
	}
	return true, nil
}

// platformIsRelaxedUntilDocumenta reports whether (typeKey, fieldKey) is recorded as
// relaxed for want of Documenta. The matrix-reading tests use it to tell a
// deliberate deviation from the client's "Yes" apart from a seeding mistake.
func platformIsRelaxedUntilDocumenta(typeKey, fieldKey string) bool {
	for _, r := range platformFileFieldsRelaxedUntilDocumenta {
		if r.TypeKey == typeKey && r.FieldKey == fieldKey {
			return true
		}
	}
	return false
}

// platformRelaxFileRequirednessUntilDocumenta is Task B2's step: it sets each
// registered field's required_mode from `always` to `never`.
//
// IT IS ONE-SHOT, AND DELIBERATELY SO. The convergent kind exists for a step
// whose job is "every X must have a Y" — a rule that must hold again whenever
// the configuration grows. This is not such a rule. It is a one-time
// remediation of a configuration the seed itself wrote, and the ruling that
// authorises it also says how it ends: an administrator restores these fields
// once Documenta is connected — through the type designer, as an ordinary
// edit before the register is used and as a §7.14 CONFIRMED destructive edit
// after that (see HOW TO RE-TIGHTEN above). A convergent step gated on "the stored value differs from the
// seeded one" would read that edit as work to do and undo it on the next
// boot — the precise defect this programme has already shipped twice, on
// seed_type_permissions and on enable_capabilities. (Both gates have since
// been narrowed to a question an administrator's edit cannot answer yes to;
// a one-shot step needs no such narrowing, which is why this stays one.) The
// thing a one-shot step cannot do, reach a field definition created after it
// ran, is covered instead by TestNoPilotFileFieldIsDemandedAtAll, which
// fails CI if a later type seeds an `always` file field without registering
// it here.
//
// IT IS UNCONDITIONAL: it does not read PLATFORM_DOCUMENTA_ENABLED. The seed reads
// no runtime configuration today, and making a once-per-database write depend
// on an environment variable would mean a boot that happened to have the flag
// set consumed the step for ever and left the register uncreatable with
// nothing said. Relaxing on a Documenta-enabled deployment costs a field that
// is optional instead of mandatory — correctable through the type designer,
// unconfirmed while that type holds no records and with §7.14's confirmation
// and stated backfill rule after that, and reported on every boot either way.
//
// It is fail-closed, like every other step: a registered type or field that
// does not exist is an error that rolls the pilot seed back, not a relaxation
// silently applied to nothing.
func platformRelaxFileRequirednessUntilDocumenta(tx *gorm.DB) (bool, error) {
	for _, r := range platformFileFieldsRelaxedUntilDocumenta {
		var ty models.PlatformRecordType
		if err := tx.Where("key = ?", r.TypeKey).Limit(1).Find(&ty).Error; err != nil {
			return false, fmt.Errorf("find record type %q: %w", r.TypeKey, err)
		}
		if ty.ID == uuid.Nil {
			return false, fmt.Errorf("field %q is relaxed on record type %q, which is not seeded", r.FieldKey, r.TypeKey)
		}
		var def models.PlatformFieldDef
		if err := tx.Where("record_type_id = ? AND key = ?", ty.ID, r.FieldKey).Limit(1).
			Find(&def).Error; err != nil {
			return false, fmt.Errorf("read field %q on %q: %w", r.FieldKey, r.TypeKey, err)
		}
		if def.ID == uuid.Nil {
			return false, fmt.Errorf("record type %q does not define %q, so there is nothing to relax", r.TypeKey, r.FieldKey)
		}
		switch def.Kind {
		case models.PlatformKindFile, models.PlatformKindMultiFile:
		default:
			return false, fmt.Errorf("field %q on %q is kind %q; this step relaxes only fields that hold a Documenta file id", r.FieldKey, r.TypeKey, def.Kind)
		}
		// ONLY WHAT THE SEED ITSELF LEFT. The one-shot gate already means
		// this runs once, but the WHERE clause says what the step is
		// entitled to change in one place: a field an administrator has
		// already moved off the mode the seed wrote is that administrator's,
		// not this step's, and is left exactly as found.
		//
		// required_at_state_ids is NOT cleared. The engine consults it only
		// while the mode is `at_state` (services.ValidateRecordValues), so
		// it is inert under `never`, and leaving it means re-tightening
		// restores a working control instead of an unarmed one.
		res := tx.Model(&models.PlatformFieldDef{}).
			Where("id = ? AND required_mode = ?", def.ID, r.From).
			Update("required_mode", models.PlatformRequiredNever)
		if res.Error != nil {
			return false, fmt.Errorf("relax field %q on %q: %w", r.FieldKey, r.TypeKey, res.Error)
		}
		if res.RowsAffected == 0 {
			log.Printf("EO pilot: %s.%s is %q, not the %q this step relaxes; left as it is", r.TypeKey, r.FieldKey, def.RequiredMode, r.From)
			continue
		}
		log.Printf("EO pilot: %s.%s (%s) was %q and is now %q: EO Documenta mints no file id while it is disabled, so nothing could satisfy it. Restoring it to %q is possible through the type designer: as an ordinary edit while %q holds no records, and after the first one only with a confirm_destructive block naming the type, the field and the change, plus the backfill rule for the records already filed.",
			r.TypeKey, r.FieldKey, def.Kind, r.From, models.PlatformRequiredNever, r.From, r.TypeKey)
	}
	return true, nil
}

// platformLogFileFieldsAwaitingDocumenta is the operator-facing half, and it runs on
// EVERY BOOT from platformReportPilotObligations rather than from the seed.
//
// The relaxation is permanent until somebody undoes it, and nothing undoes it
// automatically — least of all connecting Documenta, which this seed never
// hears about. It reports the DATABASE's current modes, not the registry's
// intent, and it reports BOTH halves of what it finds:
//
//	RELAXED — the field is `never`, so the register works and the client's
//	matrix is not being honoured. Which mode would restore it differs by
//	field (`always` at creation, `at_state` at closure), so each is named
//	with its own.
//
//	STILL DEMANDED — the field is some other mode, so NOTHING CAN SATISFY IT
//	while Documenta is off and the register is shut. This arm exists because
//	platformRelaxFileRequirednessUntilDocumenta deliberately SKIPS a field that has
//	been moved off the mode the seed wrote: the skip is logged once, on the
//	boot it happened, and the step is one-shot, so without this the field
//	would be stranded in silence for ever.
//
//	MISSING — no definition at all. Reported as its own case rather than
//	counted as relaxed, which an empty mode string would otherwise do.
//
// WHAT IT MUST NOT SAY. It used to tell the operator to "set required_mode
// back through the type designer", which 400s: models.ValidateTypeEdit
// refuses to make a field required while the type or any type beneath it
// holds records, and filing a record is exactly what the relaxation enables.
// The line now says what is actually available: an ordinary edit while
// nothing is filed, and §7.14's confirmed destructive edit — a
// confirm_destructive block naming the type, the field and the change, with a
// stated backfill rule — once something is.
func platformLogFileFieldsAwaitingDocumenta(db *gorm.DB) {
	// Each entry prints as "type.field (restore: <mode>)". The mode is the
	// whole value of the line for the two at-closure fields: an
	// administrator who restored them to `always` instead would demand
	// closing evidence at creation.
	var relaxed, demanded, missing, atState []string
	for _, r := range platformFileFieldsRelaxedUntilDocumenta {
		// COALESCE: required_mode is nullable, and a NULL scanned into a
		// string errors. A row written before the column existed carries
		// NULL and means `never`, which is not the same as NO ROW — hence
		// the slice, which distinguishes them.
		var modes []string
		err := db.Table("platform_field_defs AS f").
			Joins("JOIN platform_record_types t ON t.id = f.record_type_id AND t.deleted_at IS NULL").
			Where("t.key = ? AND f.key = ? AND f.deleted_at IS NULL", r.TypeKey, r.FieldKey).
			Limit(1).
			Pluck("COALESCE(f.required_mode, '')", &modes).Error
		if err != nil {
			// ON TODAY'S QUERY THIS ARM CANNOT FIRE, and it is kept
			// deliberately rather than left to look like live protection.
			// The scan error it was written for was a NULL required_mode
			// landing in a string, and the COALESCE above removes it:
			// reverting this `continue` to a `return` changes no test,
			// which is exactly the shape this programme keeps finding and
			// so is said out loud here. It stays because the next change to
			// the query is what makes it reachable again — a column added
			// to the Select, a Join that can fail — and the behaviour it
			// pins is the one that matters: ONE unreadable field must not
			// abandon the rest, because this report is the only standing
			// account of the relaxation.
			log.Printf("EO pilot seed: could not read the requiredness of %s.%s: %v", r.TypeKey, r.FieldKey, err)
			continue
		}
		if len(modes) == 0 {
			missing = append(missing, r.TypeKey+"."+r.FieldKey)
			continue
		}
		switch modes[0] {
		case models.PlatformRequiredAtState:
			if code, moved := platformMovedToStateCode(r.TypeKey, r.FieldKey); moved {
				atState = append(atState, fmt.Sprintf("%s.%s (at %s)", r.TypeKey, r.FieldKey, code))
			} else {
				demanded = append(demanded, fmt.Sprintf("%s.%s (%s)", r.TypeKey, r.FieldKey, modes[0]))
			}
		case "", models.PlatformRequiredNever:
			relaxed = append(relaxed, fmt.Sprintf("%s.%s (restore: %s)", r.TypeKey, r.FieldKey, r.From))
		default:
			demanded = append(demanded, fmt.Sprintf("%s.%s (%s)", r.TypeKey, r.FieldKey, modes[0]))
		}
	}

	if len(missing) > 0 {
		log.Printf("EO pilot: %d file field(s) this seed relaxed have NO definition at all: %s. Something removed them after the seed ran; the registry platformFileFieldsRelaxedUntilDocumenta still names them.",
			len(missing), strings.Join(missing, ", "))
	}

	// THE STRANDED ARM, and it is reported whether Documenta is on or off.
	// With Documenta disabled nothing can satisfy these fields and the
	// register is shut; with it enabled they are simply the controls the
	// client asked for, so only the first case is a fault.
	if len(demanded) > 0 {
		if config.PlatformDocumentaEnabled() {
			log.Printf("EO pilot: %d file field(s) are demanded and EO Documenta is enabled, so they can be satisfied: %s.",
				len(demanded), strings.Join(demanded, ", "))
		} else {
			log.Printf("EO pilot: %d file field(s) are STILL DEMANDED while EO Documenta is disabled (PLATFORM_DOCUMENTA_ENABLED=false): %s. No upload route can mint a file id, so nothing can satisfy them and those registers cannot be used. The pilot seed relaxes only a field left at the mode it seeded, so a field moved off it by anything else stays demanded until somebody changes it back by hand.",
				len(demanded), strings.Join(demanded, ", "))
		}
	}

	// THE MOVED ARM (Task B6): moved off create-time `always` to `at_state`,
	// at the NAMED non-terminal state each line prints. The state is derived
	// per field from the client's matrix, NOT from a position in the workflow
	// — incoming.attachments is at analysis, the first state after creation,
	// while draft_decision_study.study_report is at with_he, the fourth state
	// of its machine. Satisfiable only with Documenta on, so with it off the
	// transition into that state is blocked, and the line says so.
	if len(atState) > 0 {
		if config.PlatformDocumentaEnabled() {
			log.Printf("EO pilot: %d file field(s) are required at a named non-terminal state of their own workflow and EO Documenta is enabled, so they can be satisfied: %s.",
				len(atState), strings.Join(atState, ", "))
		} else {
			log.Printf("EO pilot: %d file field(s) are required at a named non-terminal state of their own workflow and EO Documenta is DISABLED (PLATFORM_DOCUMENTA_ENABLED=false): %s. No file can be attached, so the transition into that state is blocked for every record that has not yet entered it, and a record sitting in that state cannot be edited until it carries the file.",
				len(atState), strings.Join(atState, ", "))
		}
	}

	if len(relaxed) == 0 {
		return
	}
	// THE RE-TIGHTENING SENTENCE IS THE SAME IN BOTH ARMS because the
	// constraint is the same: the type designer refuses to make a field
	// required once the type or anything beneath it holds a record. Only
	// the urgency differs.
	const howToRestore = "Restoring a field is possible through the type designer as an ORDINARY edit only while its record type and every type beneath it hold no records; after the first record models.ValidateTypeEdit refuses that edit (\"making field ... required is destructive while records exist\") and the request must carry §7.14's confirm_destructive block — the type key, the field key, the change `field_required` and the backfill rule for the records already filed — which is applied and audited together. BUT RESTORE ONLY TO THE MODE PRINTED, AND NOT EVERY ONE OF THEM IS RESTORABLE: a field shown (restore: at_state) can be restored exactly as shown, because the record exists by the time the document is demanded. A field shown (restore: always) CANNOT — POST /platform-records/:id/files needs a record id, so a document demanded at creation can never be supplied and setting it back to `always` makes that register uncreatable again, confirmed edit or not. For those the client chooses between `at_state` at a transition after the record exists and a staged upload (create, upload, then update); `always` is not one of the options."
	if config.PlatformDocumentaEnabled() {
		log.Printf("EO pilot: %d file field(s) are OPTIONAL although EO Documenta is ENABLED: %s. They were relaxed because no file id could be minted while it was off, and NOTHING RE-TIGHTENS THEM AUTOMATICALLY. "+howToRestore+" Treat this as a BLOCKER on running enabled with these controls missing, not as a chore.",
			len(relaxed), strings.Join(relaxed, ", "))
		return
	}
	log.Printf("EO pilot: %d file field(s) are optional while EO Documenta is disabled (PLATFORM_DOCUMENTA_ENABLED=false): %s. The client's matrix marks them Required. "+howToRestore,
		len(relaxed), strings.Join(relaxed, ", "))
}

// ── removing Plan 1's smoke configuration ───────────────────────────────────

// platformRemoveSmokeConfiguration deletes platform_smoke_directive and platform_smoke_task and
// everything the platform seed hung off them — field definitions, the link
// type, both workflows (states, transitions, requirements, field changes), the
// escalation policy, and the six per-type permission codes — but ONLY while
// nothing holds a record under them.
//
// A type with records is protected by spec §7.14 (it cannot be deleted,
// re-keyed, re-parented or re-pointed), and a dev box with demo data is not an
// error: with records present this changes nothing, says so, and returns nil.
// It is all-or-nothing: removing one smoke type and keeping the other would
// strand the link type between them.
//
// Hard deletes (Unscoped) throughout: the escalation policy name is on a unique
// index that a soft-deleted row still occupies, and a leftover would make
// every later boot's Platform seed collide and roll back.
func platformRemoveSmokeConfiguration(tx *gorm.DB) (bool, error) {
	var smoke []models.PlatformRecordType
	if err := tx.Where("key IN ?", platformSmokeTypeKeys).Find(&smoke).Error; err != nil {
		return false, fmt.Errorf("find smoke record types: %w", err)
	}
	if len(smoke) == 0 {
		return true, nil
	}
	smokeIDs := make([]uuid.UUID, 0, len(smoke))
	for _, t := range smoke {
		smokeIDs = append(smokeIDs, t.ID)
	}

	var subtree []uuid.UUID
	if err := tx.Raw(`
		WITH RECURSIVE sub AS (
			SELECT id FROM platform_record_types WHERE id IN ? AND deleted_at IS NULL
			UNION
			SELECT t.id FROM platform_record_types t JOIN sub ON t.parent_type_id = sub.id WHERE t.deleted_at IS NULL
		) SELECT id FROM sub`, smokeIDs).Scan(&subtree).Error; err != nil {
		return false, fmt.Errorf("walk the smoke types' subtree: %w", err)
	}

	var holders []struct {
		Key string
		N   int64
	}
	if err := tx.Raw(`
		SELECT t.key AS key, COUNT(*) AS n
		FROM platform_records r JOIN platform_record_types t ON t.id = r.record_type_id
		WHERE r.record_type_id IN ? GROUP BY t.key ORDER BY t.key`, subtree).Scan(&holders).Error; err != nil {
		return false, fmt.Errorf("count records under the smoke types: %w", err)
	}
	if len(holders) > 0 {
		desc := make([]string, 0, len(holders))
		for _, h := range holders {
			desc = append(desc, fmt.Sprintf("%s (%d)", h.Key, h.N))
		}
		sort.Strings(desc)
		log.Printf("EO pilot: the smoke record types were KEPT because records exist under them: %v. They cannot be removed while populated (spec §7.14); delete those records and restart to remove them.", desc)
		return false, nil
	}
	if len(subtree) != len(smokeIDs) {
		log.Printf("EO pilot: the smoke record types were KEPT because other record types are defined beneath them (%d in the subtree, %d smoke types).", len(subtree), len(smokeIDs))
		return false, nil
	}

	// Workflows bound to the smoke types.
	var workflowIDs []uuid.UUID
	if err := tx.Unscoped().Model(&models.Workflow{}).Where("record_type_id IN ?", smokeIDs).Pluck("id", &workflowIDs).Error; err != nil {
		return false, fmt.Errorf("find smoke workflows: %w", err)
	}
	// The type's own workflow_id points at the workflow; release it first so
	// neither delete order trips a foreign key.
	if err := tx.Model(&models.PlatformRecordType{}).Where("id IN ?", smokeIDs).Update("workflow_id", nil).Error; err != nil {
		return false, fmt.Errorf("unbind smoke workflows: %w", err)
	}

	var policyIDs []uuid.UUID
	if len(workflowIDs) > 0 {
		if err := tx.Unscoped().Model(&models.WorkflowState{}).
			Where("workflow_id IN ? AND escalation_policy_id IS NOT NULL", workflowIDs).
			Distinct().Pluck("escalation_policy_id", &policyIDs).Error; err != nil {
			return false, fmt.Errorf("find smoke escalation policies: %w", err)
		}
		var transitions []models.WorkflowTransition
		if err := tx.Unscoped().Where("workflow_id IN ?", workflowIDs).Find(&transitions).Error; err != nil {
			return false, fmt.Errorf("find smoke transitions: %w", err)
		}
		for i := range transitions {
			tr := &transitions[i]
			if err := tx.Model(tr).Association("AllowedRoles").Clear(); err != nil {
				return false, fmt.Errorf("clear allowed roles of transition %q: %w", tr.Code, err)
			}
			if err := tx.Model(tr).Association("AssignmentRoles").Clear(); err != nil {
				return false, fmt.Errorf("clear assignment roles of transition %q: %w", tr.Code, err)
			}
			if err := tx.Unscoped().Where("transition_id = ?", tr.ID).Delete(&models.TransitionRequirement{}).Error; err != nil {
				return false, fmt.Errorf("delete requirements of transition %q: %w", tr.Code, err)
			}
			if err := tx.Unscoped().Where("transition_id = ?", tr.ID).Delete(&models.TransitionFieldChange{}).Error; err != nil {
				return false, fmt.Errorf("delete field changes of transition %q: %w", tr.Code, err)
			}
		}
		if err := tx.Unscoped().Where("workflow_id IN ?", workflowIDs).Delete(&models.WorkflowTransition{}).Error; err != nil {
			return false, fmt.Errorf("delete smoke transitions: %w", err)
		}
		if err := tx.Unscoped().Where("workflow_id IN ?", workflowIDs).Delete(&models.WorkflowState{}).Error; err != nil {
			return false, fmt.Errorf("delete smoke states: %w", err)
		}
		if err := tx.Unscoped().Where("id IN ?", workflowIDs).Delete(&models.Workflow{}).Error; err != nil {
			return false, fmt.Errorf("delete smoke workflows: %w", err)
		}
	}

	// The policy is found by the states that pointed at it AND by its name: a
	// half-removal that left the name behind is the collision this guards.
	var byName []uuid.UUID
	if err := tx.Unscoped().Model(&models.EscalationPolicy{}).Where("name = ?", platformSmokePolicyName).Pluck("id", &byName).Error; err != nil {
		return false, fmt.Errorf("find the smoke escalation policy by name: %w", err)
	}
	policyIDs = append(policyIDs, byName...)
	if len(policyIDs) > 0 {
		var stillUsed int64
		if err := tx.Model(&models.WorkflowState{}).Where("escalation_policy_id IN ?", policyIDs).Count(&stillUsed).Error; err != nil {
			return false, fmt.Errorf("check the smoke policy is unused: %w", err)
		}
		if stillUsed > 0 {
			return false, fmt.Errorf("escalation policy %q is still referenced by %d workflow states outside the smoke workflows; refusing to delete it", platformSmokePolicyName, stillUsed)
		}
		if err := tx.Unscoped().Where("policy_id IN ?", policyIDs).Delete(&models.EscalationPolicyStep{}).Error; err != nil {
			return false, fmt.Errorf("delete smoke escalation steps: %w", err)
		}
		if err := tx.Unscoped().Where("id IN ?", policyIDs).Delete(&models.EscalationPolicy{}).Error; err != nil {
			return false, fmt.Errorf("delete smoke escalation policy: %w", err)
		}
	}

	if err := tx.Unscoped().Where("key = ?", platformSmokeLinkTypeKey).Delete(&models.PlatformLinkType{}).Error; err != nil {
		return false, fmt.Errorf("delete smoke link type: %w", err)
	}
	if err := tx.Unscoped().Where("record_type_id IN ?", smokeIDs).Delete(&models.PlatformFieldDef{}).Error; err != nil {
		return false, fmt.Errorf("delete smoke field definitions: %w", err)
	}

	// The six per-type permission codes, and their grants.
	var codes []string
	for _, k := range platformSmokeTypeKeys {
		for _, a := range []string{"view", "create", "update"} {
			codes = append(codes, fmt.Sprintf("platform:%s:%s", k, a))
		}
	}
	var permIDs []uuid.UUID
	if err := tx.Unscoped().Model(&models.Permission{}).Where("code IN ?", codes).Pluck("id", &permIDs).Error; err != nil {
		return false, fmt.Errorf("find smoke permissions: %w", err)
	}
	if len(permIDs) > 0 {
		if err := tx.Exec(`DELETE FROM role_permissions WHERE permission_id IN ?`, permIDs).Error; err != nil {
			return false, fmt.Errorf("revoke smoke permissions: %w", err)
		}
		if err := tx.Unscoped().Where("id IN ?", permIDs).Delete(&models.Permission{}).Error; err != nil {
			return false, fmt.Errorf("delete smoke permissions: %w", err)
		}
	}

	if err := tx.Unscoped().Where("id IN ?", smokeIDs).Delete(&models.PlatformRecordType{}).Error; err != nil {
		return false, fmt.Errorf("delete smoke record types: %w", err)
	}
	log.Println("Platform: removed the engine's smoke configuration (platform_smoke_directive, platform_smoke_task)")
	return true, nil
}

// seedPlatformPilotWhenEnabled is the gate Seed applies, a function so that the gate
// and the call site are both under test. The pilot seed is part of the Platform
// platform: it runs only where the platform does.
func seedPlatformPilotWhenEnabled(db *gorm.DB, enabled bool) {
	if !enabled {
		return
	}
	seedPlatformPilot(db)
}

// SeedPlatformPilot applies the Platform pilot configuration to db, on top of the platform
// seed. It is the exported entry point seedPlatformPilot backs, for the same reason
// SeedPlatformEngine exists: package services cannot be imported from here (it
// imports this package), so the tests that put the pilot's LINK RULES in front
// of the real save and transition pipelines live over there and need the REAL
// seeded configuration rather than a hand-built copy that would drift from it.
func SeedPlatformPilot(db *gorm.DB) { seedPlatformPilot(db) }

// ── Task A2: the three root types of the pilot ──────────────────────────────

// The keys of the three root record types of the client's field matrix
// (docs/superpowers/specs/eo-field-matrix.md). TREAT A RECORD TYPE KEY AS
// PERMANENT: models.ValidateTypeEdit refuses to change it once records exist,
// because the key is what the reference prefix, the seeded capability config,
// the three per-type permission codes and every formula that names a child
// type address. §7.14's confirmed destructive edit can override that refusal,
// but it does not make a re-key safe — it strands the old key's permission
// codes and every grant on them, which is why the refusal says so.
const (
	platformDirectiveTypeKey  = "platform_directive"               // EO-DIR, matrix line 68
	platformDraftStudyTypeKey = "platform_draft_decision_study"    // EO-DRF, matrix line 124
	platformIncomingTypeKey   = "platform_incoming_correspondence" // EO-COM, matrix line 272

	// platformAssignmentTypeKey names the Directive's Assignment sub type, which
	// TASK A3 SEEDS, not this one. It is declared here because the Directive's
	// derived completion_rate rolls up over that type and names it in its
	// formula and its recompute_on: a child type key is part of a parent
	// type's configuration. A3 must seed its Assignment type under THIS
	// constant; under any other key the roll-up resolves to nothing for ever.
	platformAssignmentTypeKey = "platform_assignment"
)

// ── Task A3: the eight child types ──────────────────────────────────────────

// The keys of the eight sub types. Seven come from the client's field matrix;
// platformStageTypeKey does not, and the comment on platformPilotChildTypes says why.
// Like the root keys these are PERMANENT identifiers.
const (
	platformExecutionPlanTypeKey = "platform_execution_plan"       // matrix line 88
	platformObjectionTypeKey     = "platform_objection"            // matrix line 152
	platformDecisionTypeKey      = "platform_decision_record"      // matrix line 165
	platformReferralTypeKey      = "platform_referral"             // matrix line 295
	platformOutgoingTypeKey      = "platform_outgoing_reply"       // matrix line 311
	platformTaskTypeKey          = "platform_task"                 // matrix line 518
	platformStageTypeKey         = "platform_execution_plan_stage" // NO matrix section: see platformPilotChildTypes
)

// platformPilotTypeKeys is every concrete record type the pilot seeds, roots first.
// The tests that read the client's matrix iterate it, so a type added to the
// seed without being added here is checked against the matrix by nothing.
var platformPilotTypeKeys = []string{
	platformDirectiveTypeKey,
	platformDraftStudyTypeKey,
	platformIncomingTypeKey,
	platformExecutionPlanTypeKey,
	platformStageTypeKey,
	platformAssignmentTypeKey,
	platformObjectionTypeKey,
	platformDecisionTypeKey,
	platformReferralTypeKey,
	platformOutgoingTypeKey,
	platformTaskTypeKey,
}

// platformPilotFieldSpec is one row of a type's table in the client field matrix,
// written in the MATRIX's own spelling. platformSeedRootTypes runs matrixKey through
// platformMatrixKey, which decides both the engine key and whether a field may be
// declared at all, so a renamed or engine-managed key cannot be seeded by
// writing it out here.
type platformPilotFieldSpec struct {
	matrixKey  string
	label      string // English only; platformUntranslatedLabel puts it in both labels
	kind       string
	provenance string
	required   string
	// rule is the required_rule, and is set exactly when required is
	// models.PlatformRequiredConditional: a conditional field without one makes
	// services.ValidateRecordValues return a HARD error, so every save of the
	// type would fail.
	rule        string
	config      string // JSON; empty means {}
	formula     string
	recomputeOn string // JSON; empty means []
}

// platformInheritedNarrowing redefines an inherited field on one type. A child
// redefining an ancestor's key replaces it AT THE ANCESTOR'S SLOT
// (services.ResolveEffectiveFields), so the field keeps its position on the
// form and the override is a narrowing, not a new field. The whole definition
// is copied from the base type's STORED row — read from the transaction, not
// from platformBaseFieldDefs in memory — so that a base field the designer has since
// edited is what gets narrowed, rather than what the Go source said on the day
// this was written.
type platformInheritedNarrowing struct {
	matrixKey string
	required  string
	rule      string
	// label, when set, is the client matrix's wording for this field ON THIS
	// TYPE — used where a type spells an inherited field its own way
	// (Incoming Correspondence's "Their deadline" IS the engine's due_date).
	// It goes through platformUntranslatedLabel like any other label the seed
	// writes, so it carries the Arabic sign-off marker. Empty keeps the base
	// type's label, Arabic and all.
	label string
	// provenance, when set, replaces the base type's. It is a LARGER claim
	// than a requiredness narrowing and is used in exactly one place: where
	// the client's matrix says a column-backed field is written by the engine
	// and "not typed" (Referral's deadline). services.ValidateRecordValues
	// refuses a submitted value for an `auto` field, which is what "not
	// typed" means in the engine's terms. Empty keeps the base's.
	provenance string
}

// platformPilotTypeSpec is one record type of the pilot.
type platformPilotTypeSpec struct {
	key, name, icon string
	// mode is models.PlatformReferenceModeOwn or ...Parent. It is not defaulted:
	// the zero value would silently make every type own-sequence, and a
	// parent-derived type seeded own-mode is rejected by
	// models.ValidateReferencePrefix for its blank prefix — or, worse,
	// accepted with an invented one that ValidateTypeEdit then holds in place
	// once records exist, correctable after that only as a §7.14 confirmed
	// destructive edit.
	mode            string
	prefix, pattern string
	fields          []platformPilotFieldSpec
	narrowed        []platformInheritedNarrowing
}

// platformConditionalDecision records what the seed did with one field the client's
// matrix marks **Conditional**, and why.
//
// It exists because `required_mode: never` on a Conditional field is a
// WEAKENING of the client's authoritative document, and a silent weakening is
// indistinguishable from a deliberate one. Every Conditional cell of the three
// root types has an entry here naming the condition in the matrix's own terms,
// the mode actually seeded, and the reason. TestEveryConditionalMatrixFieldHas
// AStatedDecision checks this registry against both the matrix and the seeded
// rows, so a decision cannot drift from what was seeded and a field cannot be
// seeded `never` without one.
type platformConditionalDecision struct {
	TypeKey   string
	MatrixKey string
	// Condition is the matrix's own statement of when the field is required.
	Condition string
	// Mode is the required_mode seeded: conditional (the condition is
	// expressed as a rule), always (the condition holds unconditionally for
	// this type) or never (it is not expressible — see Why).
	Mode string
	Why  string
}

// platformConditionalDecisions is the registry, roots then children. Read it with
// the matrix open.
var platformConditionalDecisions = append(append([]platformConditionalDecision{}, platformRootConditionalDecisions...), platformChildConditionalDecisions()...)

// platformRootConditionalDecisions is Task A2's three root types.
var platformRootConditionalDecisions = []platformConditionalDecision{
	// ── the five inherited Conditional fields, per type ──────────────────
	// Plan 1 seeded all five `never` on the ABSTRACT base because none of the
	// conditions is expressible at base level (seed_platform_engine.go). These are
	// the per-type answers.
	{platformDirectiveTypeKey, "parent_ticket",
		"Mandatory on every sub and sub-sub type.",
		models.PlatformRequiredNever,
		"Directive is a ROOT type: it has no parent, so the condition is false for it by construction, and the inherited `never` is already the right answer. The key is also provenance `auto` (the engine sets parent_record_id from the create request), and ValidateRecordValues exempts auto fields from requiredness entirely, so no override could change anything. Task A3's sub types are where this condition becomes true."},
	{platformDraftStudyTypeKey, "parent_ticket",
		"Mandatory on every sub and sub-sub type.",
		models.PlatformRequiredNever,
		"Root type; see platform_directive.parent_ticket."},
	{platformIncomingTypeKey, "parent_ticket",
		"Mandatory on every sub and sub-sub type.",
		models.PlatformRequiredNever,
		"Root type; see platform_directive.parent_ticket."},

	{platformDirectiveTypeKey, "assigned_user",
		"Chosen by the officer registering the directive; a transition's assignment rules may still reassign it.",
		models.PlatformRequiredAlways,
		"CLIENT RULING (replaces the earlier `never`): the Directive keeps Assigned user and drops its own `responsible_officer`, which named the same person and was required at creation. So Assigned user carries that requirement and is required at creation; platformDirectiveAssigneeReplacesResponsibleOfficer writes the Directive's own definition, and the Directive -> Task map fills the Task's owner from it."},
	{platformDraftStudyTypeKey, "assigned_user",
		"Set by the transition's assignment rules.",
		models.PlatformRequiredNever,
		"See platform_directive.assigned_user."},
	{platformIncomingTypeKey, "assigned_user",
		"Set by the transition's assignment rules.",
		models.PlatformRequiredNever,
		"See platform_directive.assigned_user."},

	{platformDirectiveTypeKey, "due_date",
		"Required on any type the clock watches.",
		models.PlatformRequiredAlways,
		"The clock DOES watch a Directive: the matrix's own escalation_level row escalates \"at +3, +7 and +14 days past the date\", and delay_reason is \"mandatory once the due date passes\". Neither can mean anything without a due date, so for this type the condition holds unconditionally and `always` is the engine's way of saying so. Seeded as a narrowing of the inherited definition, which replaces it at the base type's slot."},
	{platformDraftStudyTypeKey, "due_date",
		"Required on any type the clock watches.",
		models.PlatformRequiredNever,
		"The clock that watches a Draft Decision Study is its own `study_deadline`, which the matrix marks Auto and derives from the claimed urgency — not due_date. Requiring due_date here would demand a second, unrelated date at creation that no CFF step asks for."},
	{platformIncomingTypeKey, "due_date",
		"Required on any type the clock watches.",
		models.PlatformRequiredAlways,
		"The clock that watches an Incoming Correspondence is the matrix's `sender_deadline` — \"every internal clock is derived from this date\" — AND THAT IS THIS FIELD: platformMatrixKey maps sender_deadline onto the inherited due_date column, so the two names are one field with the matrix's label (\"Their deadline\"). Seeding them apart would have been the quiet failure: services.DeriveDeadlineFromParent is the only mechanism that gives a child the deadline the matrix calls \"derived from the parent, not typed\", it reads parent.DueDate (THE COLUMN) and nothing else, and an absent deadline is not an error — so Task A3's Referral would have derived no deadline at all, silently. The condition therefore holds unconditionally for this type, exactly as it does for the Directive."},

	{platformDirectiveTypeKey, "change_reason",
		"Material changes are logged — moving a date, changing an owner, altering scope.",
		models.PlatformRequiredNever,
		"Not expressible: the engine cannot tell a material change from any other. The rule grammar evaluates the record's values, not the DIFFERENCE between a submission and what is stored, so there is no expression that means \"the due date moved\". Enforcing it needs either a diff-aware condition in the save pipeline or a per-transition requirement; neither exists today."},
	{platformDraftStudyTypeKey, "change_reason",
		"Material changes are logged.",
		models.PlatformRequiredNever,
		"See platform_directive.change_reason."},
	{platformIncomingTypeKey, "change_reason",
		"Material changes are logged.",
		models.PlatformRequiredNever,
		"See platform_directive.change_reason."},

	{platformDirectiveTypeKey, "delay_reason",
		"Mandatory once the due date passes.",
		models.PlatformRequiredNever,
		"Needs a CLOCK, and platformformula deliberately has none: it is a pure evaluator with no now()/today() primitive, so \"the due date has passed\" cannot be written as a required_rule. A formula such as `due_date < due_date` would compile, never fire and look configured — this programme's signature defect — so it is not written. What it would take: either a time primitive in platformformula (a `now()` the evaluator injects into the env, which makes every evaluation non-deterministic and must be fed from one clock, not time.Now() at each call site), or enforcement off the field entirely — an overdue-record timer (spec §7.10, already durable) that requires delay_reason through the workflow rather than the form."},
	{platformDraftStudyTypeKey, "delay_reason",
		"Mandatory once the due date passes.",
		models.PlatformRequiredNever,
		"See platform_directive.delay_reason: no clock in the rule grammar."},
	{platformIncomingTypeKey, "delay_reason",
		"Mandatory once the due date passes.",
		models.PlatformRequiredNever,
		"See platform_directive.delay_reason: no clock in the rule grammar."},

	// ── the root types' own Conditional fields ───────────────────────────
	{platformDirectiveTypeKey, "origin_record",
		"Set when the directive came out of a visit, an appearance or a letter.",
		models.PlatformRequiredConditional,
		"Expressed as a rule over directive_origin, which is the matrix's own field for \"where the directive came from\" and is required at creation on this type. \"A visit, an appearance or a letter\" are its official_visit, media_commitment and correspondence options; the other three (weekly_meeting, direct_instruction, committee) are not records of another type."},
	{platformDirectiveTypeKey, "decision_reference",
		"The matrix marks the field Conditional and names NO condition: the Options column is empty and the Why column gives only an example reference (EO-DEC-2026-311).",
		models.PlatformRequiredNever,
		"Not expressible because the condition is UNSTATED, not because the engine cannot evaluate it. Any rule written here would be invented client policy — the plausible reading is \"when directive_origin is committee or weekly_meeting\", but the matrix does not say so and the cost of guessing is high: models.ValidateTypeEdit treats never -> required as destructive once records exist, so after the first Directive record the designer takes the correction only as a §7.14 CONFIRMED destructive edit — the request carries a confirm_destructive block naming platform_directive, decision_reference, the change `field_required` and the backfill rule for the directives already filed, and the override is audited (Plan 4, task B1). SO THIS ANSWER IS BEST HAD BEFORE THE FIRST DIRECTIVE RECORD, but after that it is one confirmed PUT and NOT a migration. Do not schedule a release for it."},
	{platformDirectiveTypeKey, "corrective_action",
		"5.2 — recorded alongside the delay reason.",
		models.PlatformRequiredConditional,
		"Expressed as a rule over delay_reason, which is an platform_records COLUMN and so is present in the rule's environment on every save of every record, whether or not the client submitted it — the one conditional rule here that can never meet an unresolved reference. The other three no longer need that property: Task C3 made services.ValidateRecordValues treat an unresolved reference in a required_rule as a condition that cannot be met, where it used to return a machinery error and answer 500 to an empty create. \"Alongside the delay reason\" means: once a delay has been recorded, the corrective action is not optional. The rule tests for a non-space character rather than a non-empty string, to match services.platformIsEmpty, which trims."},
	{platformDraftStudyTypeKey, "redraft_text",
		"3.2 — the Office's rewrite, with the differences shown.",
		models.PlatformRequiredConditional,
		"Expressed as a rule over recommendation, which is required on this type: the Office's rewrite is what \"Approve as redrafted\" recommends, so recommending it without supplying the redraft is the state the rule refuses. The other three recommendations (approve as proposed, reject, return for clarification) leave the original text standing and need no redraft."},
	{platformIncomingTypeKey, "coordinator",
		"4.2 — who pulls the answers together.",
		models.PlatformRequiredConditional,
		"Expressed as a rule over direction_pattern, which is required on this type. \"Refer and consolidate\" is the one pattern of the five that produces several answers needing to be pulled together into one; \"refer out\" sends the letter on without consolidating it, and the other three keep it inside the Office."},
}

// platformDraftLockedFieldKeys are the two Draft Decision Study fields the matrix
// marks "locked after submit" / "File, locked" — the ONLY field-level
// immutability in the pilot, and §7.12's "the original is never edited".
var platformDraftLockedFieldKeys = []string{"draft_text", "draft_file"}

// platformLockDraftFieldsAfterState points both of platformDraftLockedFieldKeys at
// stateID, after which services.ValidateRecordValues refuses any submission
// that CHANGES their stored value (an unchanged echo is still accepted, so a
// client may resend a whole form).
//
// ITS PRODUCTION CALLER IS TASK A5's platformSeedOnePilotWorkflow, with the id of
// the Draft Decision Study's `submitted` state — the matrix's "stamped and
// locked on receipt". It had none when A2 shipped it, which was an ordering
// fact rather than an oversight: IsLockedAfterStateID names a workflow state
// and no state for that type existed while A2's seed ran.
//
// It fails closed on both halves: the nil state, and a row count other than
// the number of keys (a renamed or missing field would otherwise lock nothing
// and report success).
func platformLockDraftFieldsAfterState(tx *gorm.DB, stateID uuid.UUID) error {
	if stateID == uuid.Nil {
		return fmt.Errorf("lock the draft fields: no state given; a nil state would lock nothing")
	}
	var ty models.PlatformRecordType
	if err := tx.Where("key = ?", platformDraftStudyTypeKey).Limit(1).Find(&ty).Error; err != nil {
		return fmt.Errorf("read record type %q: %w", platformDraftStudyTypeKey, err)
	}
	if ty.ID == uuid.Nil {
		return fmt.Errorf("record type %q is not seeded, so its draft fields cannot be locked", platformDraftStudyTypeKey)
	}
	res := tx.Model(&models.PlatformFieldDef{}).
		Where("record_type_id = ? AND key IN ?", ty.ID, platformDraftLockedFieldKeys).
		Update("is_locked_after_state_id", stateID)
	if res.Error != nil {
		return fmt.Errorf("lock the draft fields of %q: %w", platformDraftStudyTypeKey, res.Error)
	}
	if res.RowsAffected != int64(len(platformDraftLockedFieldKeys)) {
		return fmt.Errorf("locked %d of %d fields on %q (%v); §7.12 wants the original locked, and a partial lock leaves it editable",
			res.RowsAffected, len(platformDraftLockedFieldKeys), platformDraftStudyTypeKey, platformDraftLockedFieldKeys)
	}
	return nil
}

// platformPilotRootTypes is the three root types, in the matrix's order. Every
// `label` is the matrix's English wording; no Arabic is invented here (the
// client has signed none off, and platformUntranslatedLabel is what makes the §9
// sign-off round a query rather than a reread of this file).
var platformPilotRootTypes = []platformPilotTypeSpec{
	{
		key: platformDirectiveTypeKey, name: "Directive", icon: "clipboard-list",
		mode: models.PlatformReferenceModeOwn, prefix: "EO-DIR", pattern: "EO-DIR-YYYY-NNN",
		fields: []platformPilotFieldSpec{
			{matrixKey: "directive_origin", label: "Directive source",
				kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways,
				config: `{"options":[` +
					`{"value":"weekly_meeting","label":"Weekly meeting","label_ar":"Weekly meeting"},` +
					`{"value":"direct_instruction","label":"Direct instruction","label_ar":"Direct instruction"},` +
					`{"value":"correspondence","label":"Correspondence","label_ar":"Correspondence"},` +
					`{"value":"official_visit","label":"Official visit","label_ar":"Official visit"},` +
					`{"value":"media_commitment","label":"Media commitment","label_ar":"Media commitment"},` +
					`{"value":"committee","label":"Committee","label_ar":"Committee"}]}`},
			{matrixKey: "origin_date", label: "Origin date",
				kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "origin_record", label: "Origin record",
				kind: models.PlatformKindLink, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredConditional,
				rule: `directive_origin in ["correspondence", "official_visit", "media_commitment"]`},
			{matrixKey: "decision_reference", label: "Decision reference",
				kind: models.PlatformKindText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
			{matrixKey: "directive_text", label: "Directive text",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "required_outcome", label: "Required outcome",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "responsible_officer", label: "Responsible officer",
				kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "expected_deliverable", label: "Expected deliverable",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "plan_required", label: "Plan required",
				kind: models.PlatformKindYesNo, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			// "Rolled up from its assignments." The aggregate key is published
			// by the child dependency below; it is OMITTED from the env while
			// no assignment carries a numeric completion rate, so the field
			// resolves to nothing on a directive whose assignments have no
			// figures yet and is reported as WAITING ON DATA.
			//
			// THAT IS TRUE ONLY ONCE TASK A3 HAS SEEDED platformAssignmentTypeKey.
			// Before it does, services.platformRecordDeps.Children fails outright
			// ("no record type with key %q"), and that error is not an
			// unresolved reference, so platformClassifyDeriveError files it as
			// BROKEN CONFIGURATION — the one signal that classifier exists to
			// keep clean. An A2-only deployment therefore logs a
			// broken-configuration error on every Directive save. It is
			// expected, it is not data loss (the save succeeds; the field is
			// left unset), and A3 ends it.
			{matrixKey: "completion_rate", label: "Completion rate",
				kind: models.PlatformKindPercent, provenance: models.PlatformProvenanceDerived, required: models.PlatformRequiredNever,
				formula:     "children_" + platformAssignmentTypeKey + "_avg_completion_rate",
				recomputeOn: `[{"scope":"child","type":"` + platformAssignmentTypeKey + `","field":"completion_rate","aggregates":["avg"]}]`},
			// `matches "\S"` rather than `!= ""`: services.platformIsEmpty TRIMS
			// before deciding a value is empty, so a delay_reason of spaces
			// is no delay as far as the rest of the engine is concerned, and
			// a rule that read it as one would demand a corrective action for
			// a delay nothing else can see. platformformula has no trim().
			{matrixKey: "corrective_action", label: "Corrective action",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredConditional,
				rule: `delay_reason matches "\\S"`},
			{matrixKey: "escalation_level", label: "Escalation level",
				kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever,
				config: `{"options":[` +
					`{"value":"none","label":"None","label_ar":"None"},` +
					`{"value":"direct_manager","label":"Direct manager","label_ar":"Direct manager"},` +
					`{"value":"grade_above","label":"Grade above","label_ar":"Grade above"},` +
					`{"value":"executive_office","label":"Executive Office","label_ar":"Executive Office"}]}`},
			// ADDENDUM 4 (Task A5): a CLOSURE ARTEFACT, not a creation
			// field. The matrix marks it "Yes"; platformClosureArtefacts says why
			// this is required at the closing state instead, and
			// platformRequireAtClosureState names that state.
			{matrixKey: "verification_notes", label: "Verification notes",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAtState},
		},
		narrowed: []platformInheritedNarrowing{
			{matrixKey: "due_date", required: models.PlatformRequiredAlways},
		},
	},
	{
		key: platformDraftStudyTypeKey, name: "Draft Decision Study", icon: "file-search",
		mode: models.PlatformReferenceModeOwn, prefix: "DRF", pattern: "DRF-YYYY-NNN",
		fields: []platformPilotFieldSpec{
			{matrixKey: "proposer", label: "Proposer",
				kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "proposing_body", label: "Proposing body",
				kind: models.PlatformKindOrgUnit, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "claimed_urgency", label: "Claimed urgency",
				kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways,
				config: `{"options":[` +
					`{"value":"normal","label":"Normal","label_ar":"Normal"},` +
					`{"value":"urgent","label":"Urgent","label_ar":"Urgent"},` +
					`{"value":"immediate","label":"Immediate","label_ar":"Immediate"}]}`},
			{matrixKey: "grounds", label: "Grounds",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			// draft_text and draft_file are the pilot's only locked fields;
			// platformLockDraftFieldsAfterState points them at A5's submitted state.
			{matrixKey: "draft_text", label: "Draft text",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "draft_file", label: "Original attachment",
				kind: models.PlatformKindFile, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "received_at", label: "Received at",
				kind: models.PlatformKindDateTime, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever},
			{matrixKey: "study_deadline", label: "Study deadline",
				kind: models.PlatformKindDate, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever},
			{matrixKey: "related_refs", label: "Related references",
				kind: models.PlatformKindMultiLink, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever},
			{matrixKey: "conflict_verdict", label: "Conflict verdict",
				kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways,
				config: `{"options":[` +
					`{"value":"no_conflict","label":"No conflict","label_ar":"No conflict"},` +
					`{"value":"conflicts","label":"Conflicts","label_ar":"Conflicts"},` +
					`{"value":"duplicates","label":"Duplicates","label_ar":"Duplicates"},` +
					`{"value":"consistent","label":"Consistent","label_ar":"Consistent"}]}`},
			{matrixKey: "feasibility", label: "Feasibility verdict",
				kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways,
				config: `{"options":[` +
					`{"value":"feasible","label":"Feasible","label_ar":"Feasible"},` +
					`{"value":"feasible_with_conditions","label":"Feasible with conditions","label_ar":"Feasible with conditions"},` +
					`{"value":"not_feasible","label":"Not feasible","label_ar":"Not feasible"}]}`},
			{matrixKey: "feasibility_notes", label: "Feasibility notes",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "issuing_authority", label: "Issuing authority",
				kind: models.PlatformKindText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "affected_bodies", label: "Affected bodies",
				kind: models.PlatformKindMultiOrgUnit, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "redraft_text", label: "Proposed redraft",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredConditional,
				rule: `recommendation == "approve_as_redrafted"`},
			{matrixKey: "version", label: "Version",
				kind: models.PlatformKindNumber, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever},
			{matrixKey: "recommendation", label: "Office recommendation",
				kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways,
				config: `{"options":[` +
					`{"value":"approve_as_proposed","label":"Approve as proposed","label_ar":"Approve as proposed"},` +
					`{"value":"approve_as_redrafted","label":"Approve as redrafted","label_ar":"Approve as redrafted"},` +
					`{"value":"reject","label":"Reject","label_ar":"Reject"},` +
					`{"value":"return_for_clarification","label":"Return for clarification","label_ar":"Return for clarification"}]}`},
			{matrixKey: "study_report", label: "Study report",
				kind: models.PlatformKindFile, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			// ADDENDUM 4 (Task A5): a CLOSURE ARTEFACT, not a creation
			// field. The matrix marks it "Yes"; platformClosureArtefacts says why
			// this is required at the closing state instead, and
			// platformRequireAtClosureState names that state.
			{matrixKey: "he_decision", label: "H.E. decision",
				kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAtState,
				config: `{"options":[` +
					`{"value":"approved_original","label":"Approved original","label_ar":"Approved original"},` +
					`{"value":"approved_redrafted","label":"Approved redrafted","label_ar":"Approved redrafted"},` +
					`{"value":"amended_by_he","label":"Amended by H.E.","label_ar":"Amended by H.E."},` +
					`{"value":"rejected","label":"Rejected","label_ar":"Rejected"},` +
					`{"value":"returned_for_further_study","label":"Returned for further study","label_ar":"Returned for further study"}]}`},
			// ADDENDUM 4 (Task A5): a CLOSURE ARTEFACT, not a creation
			// field. The matrix marks it "Yes"; platformClosureArtefacts says why
			// this is required at the closing state instead, and
			// platformRequireAtClosureState names that state.
			{matrixKey: "he_reason", label: "H.E. reason",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAtState},
			// ADDENDUM 4 (Task A5): a CLOSURE ARTEFACT, not a creation
			// field. The matrix marks it "Yes"; platformClosureArtefacts says why
			// this is required at the closing state instead, and
			// platformRequireAtClosureState names that state.
			{matrixKey: "decision_date", label: "Decision date",
				kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAtState},
		},
	},
	{
		key: platformIncomingTypeKey, name: "Incoming Correspondence", icon: "mail",
		mode: models.PlatformReferenceModeOwn, prefix: "IN", pattern: "IN-YYYY-NNNN",
		fields: []platformPilotFieldSpec{
			{matrixKey: "sender", label: "Sending body",
				kind: models.PlatformKindExternalBody, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "sender_ref", label: "Their reference",
				kind: models.PlatformKindText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "letter_date", label: "Letter date",
				kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "received_date", label: "Date received",
				kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			// `sender_deadline` is NOT here: platformMatrixKey maps it onto the
			// inherited due_date COLUMN, and it is seeded as the narrowing
			// below. See that entry and platformConditionalDecisions.
			//
			// The matrix marks `attachments` Required YES on this type.
			// It is an INHERITED key, so the override goes through
			// `narrowed:` below rather than being written out here: a
			// hand-written copy freezes the kind, the config and the
			// Arabic of the day it was typed, so a later designer edit to
			// the base row would never reach this type — the exact drift
			// the narrowing mechanism exists to prevent.
			{matrixKey: "real_ask", label: "What is actually wanted",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "affected_bodies", label: "Affected bodies",
				kind: models.PlatformKindMultiOrgUnit, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "brief_view", label: "Brief — initial view",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "brief_recommendation", label: "Brief — recommendation",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "brief_file", label: "Brief file",
				kind: models.PlatformKindFile, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever},
			{matrixKey: "direction_pattern", label: "Direction pattern",
				kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways,
				config: `{"options":[` +
					`{"value":"finish_in_office","label":"Finish in the Office","label_ar":"Finish in the Office"},` +
					`{"value":"refer_out","label":"Refer out","label_ar":"Refer out"},` +
					`{"value":"refer_and_consolidate","label":"Refer and consolidate","label_ar":"Refer and consolidate"},` +
					`{"value":"file_for_information","label":"File for information","label_ar":"File for information"},` +
					`{"value":"no_action","label":"No action","label_ar":"No action"}]}`},
			{matrixKey: "direction_text", label: "Direction wording",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "coordinator", label: "Coordinating body",
				kind: models.PlatformKindOrgUnit, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredConditional,
				rule: `direction_pattern == "refer_and_consolidate"`},
			{matrixKey: "direction_round", label: "Direction round",
				kind: models.PlatformKindNumber, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever},
			{matrixKey: "consolidated", label: "Consolidated output",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		},
		narrowed: []platformInheritedNarrowing{
			// A letter filed with no letter attached is what this
			// prevents: the base type seeds `attachments` never and the
			// matrix marks it Yes here. The narrowing keeps the base's
			// kind, label and Arabic and changes the requiredness alone.
			{matrixKey: "attachments", required: models.PlatformRequiredAlways},
			// The sender's deadline IS this record's due date. Seeding it as
			// a field of its own would leave the due_date COLUMN empty, and
			// services.DeriveDeadlineFromParent — the only thing that gives a
			// Referral the deadline the matrix says is "derived from the
			// parent, not typed" — reads that column and nothing else.
			{matrixKey: "sender_deadline", required: models.PlatformRequiredAlways, label: "Their deadline"},
		},
	},
}

// platformSeedRootTypes is the pilot seed's "seed_root_types" step: the three root
// record types of the client's field matrix, their fields, and a partition of
// platform_records for each.
//
// THE PARTITION IS CREATED IN THE SAME TRANSACTION AS THE TYPE, and that is
// the whole reason the DDL is here rather than in a later migration: Postgres
// validates the DEFAULT partition under ACCESS EXCLUSIVE when a new partition
// is created and errors if any row would belong to it, so the only moment a
// type can be given a partition for free is before its first record exists
// (spec §7.7, docs/superpowers/eo-plan1-carry-forward.md).
//
// models.ValidateReferencePrefix is called for each type BEFORE it is created,
// against everything already in the register, rather than trusting the data
// here: `reference` is unique per PARTITION only, so global uniqueness of
// references rests entirely on prefixes never overlapping. All three types are
// own-mode, which is the only kind the rule governs (platformSeedPilotTypes carries
// the call, and Task A3's parent-derived children are exempt from it).
//
// Every sub-step returns its error; nothing is logged and skipped.
func platformSeedRootTypes(tx *gorm.DB) (bool, error) {
	base, baseFields, err := platformPilotBase(tx)
	if err != nil {
		return false, err
	}
	if err := platformSeedPilotTypes(tx, platformPilotRootTypes, base, baseFields); err != nil {
		return false, err
	}
	return true, nil
}

// platformPilotBase reads the abstract base type and its STORED field definitions,
// which every pilot type inherits and a narrowing copies.
//
// The definitions come from the DATABASE, not from platformBaseFieldDefs in memory:
// the designer can edit a base field, and copying the Go source would make
// every override a snapshot of what the base type looked like on the day this
// file was written — the drift the copy exists to avoid.
func platformPilotBase(tx *gorm.DB) (models.PlatformRecordType, []models.PlatformFieldDef, error) {
	var base models.PlatformRecordType
	if err := tx.Where("key = ?", platformBaseTypeKey).Limit(1).Find(&base).Error; err != nil {
		return base, nil, fmt.Errorf("read record type %q: %w", platformBaseTypeKey, err)
	}
	if base.ID == uuid.Nil {
		return base, nil, fmt.Errorf("record type %q is missing; the platform seed must run before the pilot seed", platformBaseTypeKey)
	}
	var baseFields []models.PlatformFieldDef
	if err := tx.Where("record_type_id = ?", base.ID).Order("sort_order, key").Find(&baseFields).Error; err != nil {
		return base, nil, fmt.Errorf("read the inherited field definitions: %w", err)
	}
	if len(baseFields) == 0 {
		return base, nil, fmt.Errorf("record type %q has no field definitions; the platform seed must run before the pilot seed", platformBaseTypeKey)
	}
	return base, baseFields, nil
}

// platformSeedPilotTypes creates one group of pilot record types: the type row, its
// own partition of platform_records, and its field definitions. Both type-seeding
// steps go through it, so a rule added here reaches the roots and the children
// alike.
//
// ParentTypeID is the BASE type for every pilot type, including the sub types.
// The record-type parent is the FIELD-INHERITANCE parent
// (services.ResolveEffectiveFields walks it); the matrix's "Sub of Directive"
// is a hierarchy of RECORDS, carried by parent_record_id and the reference
// pattern. Pointing Execution Plan's type at the Directive type would give
// every plan the Directive's thirteen fields, which the matrix does not ask
// for.
func platformSeedPilotTypes(tx *gorm.DB, specs []platformPilotTypeSpec, base models.PlatformRecordType, baseFields []models.PlatformFieldDef) error {
	for _, spec := range specs {
		switch spec.mode {
		case models.PlatformReferenceModeOwn, models.PlatformReferenceModeParent:
		default:
			return fmt.Errorf("record type %q has reference mode %q; it must be %q or %q, and defaulting it would silently number a child type as a root", spec.key, spec.mode, models.PlatformReferenceModeOwn, models.PlatformReferenceModeParent)
		}
		// A parent-derived type issues every reference inside its parent's, so
		// a prefix of its own would be a small lie that ValidateTypeEdit then
		// holds in place (a prefix change is destructive once records exist,
		// and after that takes a §7.14 confirmed destructive edit).
		if spec.mode == models.PlatformReferenceModeParent && spec.prefix != "" {
			return fmt.Errorf("record type %q is parent-derived and carries the prefix %q; a parent-derived type owns no prefix", spec.key, spec.prefix)
		}
		t := models.PlatformRecordType{
			ID:           uuid.New(),
			Key:          spec.key,
			Name:         spec.name,
			NameAr:       spec.name, // English stands in; no Arabic is invented
			Icon:         spec.icon,
			ParentTypeID: &base.ID,
			IsAbstract:   false,
			// ReferencePattern has no default and models.ValidateTypeEdit
			// treats a later change to it as destructive once records exist,
			// so it is set deliberately, from the matrix, for every type.
			ReferencePrefix:  spec.prefix,
			ReferenceMode:    spec.mode,
			ReferencePattern: spec.pattern,
			Capabilities:     datatypes.JSON(`[]`),
			IsActive:         true,
			// PartitionPending is cleared AFTER the partition exists, by the
			// explicit update below rather than here: the column carries
			// `gorm:"default:true"`, and GORM omits a zero-valued field with a
			// default tag from its INSERT, so `PartitionPending: false` here
			// would silently insert the DEFAULT and the label would claim the
			// opposite of the truth.
		}

		// Read the register back for every type, so each is validated against
		// the ones already written by this same step as well as against what
		// was there before. One query on the transaction's own handle.
		var existing []models.PlatformRecordType
		if err := tx.Find(&existing).Error; err != nil {
			return fmt.Errorf("read the record type register: %w", err)
		}
		if err := models.ValidateReferencePrefix(t, existing); err != nil {
			return fmt.Errorf("record type %q: %w", spec.key, err)
		}
		if err := tx.Create(&t).Error; err != nil {
			return fmt.Errorf("create record type %q: %w", spec.key, err)
		}
		if err := migrations.CreatePlatformRecordPartition(tx, t.Key, t.ID); err != nil {
			return err
		}
		// Only now: the label says "this type's records are in the default
		// partition", and that stopped being true one statement ago.
		if err := tx.Model(&models.PlatformRecordType{}).Where("id = ?", t.ID).
			Update("partition_pending", false).Error; err != nil {
			return fmt.Errorf("clear partition_pending on %q: %w", spec.key, err)
		}

		defs, err := platformPilotFieldDefs(spec, t.ID, baseFields)
		if err != nil {
			return err
		}
		for _, d := range defs {
			if err := tx.Create(&d).Error; err != nil {
				return fmt.Errorf("create field %q on %q: %w", d.Key, spec.key, err)
			}
		}
		log.Printf("EO pilot: seeded record type %q (%s, %s) with %d fields and its own partition %s",
			spec.key, spec.pattern, spec.mode, len(defs), migrations.PlatformRecordPartitionName(spec.key))
	}
	return nil
}

// platformSeedChildTypes is the pilot seed's "seed_child_types" step: the eight sub
// types of the pilot, their fields, and a partition of platform_records for each.
//
// It is a STEP OF ITS OWN, not an extension of seed_root_types: the applied
// row for that step already exists on every database that has booted Task A2,
// so work folded into it would never run there (see platformPilotStep).
func platformSeedChildTypes(tx *gorm.DB) (bool, error) {
	base, baseFields, err := platformPilotBase(tx)
	if err != nil {
		return false, err
	}
	// The roots must exist first: the children's reference patterns extend
	// them, their roll-ups name them, and a child seeded against a missing
	// root would be a type nothing can parent.
	for _, key := range []string{platformDirectiveTypeKey, platformDraftStudyTypeKey, platformIncomingTypeKey} {
		var n int64
		if err := tx.Model(&models.PlatformRecordType{}).Where("key = ?", key).Count(&n).Error; err != nil {
			return false, fmt.Errorf("check root record type %q: %w", key, err)
		}
		if n == 0 {
			return false, fmt.Errorf("record type %q is missing; the pilot's root types must be seeded before its child types", key)
		}
	}
	if err := platformSeedPilotTypes(tx, platformPilotChildTypes, base, baseFields); err != nil {
		return false, err
	}
	return true, nil
}

// platformPilotFieldDefs turns one type spec into field definitions.
//
// Every matrix key goes through platformMatrixKey and A1's rule — declare a field
// iff !isColumn && !isEngineManaged — so a renamed key is declared under the
// ENGINE spelling (a field keyed with the matrix spelling would land in the
// values bag and shadow nothing) and an engine-managed key is dropped however
// the matrix marks it.
//
// Every label goes through platformUntranslatedLabel, which puts the English in both
// labels and marks the field as awaiting the client's Arabic sign-off. Writing
// the two assignments by hand would bypass the marker invisibly and nothing
// would fail, so TestRootTypeFieldsAwaitArabicSignOff asserts the result.
func platformPilotFieldDefs(spec platformPilotTypeSpec, typeID uuid.UUID, baseFields []models.PlatformFieldDef) ([]models.PlatformFieldDef, error) {
	out := make([]models.PlatformFieldDef, 0, len(spec.fields)+len(spec.narrowed))
	// Own fields sort after the seventeen inherited ones, which use 1..17.
	order := 100
	for _, f := range spec.fields {
		key, isColumn, isEngineManaged := platformMatrixKey(f.matrixKey)
		// REFUSED, not skipped, for ANY key the base type defines — not only
		// for a COLUMN key. The two failures differ and both are silent:
		//
		//   a COLUMN key written here used to be DROPPED outright (no error,
		//   no log), so the type lost the field entirely;
		//
		//   a VALUES-BAG key the base defines — `attachments` is the only one
		//   today — is not dropped, it is written as a second, hand-made
		//   definition that shadows the inherited row at the ancestor's slot
		//   while freezing the kind, config and Arabic of the day it was
		//   typed. That is the drift `narrowed:` exists to prevent, and
		//   Task A2 shipped exactly it before addendum 3.
		//
		// The base type's STORED definitions are the authority here, not
		// platformMatrixKey's isColumn flag, which only knows about columns.
		if _, inherited := platformFindFieldDef(baseFields, key); inherited {
			what := "an inherited field"
			if isColumn {
				what = "an platform_records COLUMN"
			}
			return nil, fmt.Errorf("record type %q declares %q (matrix %q) under `fields:`, but it is %s the base type already defines; narrow it through `narrowed:` instead, which copies the base's stored row", spec.key, key, f.matrixKey, what)
		}
		if isEngineManaged {
			// Never declarable by a pilot type: the engine owns the value
			// (record identity, workflow state), so no form may ask for it.
			continue
		}
		if f.required == models.PlatformRequiredConditional && strings.TrimSpace(f.rule) == "" {
			return nil, fmt.Errorf("field %q on %q is conditional with no required_rule; services.ValidateRecordValues returns a hard error for that, so every save of the type would fail", key, spec.key)
		}
		if f.required != models.PlatformRequiredConditional && strings.TrimSpace(f.rule) != "" {
			return nil, fmt.Errorf("field %q on %q carries a required_rule but is %q, so the rule is never evaluated", key, spec.key, f.required)
		}
		if (f.provenance == models.PlatformProvenanceDerived) != (strings.TrimSpace(f.formula) != "") {
			return nil, fmt.Errorf("field %q on %q: a derived field needs a formula and a formula needs a derived field", key, spec.key)
		}
		d := models.PlatformFieldDef{
			ID:           uuid.New(),
			RecordTypeID: typeID,
			Key:          key,
			Kind:         f.kind,
			Provenance:   f.provenance,
			RequiredMode: f.required,
			RequiredRule: f.rule,
			Config:       datatypes.JSON(platformJSONOr(f.config, `{}`)),
			Formula:      f.formula,
			RecomputeOn:  datatypes.JSON(platformJSONOr(f.recomputeOn, `[]`)),
			SortOrder:    order,
		}
		out = append(out, platformUntranslatedLabel(d, f.label))
		order++
	}

	for _, n := range spec.narrowed {
		key, _, isEngineManaged := platformMatrixKey(n.matrixKey)
		if isEngineManaged {
			return nil, fmt.Errorf("record type %q narrows %q, which the engine owns", spec.key, key)
		}
		src, ok := platformFindFieldDef(baseFields, key)
		if !ok {
			return nil, fmt.Errorf("record type %q narrows inherited field %q, which the base type does not define", spec.key, key)
		}
		// A copy of the base's definition, so the label, kind, options and
		// provenance cannot drift from the inherited field this replaces.
		d := src
		d.ID = uuid.New()
		d.RecordTypeID = typeID
		d.RequiredMode = n.required
		d.RequiredRule = n.rule
		if n.label != "" {
			d = platformUntranslatedLabel(d, n.label)
		}
		if n.provenance != "" {
			switch n.provenance {
			case models.PlatformProvenanceUser, models.PlatformProvenanceAuto, models.PlatformProvenanceSystem:
			default:
				// NOT `derived`: a derived field needs a formula (the guard on
				// the own-field path above says so, and RecomputeDerived skips
				// a derived field without one), and the mechanisms that write
				// these columns are link rules and the create request, not
				// §7.5 formulas. A narrowing to `derived` would therefore ask
				// for a formula that would compute a SECOND value for a column
				// something else already writes.
				return nil, fmt.Errorf("narrowing of %q on %q: provenance %q cannot be set here", key, spec.key, n.provenance)
			}
			d.Provenance = n.provenance
		}
		if (n.required == models.PlatformRequiredConditional) != (strings.TrimSpace(n.rule) != "") {
			return nil, fmt.Errorf("narrowing of %q on %q: a conditional needs a rule and a rule needs a conditional", key, spec.key)
		}
		out = append(out, d)
	}
	return out, nil
}

// platformFindFieldDef returns the definition with key, if defs has one.
func platformFindFieldDef(defs []models.PlatformFieldDef, key string) (models.PlatformFieldDef, bool) {
	for _, d := range defs {
		if d.Key == key {
			return d, true
		}
	}
	return models.PlatformFieldDef{}, false
}

// platformJSONOr is s, or fallback when s is blank. The columns are jsonb and an
// empty []byte is not valid JSON.
func platformJSONOr(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

// ── Task A3: the eight child types ──────────────────────────────────────────

// platformMatrixFieldNotSeeded records one row of the client's field matrix that the
// seed deliberately does NOT turn into a field definition.
//
// There is exactly one, and it is a modelling consequence rather than a
// refusal: spec §7.3 drops the `table` kind from the catalogue, so Execution
// Plan's `plan_stages` becomes a child record type. Without this registry the
// omission would be indistinguishable from a field somebody forgot — and the
// matrix-reading tests, which demand that every row of a type's table is
// seeded, would have to be weakened with an unexplained exception.
type platformMatrixFieldNotSeeded struct {
	TypeKey   string
	MatrixKey string
	// Instead names what carries the matrix's requirement instead.
	Instead string
	Why     string
}

// platformMatrixFieldsNotSeeded is the whole of it.
var platformMatrixFieldsNotSeeded = []platformMatrixFieldNotSeeded{
	{platformDraftStudyTypeKey, "related_refs",
		"the decisions_base capability, which WRITES the key and reserves it",
		"TASK A6. Task A3 seeded it, as the matrix asks: Auto, multi_link, \"Related references\". Task B2's decisions_base returns `related_refs` from ReservedKeys, and services.platformCapabilitiesCheckConfig refuses a record type whose field definitions name a reserved key — at the FIRST REQUEST against the type, not at seed time. The capability and the declaration cannot both stand, and ReservedKeys is the only guard against a request writing a key the capability owns (a transition field change needs no field definition to be admitted), so the declaration goes. It is removed by platformEnableCapabilities, in the same step that enables the capability, rather than by editing A3's spec: A3's applied row means a spec edit would never re-run on a database that has booted, and the two changes must land together or the type is unusable in between. THE COST, which the client can see: the matrix lists `related_refs` as a labelled field and the seeded configuration now has no label, no Arabic and no entry in the effective field set for it, so a definition-driven UI has nothing to render the capability-written value with. That is an engine gap — a capability that owns a key should be able to describe it — and not a reason to keep a declaration that disables the type. See platformCapabilityReservedFieldRemovals.",
	},
	{platformDirectiveTypeKey, "responsible_officer",
		"the Directive's own `assigned_user_id`, required at creation",
		"CLIENT RULING: Responsible officer and Assigned user named the same person, so the form asked twice. Assigned user stays — it is the column My Assigned and the assignee transition rules read — and is required on the Directive; Responsible officer is removed by platformDirectiveAssigneeReplacesResponsibleOfficer, which also repoints the Directive -> Task map's `owner` at it.",
	},
	{platformExecutionPlanTypeKey, "plan_stages",
		"the child record type " + platformStageTypeKey,
		"The matrix gives it the kind `Table (stage, weeks, body, output)` and spec §7.3 DROPS `table` from the kind catalogue: Assignment's `from_stage` is a `Link (plan stage)`, and a link needs a RECORD to point at — you cannot cleanly reference a row inside a table field. So the four columns become the four fields of a child type, the plan's stages are its child records, and `total_weeks` (`Sum of the stages`) is a real roll-up over them instead of arithmetic over a blob nothing can address.",
	},
}

// platformMatrixFieldIsNotSeeded reports whether (typeKey, matrixKey) is recorded as
// deliberately unseeded.
func platformMatrixFieldIsNotSeeded(typeKey, matrixKey string) bool {
	for _, e := range platformMatrixFieldsNotSeeded {
		if e.TypeKey == typeKey && e.MatrixKey == matrixKey {
			return true
		}
	}
	return false
}

// platformEngineKeyDecision records one matrix cell that AN ENGINE MECHANISM READS
// OR WRITES UNDER A SPELLING DIFFERENT FROM THE MATRIX'S.
//
// THE RULE WAS ORIGINALLY STATED TOO NARROWLY — "a field the matrix marks
// Derived or Auto whose value an engine mechanism writes to a COLUMN" — and a
// confidentiality control slipped through it in Task A3's first round.
// Referral's `visibility` is not a column and is not written by the engine at
// all: it is a VALUES-BAG key the repository READS, under the name
// `visible_to`, to decide who may see the record. A column-shaped rule is
// structurally blind to it. The rule is therefore: ANY KEY AN ENGINE
// MECHANISM READS OR WRITES UNDER A DIFFERENT SPELLING, whichever direction
// the value travels and whichever storage it uses.
//
// Why it matters in both directions. A key the engine WRITES, seeded under the
// matrix spelling, leaves the clerk reading an empty field beside a column the
// engine has already filled. A key the engine READS, seeded under the matrix
// spelling, is worse: the configuration looks enforced and the mechanism never
// fires, because it is looking for a word that is not there. Neither is
// reported by anything — validation sees a well-formed field in both cases.
//
// The registry is the statement of which cells those are and what reads or
// writes each. TestEoEngineKeyDecisionsAreDeclaredAsTheEngineSpellsThem checks
// every entry against the seeded rows, and the required-mode sweep consults it
// before applying its naive matrix-to-engine mapping, so an entry cannot drift
// from what was seeded and a cell cannot be excused from the sweep without one.
type platformEngineKeyDecision struct {
	TypeKey   string
	MatrixKey string
	// EngineKey is the key the engine knows the value by.
	EngineKey string
	// IsColumn is true when EngineKey is an platform_records column rather than a
	// values-bag key. It is checked against platformMatrixKey, so the registry and
	// the key map cannot disagree about where a value lives.
	IsColumn bool
	// MatrixRequired is the Required cell verbatim.
	MatrixRequired string
	// Mechanism names the code that reads or writes the key.
	Mechanism string
	// SeededMode and SeededProvenance are what the narrowing actually says.
	SeededMode       string
	SeededProvenance string
	Why              string
}

// platformEngineKeyDecisions is the registry, total over the pilot — Task A2's
// `sender_deadline` included, so that the inventory is in one place.
var platformEngineKeyDecisions = []platformEngineKeyDecision{
	{platformAssignmentTypeKey, "due_date", "due_date", true, "Inherited",
		"services.platformRefreshSchedule writes it: the end of its from_stage, else the directive's due date",
		models.PlatformRequiredNever, models.PlatformProvenanceAuto,
		"Client ruling: an Assignment carries its directive's due date, locked; the clock that escalates it is the Directive's. Derived by platformAssignmentInheritsDirectiveFields."},
	{platformAssignmentTypeKey, "priority", "priority", true, "Inherited",
		"services.RecomputeDerived reads ancestor_platform_directive_priority; the value is stored on the record",
		models.PlatformRequiredNever, models.PlatformProvenanceDerived,
		"Client ruling: an Assignment carries its directive's details, locked, as the Execution Plan does. Derived from the Directive (parent or grandparent) by platformAssignmentInheritsDirectiveFields."},
	{platformAssignmentTypeKey, "classification", "sensitivity", true, "Inherited",
		"services.RecomputeDerived reads ancestor_platform_directive_sensitivity; the value is stored on the record",
		models.PlatformRequiredNever, models.PlatformProvenanceDerived,
		"Client ruling: an Assignment carries its directive's details, locked, as the Execution Plan does. Derived from the Directive (parent or grandparent) by platformAssignmentInheritsDirectiveFields."},
	{platformAssignmentTypeKey, "owner_department", "owning_body_id", true, "Inherited",
		"services.RecomputeDerived reads ancestor_platform_directive_owning_body_id; the value is stored on the record",
		models.PlatformRequiredNever, models.PlatformProvenanceDerived,
		"Client ruling: an Assignment carries its directive's details, locked, as the Execution Plan does. Derived from the Directive (parent or grandparent) by platformAssignmentInheritsDirectiveFields."},
	{platformAssignmentTypeKey, "directive_origin", "directive_origin", false, "Inherited",
		"services.RecomputeDerived reads ancestor_platform_directive_directive_origin; the value is stored on the record",
		models.PlatformRequiredNever, models.PlatformProvenanceDerived,
		"Client ruling: an Assignment carries its directive's details, locked, as the Execution Plan does. Derived from the Directive (parent or grandparent) by platformAssignmentInheritsDirectiveFields."},
	{platformExecutionPlanTypeKey, "directive_origin", "directive_origin", false, "Inherited",
		"services.RecomputeDerived reads ancestor_platform_directive_directive_origin; services.platformApplyValues stores it",
		models.PlatformRequiredNever, models.PlatformProvenanceDerived,
		"Client ruling: an Execution Plan carries its directive's subjects and directive source, locked. Derived from the parent Directive by platformPlanInheritsDirectiveSubjectAndSource."},
	{platformExecutionPlanTypeKey, "priority", "priority", true, "Inherited",
		"services.RecomputeDerived reads ancestor_platform_directive_priority; services.platformRecordColumnWriters writes the column",
		models.PlatformRequiredNever, models.PlatformProvenanceDerived,
		"Client ruling: an Execution Plan shows its directive's details and they are locked. The plan's own field is derived from the parent Directive by platformPlanInheritsDirectiveFields; only the subjects are the plan's own."},
	{platformExecutionPlanTypeKey, "classification", "sensitivity", true, "Inherited",
		"services.RecomputeDerived reads ancestor_platform_directive_sensitivity; services.platformRecordColumnWriters writes the column",
		models.PlatformRequiredNever, models.PlatformProvenanceDerived,
		"Client ruling: an Execution Plan shows its directive's details and they are locked. The plan's own field is derived from the parent Directive by platformPlanInheritsDirectiveFields; only the subjects are the plan's own."},
	{platformExecutionPlanTypeKey, "owner_department", "owning_body_id", true, "Inherited",
		"services.RecomputeDerived reads ancestor_platform_directive_owning_body_id; services.platformRecordColumnWriters writes the column",
		models.PlatformRequiredNever, models.PlatformProvenanceDerived,
		"Client ruling: an Execution Plan shows its directive's details and they are locked. The plan's own field is derived from the parent Directive by platformPlanInheritsDirectiveFields; only the subjects are the plan's own."},
	{platformExecutionPlanTypeKey, "due_date", "due_date", true, "Inherited",
		"services.platformSchedulePlanDue writes plan_end into the column on every save",
		models.PlatformRequiredNever, models.PlatformProvenanceAuto,
		"Client ruling: an Execution Plan shows its directive's details and they are locked. The plan's own field is derived from the parent Directive by platformPlanInheritsDirectiveFields; only the subjects are the plan's own."},
	{platformIncomingTypeKey, "sender_deadline", "due_date", true, "Yes",
		"the clerk types it; services.platformRecordColumnWriters writes rec.DueDate",
		models.PlatformRequiredAlways, models.PlatformProvenanceUser,
		"Task A2's. \"Every internal clock is derived from this date\" (matrix:282), and the only mechanism that derives a child's deadline reads parent.DueDate, the column. Kept here so the inventory is complete."},

	{platformReferralTypeKey, "deadline", "due_date", true, "Derived",
		"services.DeriveDeadlineFromParent, applied by the save pipeline from the parent LINK TYPE's derive_deadline_from_parent and its offset; it writes rec.DueDate",
		models.PlatformRequiredNever, models.PlatformProvenanceAuto,
		"\"Counted back from the sender's deadline\" (matrix:300) and \"Deadline derived from the parent, not typed\" (matrix:295). Provenance `auto`, not `derived`: services.ValidateRecordValues refuses a submitted value for an auto field, which is exactly what \"not typed\" means — while `derived` additionally demands a §7.5 FORMULA, and the mechanism here is a link rule. A formula would compute a second value for a column something else already writes. REQUIRES TASK A4: the mechanism is armed by the link type between Incoming Correspondence and Referral, and until that link type carries derive_deadline_from_parent no Referral gets a deadline at all and no clerk may type one. DeriveDeadlineFromParent returns nil silently when the parent has no due date, which is why Incoming's sender_deadline is `always`."},

	{platformDecisionTypeKey, "decision_number", "reference", true, "Auto",
		"services.RenderReference, through platformRecordService.allocateReference, which renders this type's ReferencePattern into rec.Reference",
		models.PlatformRequiredNever, models.PlatformProvenanceAuto,
		"The matrix's Options cell IS the reference pattern (DEC-YYYY-NNN, matrix:171) and the type's own sequence renders it. A separate auto-number field would be a number nothing allocates, sitting blank beside the reference the engine had already issued. Seeded as a narrowing that carries the matrix's label, \"Decision number\", over the inherited `reference`."},

	{platformOutgoingTypeKey, "out_ref", "reference", true, "Auto",
		"services.RenderReference, through platformRecordService.allocateReference",
		models.PlatformRequiredNever, models.PlatformProvenanceAuto,
		"OUT-YYYY-NNNN (matrix:316) is this type's own reference pattern; see platform_decision_record.decision_number."},

	{platformDecisionTypeKey, "source_study", "parent_record_id", true, "Auto",
		"the create request's parent_record_id, denormalised onto platform_records (spec §7.6)",
		models.PlatformRequiredNever, models.PlatformProvenanceAuto,
		"\"Link (ticket) / Auto / The parent draft study\" (matrix:179) is the record's parent, and the parent is a column. A values-bag `source_study` would be a second, hand-typed pointer at the record the hierarchy already names, free to disagree with it."},

	{platformTaskTypeKey, "parent_ticket", "parent_record_id", true, "Yes",
		"the create request's parent_record_id",
		models.PlatformRequiredNever, models.PlatformProvenanceAuto,
		"The matrix marks it Yes — \"Hangs off anything, including across subsystems\" — and the key is the parent_record_id COLUMN, whose base definition is provenance `auto` because the client chooses the parent on the create REQUEST, not as a value. services.ValidateRecordValues EXEMPTS auto fields from requiredness entirely (it rejects a submitted value and moves on before the required check), so `always` here would be configuration that looks like enforcement and can never refuse anything — this programme's signature defect. It is seeded `never` and the requirement is recorded here instead. WHAT DOES ENFORCE IT: the four parent-derived types and the stage type cannot be created without a parent at all, because services.RenderReference refuses a parent-derived pattern with no parent reference (TestEoPilotReferencePatternsRenderAndRefuse pins this). Task takes its OWN sequence, so that refusal does not apply to it: nothing today stops a parentless Task. CLOSING IT NEEDS A CREATE-PATH RULE, AND A LINK TYPE CANNOT DO IT: PlatformLinkType.Cardinality is an UPPER bound (services.ValidateLink reads it as \"at most one outgoing link of this type\"), and ValidateLink is only reached when a parent was supplied at all — platformRecordService.applyLinkRules returns early on a nil parent. So Task A4 should seed Task's polymorphic link type and leave this item OPEN; the work is a rule in the create path, and whoever writes it owns the Task question, whose parent may be of any type in any subsystem."},

	{platformTaskTypeKey, "due_date", "due_date", true, "Yes",
		"the clerk types it; services.platformRecordColumnWriters writes rec.DueDate",
		models.PlatformRequiredAlways, models.PlatformProvenanceUser,
		"\"The clock that drives reminders and escalation\" (matrix:526). An ordinary narrowing of the inherited column to `always`: the clock really does watch a Task, so the inherited Conditional holds unconditionally here. Client ruling: only the Task has its own entered due date; everything above it flows down from the plan."},
	{platformAssignmentTypeKey, "completion_rate", "completion_rate", false, "Yes",
		"services.RecomputeDerived reads children_platform_task_avg_completion_rate; platformRefreshAncestorRollups recalculates it when a task changes",
		models.PlatformRequiredNever, models.PlatformProvenanceDerived,
		"Client ruling: an Assignment's completion is calculated as its work progresses, from the average completion of its tasks, never typed. Set by platformAssignmentCompletionFromTasks."},
	{platformTaskTypeKey, "completion_rate", "completion_rate", false, "No",
		"services.platformStampStateCompletion writes it on create and on every transition from the task's state",
		models.PlatformRequiredNever, models.PlatformProvenanceAuto,
		"Client ruling: a Task's completion follows its state as the work progresses (Open 0%, In progress 50%, Closed 100%), never typed. Set by platformTaskCompletionFromState."},
	{platformTaskTypeKey, "priority", "priority", true, "Inherited",
		"services.RecomputeDerived reads ancestor_platform_directive_priority; the value is stored on the record",
		models.PlatformRequiredNever, models.PlatformProvenanceDerived,
		"Client ruling: a Task carries its directive's details, locked, except its owning body and its own entered due date. Derived from the Directive above it by platformTaskInheritsDirectiveFields."},
	{platformTaskTypeKey, "classification", "sensitivity", true, "Inherited",
		"services.RecomputeDerived reads ancestor_platform_directive_sensitivity; the value is stored on the record",
		models.PlatformRequiredNever, models.PlatformProvenanceDerived,
		"Client ruling: a Task carries its directive's details, locked, except its owning body and its own entered due date. Derived from the Directive above it by platformTaskInheritsDirectiveFields."},
	{platformTaskTypeKey, "directive_origin", "directive_origin", false, "Inherited",
		"services.RecomputeDerived reads ancestor_platform_directive_directive_origin; the value is stored on the record",
		models.PlatformRequiredNever, models.PlatformProvenanceDerived,
		"Client ruling: a Task carries its directive's details, locked, except its owning body and its own entered due date. Derived from the Directive above it by platformTaskInheritsDirectiveFields."},

	{platformTaskTypeKey, "owner_department", "owning_body_id", true, "Yes",
		"the clerk types it; services.platformRecordColumnWriters writes rec.OwningBodyID",
		models.PlatformRequiredAlways, models.PlatformProvenanceUser,
		"One of Task A1's six renames, and the base type ALREADY seeds owning_body_id `always`+`user`. No narrowing is seeded, deliberately: an override that changes nothing is a second row to keep in step with the first for no gain. Listed here because it is a renamed matrix cell and the inventory is meant to be total."},

	// The entry that the column-only rule could not see.
	{platformReferralTypeKey, "visibility", "visible_to", false, "Auto",
		"repository.applyPlatformRecordVisibility READS it (internal/repository/platform_record_repository.go:438-463) through repository.platformVisibleToKey, on every list, against PlatformRecordFilter.VisibleToDepartmentIDs; the pilot seed writes it, as a §7.5 own-scope derivation from referred_body",
		models.PlatformRequiredNever, models.PlatformProvenanceDerived,
		"Spec §7.11's row-level visibility, and the ONE registry entry whose engine key is a values-bag key rather than a column — which is why the rule is now about SPELLING rather than storage. The engine does not write this key; it READS it, so a field seeded under the matrix's `visibility` is not an empty field beside a full column but something worse: a confidentiality control that looks configured while the mechanism searches for a word that is not there, and every Referral in a government register is visible to everyone. Seeded `derived` with the formula `referred_body` so the matrix's \"the referred body only\" is computed on every save rather than waiting for a writer that does not exist, and so that ValidateRecordValues refuses a clerk's attempt to set their own record's visibility. The repository's own clause treats an ABSENT visible_to as unrestricted, so a derivation that failed would fail OPEN — which is why referred_body being `always` on this type is load-bearing, not incidental."},
}

// platformPilotChildTypes is the eight sub types, in the matrix's order within each
// CFF. Every `label` is the matrix's English wording; no Arabic is invented.
//
// THE ELEVENTH TYPE. platform_execution_plan_stage has no section in the client's
// matrix, and that is the point: it is a consequence of spec §7.3 dropping the
// `table` kind, not a client requirement. Its four fields are the four columns
// the matrix names inside Execution Plan's `plan_stages` cell —
// `Table (stage, weeks, body, output)` — and the row is marked Required Yes,
// so all four are `always`. See platformMatrixFieldsNotSeeded.
//
// REFERENCE MODES come from the matrix's own patterns and are not re-derived
// here (the brief's addendum 4):
//
//	parent-derived: Execution Plan, Execution Plan Stage, Assignment,
//	                Objection, Referral — exempt from ValidateReferencePrefix,
//	                because a parent-derived reference is its parent's plus a
//	                suffix the parent's sequence can never produce.
//	own sequence:   Decision Record (DEC), Outgoing Reply (OUT), Task (TSK) —
//	                governed by the rule, and none of the three overlaps the
//	                roots' EO-DIR, DRF or IN in either direction.
//
// Task is the §7.9 TWO-MODE CASE and must not be collapsed into parent-derived
// numbering: "Universal type. Hangs off anything, including across subsystems.
// Always blocks its parent from closing" (matrix:520) — its own sequence AND a
// parent.
var platformPilotChildTypes = []platformPilotTypeSpec{
	// ── EO-DIR ───────────────────────────────────────────────────────────
	{
		key: platformExecutionPlanTypeKey, name: "Execution Plan", icon: "map",
		mode: models.PlatformReferenceModeParent, prefix: "",
		// The matrix writes this pattern `EO-DIR-YYYY-NNN-P` (matrix:90),
		// WITHOUT the `#`. That text cannot be rendered: services'
		// parsePlatformPattern reads a parent-derived pattern as the parent's
		// segments followed by one segment of letters then `#`, so
		// `...-NNN-P` falls through to the own-sequence branch and is
		// rejected for not ending in YYYY then a run of N. Seeded verbatim it
		// would not misnumber a plan — it would make every Execution Plan
		// UNCREATABLE, at allocateReference, with no plan ever reaching the
		// database to show it.
		//
		// Adding the `#` is right rather than merely expedient, for two
		// reasons. PlatformSequenceScope partitions the counter PER PARENT
		// (pattern + "|" + parentRef), so -P1 is the first plan on THAT
		// directive and the client's "one per directive" is satisfied by the
		// number always reading 1; a replan is -P2, which is what
		// `supersedes` is for. And relaxing the grammar instead would be
		// worse: RenderReference would emit no sequence at all, so two plans
		// on one directive would collide on a `reference` that is unique per
		// PARTITION only.
		//
		// IT IS NOT A ONE-OFF. Four more matrix types use the same
		// unrenderable bare-suffix form, all of them "one per parent":
		// CMT-YYYY-NN-R (:256), MED-YYYY-NNN-BP (:357), REQ-YYYY-NNNN-APT
		// (:416) and REQ-YYYY-NNNN-DIR (:430). The designed answer is a
		// parent-derived SINGLETON pattern with a cardinality guarantee,
		// which is engine work; see the carry-forward doc, where it is framed
		// for the client as a choice rather than as a patch to one reference.
		pattern: "EO-DIR-YYYY-NNN-P#",
		fields: []platformPilotFieldSpec{
			{matrixKey: "plan_summary", label: "Plan summary",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			// `plan_stages` is NOT here: it is the stage child type. See
			// platformMatrixFieldsNotSeeded.
			//
			// `total_weeks` is "Sum of the stages", and with the stages as
			// records that is a §7.5 child roll-up rather than arithmetic
			// over a blob. The env key services.platformAddChildAggregates
			// publishes is children_<type key>_<aggregate>_<field>, so the
			// formula names the stage type and its `weeks` field by key:
			// TestEoDerivedRollUpsNameASeededTypeAndField proves both exist,
			// because a formula over a type that is not seeded resolves to
			// nothing for ever and is logged as waiting on data.
			{matrixKey: "total_weeks", label: "Total duration (weeks)",
				kind: models.PlatformKindNumber, provenance: models.PlatformProvenanceDerived, required: models.PlatformRequiredNever,
				formula:     "children_" + platformStageTypeKey + "_sum_weeks",
				recomputeOn: `[{"scope":"child","type":"` + platformStageTypeKey + `","field":"weeks","aggregates":["sum"]}]`},
			{matrixKey: "plan_start", label: "Plan start",
				kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "plan_end", label: "Plan end",
				kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "approved_by", label: "Approved by",
				kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "approval_date", label: "Approval date",
				kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "supersedes", label: "Supersedes",
				kind: models.PlatformKindLink, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
				config: `{"target_type_key":"` + platformExecutionPlanTypeKey + `"}`},
		},
	},
	{
		key: platformStageTypeKey, name: "Execution Plan Stage", icon: "list-ordered",
		mode: models.PlatformReferenceModeParent, prefix: "",
		// Three levels, like the spec's own CMT-YYYY-NN-M#-I# example: the
		// parent is an Execution Plan, whose reference already carries the
		// directive's.
		pattern: "EO-DIR-YYYY-NNN-P#-S#",
		fields: []platformPilotFieldSpec{
			{matrixKey: "stage", label: "Stage",
				kind: models.PlatformKindText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			// `weeks` is what Execution Plan's total_weeks sums. Renaming it
			// breaks that roll-up silently in production and loudly in
			// TestEoDerivedRollUpsNameASeededTypeAndField.
			{matrixKey: "weeks", label: "Duration (weeks)",
				kind: models.PlatformKindNumber, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "body", label: "Owning body for this stage",
				kind: models.PlatformKindOrgUnit, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "output", label: "Stage output",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		},
	},
	{
		key: platformAssignmentTypeKey, name: "Assignment", icon: "user-check",
		mode: models.PlatformReferenceModeParent, prefix: "",
		// The matrix says "Sub of Execution Plan, OR of Directive directly"
		// and gives one pattern, EO-DIR-YYYY-NNN-A#, whose parent segment
		// count is the Directive's. That is not a conflict: the reference is
		// resolved against the nearest ancestor the pattern can render
		// against (services.platformRecordService.resolveParentReference), so an
		// assignment created under a PLAN (EO-DIR-2026-001-P1, five
		// segments) numbers from the Directive (EO-DIR-2026-001-A<n>), on the
		// Directive's counter, exactly as one created under it directly.
		// The pattern is seeded as the client wrote it.
		pattern: "EO-DIR-YYYY-NNN-A#",
		fields: []platformPilotFieldSpec{
			{matrixKey: "assigned_body", label: "Assigned body",
				kind: models.PlatformKindOrgUnit, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "assignment_owner", label: "Assignment owner",
				kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "scope", label: "Scope of work",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			// The link the eleventh type exists for: `Link (plan stage)`.
			{matrixKey: "from_stage", label: "From stage",
				kind: models.PlatformKindLink, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
				config: `{"target_type_key":"` + platformStageTypeKey + `"}`},
			{matrixKey: "start_date", label: "Start date",
				kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			// THE DIRECTIVE'S ROLL-UP READS THIS FIELD, on this type key:
			// children_platform_assignment_avg_completion_rate. Task A2 seeded that
			// formula against a type that did not yet exist, so every
			// Directive save logged a broken-configuration error; seeding
			// this ends it.
			{matrixKey: "completion_rate", label: "Completion rate",
				kind: models.PlatformKindPercent, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			// "Yes at closure" — the matrix's own fifth value, and the one
			// the engine spells required_at_state. The STATE IDS ARE EMPTY
			// until Task A5 creates the workflow: see platformAtClosureFields and
			// platformRequireAtClosureState.
			{matrixKey: "evidence", label: "Evidence documents",
				kind: models.PlatformKindMultiFile, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAtState},
			{matrixKey: "evidence_note", label: "Evidence description",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
			// Two rows in the matrix, two fields here. models.PlatformKindUserDate
			// is the one-field primitive (§7.3) and is used where the matrix
			// gives ONE row for a user and a date together — Task's
			// "Verified by and on". Assignment's matrix gives two rows with
			// two kinds, User and Date, and the row-count guard reads the
			// document as written.
			// ADDENDUM 4 (Task A5): a CLOSURE ARTEFACT, not a creation
			// field. The matrix marks it "Yes"; platformClosureArtefacts says why
			// this is required at the closing state instead, and
			// platformRequireAtClosureState names that state.
			{matrixKey: "verified_by", label: "Verified by",
				kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAtState},
			// ADDENDUM 4 (Task A5): a CLOSURE ARTEFACT, not a creation
			// field. The matrix marks it "Yes"; platformClosureArtefacts says why
			// this is required at the closing state instead, and
			// platformRequireAtClosureState names that state.
			{matrixKey: "verified_on", label: "Verification date",
				kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAtState},
		},
	},

	// ── EO-DRF ───────────────────────────────────────────────────────────
	{
		key: platformObjectionTypeKey, name: "Objection", icon: "alert-triangle",
		mode: models.PlatformReferenceModeParent, prefix: "",
		pattern: "DRF-YYYY-NNN-O#",
		fields: []platformPilotFieldSpec{
			{matrixKey: "clause_ref", label: "Point referenced",
				kind: models.PlatformKindText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "objection_reason", label: "Objection reason",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "proof", label: "Supporting document",
				kind: models.PlatformKindFile, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "raised_by", label: "Raised by",
				kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "outcome", label: "Outcome",
				kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways,
				config: `{"options":[` +
					`{"value":"accepted","label":"Accepted","label_ar":"Accepted"},` +
					`{"value":"dismissed","label":"Dismissed","label_ar":"Dismissed"}]}`},
			{matrixKey: "outcome_reason", label: "Outcome reason",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
		},
	},
	{
		key: platformDecisionTypeKey, name: "Decision Record", icon: "gavel",
		mode: models.PlatformReferenceModeOwn, prefix: "DEC", pattern: "DEC-YYYY-NNN",
		fields: []platformPilotFieldSpec{
			// `decision_number` and `source_study` are NOT here: both are
			// platform_records columns, and platformPilotFieldDefs now REFUSES a column
			// key written under `fields:` rather than dropping it. They are
			// the narrowings below. See platformEngineKeyDecisions.
			{matrixKey: "decision_text", label: "Decision text",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "issued_by", label: "Issued by",
				kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "effective_date", label: "Effective date",
				kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			// "Subject taxonomy" is a CLIENT VOCABULARY that no document in
			// this repository contains, and it is what the conflict check on
			// the next draft matches against (matrix:176). Inventing a list
			// of subjects would be inventing the client's taxonomy, and the
			// options of a seeded dropdown are what every future record is
			// filed under. The field therefore declares its option SOURCE —
			// one of the five spec §7.3 allows beside a static list — and the
			// category it names must be supplied before the first Decision
			// Record. Recorded in the report as a §9 sign-off obligation.
			{matrixKey: "keywords", label: "Subject keywords",
				kind: models.PlatformKindMultiSelect, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways,
				config: `{"option_source":"lookup_category","lookup_category_code":"platform_subject_taxonomy"}`},
			{matrixKey: "supersedes", label: "Supersedes",
				kind: models.PlatformKindLink, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
				config: `{"target_type_key":"` + platformDecisionTypeKey + `"}`},
			{matrixKey: "standing", label: "Standing",
				kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways,
				config: `{"options":[` +
					`{"value":"in_force","label":"In force","label_ar":"In force"},` +
					`{"value":"superseded","label":"Superseded","label_ar":"Superseded"},` +
					`{"value":"revoked","label":"Revoked","label_ar":"Revoked"}]}`},
		},
		narrowed: []platformInheritedNarrowing{
			{matrixKey: "decision_number", required: models.PlatformRequiredNever, label: "Decision number"},
			{matrixKey: "source_study", required: models.PlatformRequiredNever, label: "Source study"},
		},
	},

	// ── EO-COM ───────────────────────────────────────────────────────────
	{
		key: platformReferralTypeKey, name: "Referral", icon: "git-branch",
		mode: models.PlatformReferenceModeParent, prefix: "",
		pattern: "IN-YYYY-NNNN-R#",
		fields: []platformPilotFieldSpec{
			// `referred_body` is a field of its own and NOT the inherited
			// owning_body_id: the matrix gives Referral both — the inherited
			// "Owning body (the unit answerable for the record)" and its own
			// "Referred to (each referral carries a body)" — and the parsed
			// row counts would not balance if one were folded into the other.
			{matrixKey: "referred_body", label: "Referred to",
				kind: models.PlatformKindOrgUnit, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "referral_owner", label: "Named owner",
				kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "ask_type", label: "What is wanted",
				kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways,
				config: `{"options":[` +
					`{"value":"information","label":"Information","label_ar":"Information"},` +
					`{"value":"position","label":"Position","label_ar":"Position"},` +
					`{"value":"comment_on_study","label":"Comment on the study","label_ar":"Comment on the study"},` +
					`{"value":"deeper_study","label":"Deeper study","label_ar":"Deeper study"}]}`},
			{matrixKey: "instruction", label: "Instruction",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			// `deadline` is NOT here: it is the inherited due_date COLUMN,
			// narrowed below. See platformEngineKeyDecisions.
			{matrixKey: "response", label: "View submitted",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "response_files", label: "Response attachments",
				kind: models.PlatformKindMultiFile, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
			{matrixKey: "parent_referral", label: "Parent referral",
				kind: models.PlatformKindLink, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever,
				config: `{"target_type_key":"` + platformReferralTypeKey + `"}`},
			// THE §7.11 ROW-LEVEL VISIBILITY CONTROL, and it is live.
			// platformMatrixKey seeds it under the engine's spelling,
			// `visible_to`, which repository.applyPlatformRecordVisibility reads
			// on every list: a record with a visible_to value is shown only
			// to an admin, to its creator (the Office must see its own
			// referrals to consolidate them) and to callers whose bodies
			// include that body. Under the matrix's own spelling the field
			// would be a key the engine has never heard of and every
			// Referral would be visible to everyone.
			//
			// DERIVED, not auto, and that is the difference between a
			// control and a label. "The referred body only" is literally
			// `visible_to = referred_body`, which is a §7.5 own-scope
			// dependency — the one derivation in the pilot that needs no
			// other record — so the value is computed on every save from the
			// body the clerk already named, rather than left for a mechanism
			// that does not exist to write one day. Provenance `derived` also
			// makes services.ValidateRecordValues REFUSE a submitted
			// visible_to, so no clerk can widen or narrow the visibility of
			// their own referral.
			//
			// IT FAILS OPEN, and `referred_body` being `always` is what
			// holds it shut. applyPlatformRecordVisibility reads an ABSENT
			// visible_to as unrestricted, and platformApplyDerived never blocks a
			// save — a derived field that cannot resolve is logged and
			// dropped. services.platformEnvValue also DROPS a blank string from the
			// env, so a blank referred_body does not evaluate to "": it
			// raises ErrUnresolvedReference and the key goes absent. The
			// requiredness below is therefore load-bearing, not incidental,
			// and TestEoReferralVisibilityIsEnforcedByTheLiveClause asserts
			// it beside this field for exactly that reason.
			//
			// The exposure is FIRST SAVE ONLY: a non-empty but wrong value
			// fails closed (it matches no body, so only the creator and
			// admins see the record), and a later failed recompute cannot
			// re-open a restricted record, because platformApplyValues merges and
			// never deletes. It still cannot do worse than `auto`, which
			// leaves the key absent on every save rather than on one.
			// Whether the engine should REFUSE a save whose restriction key
			// did not derive is carried forward as an engine question.
			{matrixKey: "visibility", label: "Visible to",
				kind: models.PlatformKindOrgUnit, provenance: models.PlatformProvenanceDerived, required: models.PlatformRequiredNever,
				formula:     "referred_body",
				recomputeOn: `[{"scope":"own","field":"referred_body"}]`},
		},
		narrowed: []platformInheritedNarrowing{
			{matrixKey: "deadline", required: models.PlatformRequiredNever,
				provenance: models.PlatformProvenanceAuto, label: "Deadline"},
		},
	},
	{
		key: platformOutgoingTypeKey, name: "Outgoing Reply", icon: "send",
		mode: models.PlatformReferenceModeOwn, prefix: "OUT", pattern: "OUT-YYYY-NNNN",
		fields: []platformPilotFieldSpec{
			{matrixKey: "addressee", label: "Addressee",
				kind: models.PlatformKindExternalBody, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			// `out_ref` is NOT here: it is this type's own reference.
			{matrixKey: "reply_text", label: "Reply text",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "reply_files", label: "Reply attachments",
				kind: models.PlatformKindMultiFile, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
			{matrixKey: "approved_by", label: "Approved by",
				kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "delegation_note", label: "Delegation note",
				kind: models.PlatformKindText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
			{matrixKey: "sent_on", label: "Sent on",
				kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "channel", label: "Channel",
				kind: models.PlatformKindDropdown, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways,
				config: `{"options":[` +
					`{"value":"admin_communications_system","label":"Administrative communications system","label_ar":"Administrative communications system"},` +
					`{"value":"official_email","label":"Official email","label_ar":"Official email"},` +
					`{"value":"hand_delivery","label":"Hand delivery","label_ar":"Hand delivery"}]}`},
		},
		narrowed: []platformInheritedNarrowing{
			{matrixKey: "out_ref", required: models.PlatformRequiredNever, label: "Outgoing reference"},
		},
	},

	// ── Universal ────────────────────────────────────────────────────────
	{
		key: platformTaskTypeKey, name: "Task", icon: "check-square",
		mode: models.PlatformReferenceModeOwn, prefix: "TSK", pattern: "TSK-YYYY-NNNNN",
		fields: []platformPilotFieldSpec{
			{matrixKey: "task_text", label: "Task description",
				kind: models.PlatformKindLongText, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			// `parent_ticket`, `owner_department` and `due_date` are NOT
			// here: all three are platform_records columns. See
			// platformEngineKeyDecisions, which also says why only two of them
			// are narrowed.
			//
			// `origin_cff` is Auto and "taken from the parent", and it is NOT
			// a §7.5 derived field: an ancestor dependency names ONE record
			// type, and a Task hangs off any type in any subsystem, so there
			// is no single ancestor type to name. Provenance `auto` with no
			// formula is the honest statement — the engine will set it, and
			// nothing sets it yet.
			{matrixKey: "origin_cff", label: "Originating subsystem",
				kind: models.PlatformKindText, provenance: models.PlatformProvenanceAuto, required: models.PlatformRequiredNever},
			{matrixKey: "owner", label: "Named owner",
				kind: models.PlatformKindUser, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAlways},
			{matrixKey: "start_date", label: "Start date",
				kind: models.PlatformKindDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
			// "Rolls up to the parent's completion rate" — and NOTHING ROLLS
			// IT UP: the only roll-up in the pilot is the Directive's, over
			// platform_assignment. A Task's rate reaches no parent today. Reported.
			{matrixKey: "completion_rate", label: "Completion rate",
				kind: models.PlatformKindPercent, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredNever},
			{matrixKey: "evidence", label: "Evidence",
				kind: models.PlatformKindMultiFile, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAtState},
			// ONE row in the matrix — "Verified by and on", kind "User +
			// Date" — so one field of models.PlatformKindUserDate, the §7.3
			// primitive, keyed on the first of the two keys the cell names,
			// exactly as the base type's created_by_id is.
			// ADDENDUM 4 (Task A5): a CLOSURE ARTEFACT, not a creation
			// field. The matrix marks it "Yes"; platformClosureArtefacts says why
			// this is required at the closing state instead, and
			// platformRequireAtClosureState names that state.
			{matrixKey: "verified_by", label: "Verified by and on",
				kind: models.PlatformKindUserDate, provenance: models.PlatformProvenanceUser, required: models.PlatformRequiredAtState},
		},
		narrowed: []platformInheritedNarrowing{
			{matrixKey: "due_date", required: models.PlatformRequiredAlways},
		},
	},
}

// platformAtClosureField names one field the client's matrix marks "Yes at closure"
// — its own fifth Required value, "enforced as a workflow requirement on the
// terminal transition, not as form validation", which the engine spells
// required_mode `at_state`.
type platformAtClosureField struct {
	TypeKey  string
	FieldKey string
}

// platformAtClosureFields is the pilot's whole set: both are evidence, and both
// carry the matrix's own words, "the proof tied to each output" and "always
// blocks its parent from closing until evidence is attached".
var platformAtClosureFields = []platformAtClosureField{
	{platformAssignmentTypeKey, "evidence"},
	{platformTaskTypeKey, "evidence"},
}

// platformRequireAtClosureState points the CLOSURE ARTEFACTS of one type at the
// workflow state that closes it, after which services.ValidateRecordValues
// requires them of any transition INTO that state. The set is
// platformClosureArtefactFieldKeys: the matrix's own "Yes at closure" cells
// (platformAtClosureFields) plus the "Yes" rows Task A5 resolved as closure
// artefacts (platformClosureArtefacts).
//
// ITS PRODUCTION CALLER IS TASK A5's platformSeedOnePilotWorkflow, which calls it
// once per type that declares a closureState, with the id of the state the
// terminal transition enters. The paragraph below is the position it was
// shipped in and is kept because it says what the empty state list MEANT.
// required_at_state_ids names workflow STATES; the workflows are Task A5's and
// no state exists to point at while this seed runs. UNTIL A5 CALLS IT THE TWO
// FIELDS ARE REQUIRED BY NOBODY: ValidateRecordValues reads an empty
// required_at_state_ids as "required at no state", so `at_state` with no ids
// is a rule that can never fire. That is the weaker of the two available
// wrongs — the other is `always`, which would demand the closing evidence at
// CREATION and, per models.ValidateTypeEdit, could then never be relaxed once
// records existed.
//
// It fails closed on both halves: a nil state, and a row count other than the
// number of fields named for that type (a renamed or missing field would
// otherwise require nothing and report success).
func platformRequireAtClosureState(tx *gorm.DB, typeKey string, stateID uuid.UUID) error {
	if stateID == uuid.Nil {
		return fmt.Errorf("require the at-closure fields of %q: no state given; a nil state would require nothing", typeKey)
	}
	keys := platformClosureArtefactFieldKeys(typeKey)
	if len(keys) == 0 {
		return fmt.Errorf("record type %q has no closure artefacts: neither a \"Yes at closure\" cell in the client's matrix (platformAtClosureFields) nor a \"Yes\" row this task resolved as one (platformClosureArtefacts)", typeKey)
	}
	var ty models.PlatformRecordType
	if err := tx.Where("key = ?", typeKey).Limit(1).Find(&ty).Error; err != nil {
		return fmt.Errorf("read record type %q: %w", typeKey, err)
	}
	if ty.ID == uuid.Nil {
		return fmt.Errorf("record type %q is not seeded, so its at-closure fields cannot be required", typeKey)
	}
	ids, err := json.Marshal([]uuid.UUID{stateID})
	if err != nil {
		return fmt.Errorf("encode the closing state of %q: %w", typeKey, err)
	}
	res := tx.Model(&models.PlatformFieldDef{}).
		Where("record_type_id = ? AND key IN ?", ty.ID, keys).
		Update("required_at_state_ids", datatypes.JSON(ids))
	if res.Error != nil {
		return fmt.Errorf("require the at-closure fields of %q: %w", typeKey, res.Error)
	}
	if res.RowsAffected != int64(len(keys)) {
		return fmt.Errorf("required %d of %d at-closure fields on %q (%v); a partial result leaves the rest enforced by nobody",
			res.RowsAffected, len(keys), typeKey, keys)
	}
	return nil
}

// platformChildConditionalDecisions is Task A3's: the five inherited Conditional
// cells on each of the eight sub types, and the five Conditional cells of
// their own tables.
//
// READ THE OWN-TABLE FIVE FIRST, because all five are `never` and that is a
// claim worth testing. Each names a condition the rule grammar cannot reach,
// and the reason is the same shape every time: the condition is a fact about
// the record's NEIGHBOURS (is there an earlier plan? is my parent a plan or a
// directive? is this referral a sub-referral?) and services.ValidateRecordValues
// evaluates a required_rule against the record's OWN values alone. The
// alternative — a plausible rule over an unrelated field — would compile,
// never fire, and look configured, which is the defect this registry exists to
// make impossible to ship silently.
func platformChildConditionalDecisions() []platformConditionalDecision {
	// ── the inherited five, per type ─────────────────────────────────────
	out := []platformConditionalDecision{
		// `parent_ticket`. The condition is TRUE for all eight — they are all
		// sub types — and that is exactly why the mode is not `always`: the
		// key is the parent_record_id COLUMN, whose base definition is
		// provenance `auto`, and ValidateRecordValues exempts auto fields
		// from requiredness entirely (it rejects a submitted value and
		// `continue`s before the required check). `always` here would be
		// configuration that reads as enforcement and can refuse nothing.
		// What enforces it instead differs by numbering mode, so the two
		// groups carry different reasons.
		{platformExecutionPlanTypeKey, "parent_ticket",
			"Mandatory on every sub and sub-sub type.",
			models.PlatformRequiredNever,
			"True for this type, and not enforceable through requiredness: parent_record_id is provenance `auto` and ValidateRecordValues exempts auto fields. IT IS ENFORCED ANYWAY, and loudly: this type is parent-derived, so services.RenderReference refuses to number a record with no parent reference and the create fails outright. A parentless Execution Plan cannot exist."},
		{platformStageTypeKey, "parent_ticket",
			"Mandatory on every sub and sub-sub type.",
			models.PlatformRequiredNever,
			"Parent-derived; see platform_execution_plan.parent_ticket. Its parent is an Execution Plan, three levels below the Directive."},
		{platformAssignmentTypeKey, "parent_ticket",
			"Mandatory on every sub and sub-sub type.",
			models.PlatformRequiredNever,
			"Parent-derived; see platform_execution_plan.parent_ticket."},
		{platformObjectionTypeKey, "parent_ticket",
			"Mandatory on every sub and sub-sub type.",
			models.PlatformRequiredNever,
			"Parent-derived; see platform_execution_plan.parent_ticket."},
		{platformReferralTypeKey, "parent_ticket",
			"Mandatory on every sub and sub-sub type.",
			models.PlatformRequiredNever,
			"Parent-derived; see platform_execution_plan.parent_ticket."},
		{platformDecisionTypeKey, "parent_ticket",
			"Mandatory on every sub and sub-sub type.",
			models.PlatformRequiredNever,
			"True for this type and ENFORCED BY NOTHING, unlike the parent-derived sub types: a Decision Record takes its own DEC sequence, so RenderReference never asks for a parent reference and a parentless record numbers cleanly. The matrix's own `source_study` row (Auto, \"The parent draft study\") is the same statement from the other side, and it is the narrowing of parent_record_id. Closing this needs a CREATE-PATH RULE — a type that declares a parent link must be created with one. Requiredness on an auto field cannot do it, and NEITHER CAN A LINK TYPE: Cardinality is an upper bound (\"at most one\"), and services.ValidateLink is only reached when a parent was supplied, because applyLinkRules returns early on a nil parent. See platform_task.parent_ticket in platformEngineKeyDecisions, which says the same."},
		{platformOutgoingTypeKey, "parent_ticket",
			"Mandatory on every sub and sub-sub type.",
			models.PlatformRequiredNever,
			"Own sequence (OUT); see platform_decision_record.parent_ticket — nothing refuses a parentless record of this type today."},
		{platformTaskTypeKey, "parent_ticket",
			"Mandatory on every sub and sub-sub type.",
			models.PlatformRequiredNever,
			"Own sequence (TSK) and the matrix marks the type's OWN `parent_ticket` row Required Yes, not Conditional — the universal type \"hangs off anything\". Both statements reach the same column and the same answer; see platformEngineKeyDecisions, which carries the full reasoning and the enforcement gap."},

		// `due_date`: "required on any type the clock watches". Per type,
		// which clock — if any — watches it.
		{platformExecutionPlanTypeKey, "due_date",
			"Required on any type the clock watches.",
			models.PlatformRequiredNever,
			"A plan's dates are `plan_start` and `plan_end`, both Required Yes on this type, and the matrix adds that the end \"must not run past the directive's due date\" — the directive's, not its own. No escalation, delay or reminder in the matrix watches a plan. Requiring due_date would demand a third date at creation that no CFF step asks for."},
		{platformStageTypeKey, "due_date",
			"Required on any type the clock watches.",
			models.PlatformRequiredNever,
			"The stage type has no matrix section at all and no clock: a stage carries a DURATION (`weeks`), which the plan sums, not a date of its own."},
		{platformAssignmentTypeKey, "due_date",
			"Required on any type the clock watches.",
			models.PlatformRequiredNever,
			"The matrix gives Assignment a `start_date` and no end date; the clock that escalates at +3, +7 and +14 days is the DIRECTIVE's, whose due_date Task A2 seeded `always` for that reason. Requiring one here would invent a per-assignment deadline the client's document does not describe, and ValidateTypeEdit would then refuse to remove it once records existed."},
		{platformObjectionTypeKey, "due_date",
			"Required on any type the clock watches.",
			models.PlatformRequiredNever,
			"An objection blocks the raising step rather than a date: it \"must be resolved or dismissed before the parent can go to H.E.\". The matrix gives it no date field of any kind."},
		{platformDecisionTypeKey, "due_date",
			"Required on any type the clock watches.",
			models.PlatformRequiredNever,
			"A decision is the OUTCOME of the study's clock, not subject to one; its dates are `effective_date` and the parent study's."},
		{platformReferralTypeKey, "due_date",
			"Required on any type the clock watches.",
			models.PlatformRequiredNever,
			"The clock DOES watch a referral — and this field IS that clock, under the matrix's own name for it, `deadline`. It is `never` rather than `always` because the matrix marks it Derived and \"not typed\": requiring it of the clerk is precisely what the client's document refuses. The narrowing sets provenance `auto` so a clerk cannot supply one, and services.DeriveDeadlineFromParent writes the column. See platformEngineKeyDecisions, including what Task A4 must seed for that to happen at all."},
		{platformOutgoingTypeKey, "due_date",
			"Required on any type the clock watches.",
			models.PlatformRequiredNever,
			"The reply's date is `sent_on`, Required Yes, and it is measured against the PARENT letter's deadline (\"two days inside the Ministry's deadline\"). A due date of its own would be a second deadline beside the one the letter already carries."},
		{platformTaskTypeKey, "due_date",
			"Required on any type the clock watches.",
			models.PlatformRequiredAlways,
			"The clock watches a Task explicitly: the matrix's own table marks `due_date` Required Yes and calls it \"the clock that drives reminders and escalation\". The inherited condition therefore holds unconditionally for this type, and the narrowing says so."},

		// ── the sub types' own Conditional cells, all five `never` ───────
		{platformExecutionPlanTypeKey, "supersedes",
			"A replanned directive keeps the earlier version. Options: an earlier plan on the same directive.",
			models.PlatformRequiredNever,
			"Not expressible: the condition is \"this plan replaces an earlier one on the same directive\", which is a fact about the record's SIBLINGS. A required_rule is evaluated against this record's own values (services.ValidateRecordValues passes platformFlattenStored(rec) plus the submission), and there is no sibling scope in the grammar — recompute_on's `child` and `ancestor` scopes belong to derived fields and run at save time, not inside a rule. Nothing on the plan itself says \"this is a replan\". What it would take: a Yes/No `is_replan` the client's matrix does not have, or enforcement on the transition that opens a second plan."},
		{platformAssignmentTypeKey, "from_stage",
			"3.3 — tasks are drawn from the approved plan. Options: stages on the approved plan.",
			models.PlatformRequiredNever,
			"Not expressible: the matrix says an Assignment is \"sub of Execution Plan, OR of Directive directly\", so the condition is \"my parent is a plan\" — a fact about the PARENT'S TYPE. The rule environment carries parent_record_id (an id, from the column) and nothing else about the parent; platformformula is a pure evaluator with no lookup, so there is no expression that means \"my parent is of type platform_execution_plan\". The Directive's `plan_required` would answer it, but it is a field of the grandparent, not of this record. What it would take: the parent's type key in the rule environment, or a per-transition requirement on the step that creates an assignment under a plan."},
		{platformDecisionTypeKey, "supersedes",
			"6.3 — keeps the base consistent.",
			models.PlatformRequiredNever,
			"Not expressible, and NOT for want of a candidate field: `standing` (In force | Superseded | Revoked) is the tempting one and it is the wrong way round — it records that THIS decision has been superseded by a later one, not that it supersedes an earlier one. A rule over it would fire on exactly the records that should not carry a link and stay silent on the ones that should. The real condition is a fact about another record in the decisions base."},
		{platformReferralTypeKey, "parent_referral",
			"5.3 — a sub-referral stays visible in the parent letter's tree.",
			models.PlatformRequiredNever,
			"Not expressible: the condition is \"this referral is a SUB-referral\", and both kinds have a parent — a top-level referral's parent is the letter, a sub-referral's is another referral. The rule environment has parent_record_id for both and no way to tell their types apart, which is the same limit as platform_assignment.from_stage. The referral tree itself is a §7.9 capability (`referral_tree`) and the structure lives in platform_record_links, not in a value on the record."},
		{platformOutgoingTypeKey, "delegation_note",
			"6.2 — recorded when H.E. delegates the signature.",
			models.PlatformRequiredNever,
			"Not expressible: the condition is \"the approver was a delegate rather than H.E. himself\", and the matrix gives this type no field that says which. `approved_by` is a User whose Options cell reads \"H.E. or his delegate\"; a rule comparing it to H.E.'s identity would have to hard-code a person's user id into seeded configuration, which is both invented client policy and a value that changes with the post-holder. What it would take: a Yes/No `signed_by_delegate`, or the delegation recorded by the transition that approves the reply."},
	}

	// `assigned_user`, `change_reason` and `delay_reason` carry the same
	// answer on every pilot type, for reasons that are properties of the
	// ENGINE rather than of any type. They are generated so that adding a
	// type cannot leave one of them behind; the text is Task A2's, which the
	// three root types already carry.
	for _, key := range platformPilotChildTypeKeys() {
		out = append(out,
			platformConditionalDecision{key, "assigned_user",
				"Set by the transition's assignment rules (auto_detect_department, auto_match_user).",
				models.PlatformRequiredNever,
				"A workflow statement, not a form condition: the value is written by a transition's assignment rules, which belong to the workflow Task A5 binds. There is no expression over the record's own values that means \"a transition has run\", and making it required at creation would refuse the very first save, before any transition exists to assign anyone."},
			platformConditionalDecision{key, "change_reason",
				"Material changes are logged — moving a date, changing an owner, altering scope.",
				models.PlatformRequiredNever,
				"Not expressible: the engine cannot tell a material change from any other. The rule grammar evaluates the record's values, not the DIFFERENCE between a submission and what is stored, so there is no expression that means \"the due date moved\". Enforcing it needs either a diff-aware condition in the save pipeline or a per-transition requirement; neither exists today."},
			platformConditionalDecision{key, "delay_reason",
				"Mandatory once the due date passes.",
				models.PlatformRequiredNever,
				"Needs a CLOCK, and platformformula deliberately has none: it is a pure evaluator with no now()/today() primitive, so \"the due date has passed\" cannot be written as a required_rule. A formula that compiled, never fired and looked configured is this programme's signature defect, so it is not written. See platform_directive.delay_reason for what it would take."},
		)
	}
	return out
}

// platformPilotChildTypeKeys is the eight sub types' keys, read from the specs so
// that a type added to platformPilotChildTypes cannot be missed by the registry
// above.
func platformPilotChildTypeKeys() []string {
	out := make([]string, 0, len(platformPilotChildTypes))
	for _, spec := range platformPilotChildTypes {
		out = append(out, spec.key)
	}
	return out
}

// ── Task A4: the link types and the rules the matrix states in prose ────────

// The keys of the pilot's link types: ONE PER SUB TYPE, because a link type
// carries the rules that apply to a child OF THAT TYPE and the client's matrix
// states a different rule for each — an Execution Plan blocks its directive
// from closing, an Objection blocks one named step, a Referral's deadline is
// counted back from its letter's, a Decision Record closes its parent outright.
//
// LIKE A RECORD TYPE KEY THESE ARE PERMANENT IDENTIFIERS, and for a sharper
// reason: models.PlatformRecordLink stores the link type KEY itself rather than an
// id, and models.PlatformRecordCreateRequest.ParentLinkTypeKey names it. A renamed
// key orphans every link already written (services.BlockingChildren looks the
// type up by key and silently ignores a link whose type it cannot find, so a
// rename turns every existing blocking child into a non-blocking one) and
// breaks every client that creates a record under a parent.
const (
	platformExecutionPlanLinkKey = "platform_execution_plan_parent"
	platformStageLinkKey         = "platform_execution_plan_stage_parent"
	platformAssignmentLinkKey    = "platform_assignment_parent"
	platformObjectionLinkKey     = "platform_objection_parent"
	platformDecisionLinkKey      = "platform_decision_record_parent"
	platformReferralLinkKey      = "platform_referral_parent"
	platformOutgoingLinkKey      = "platform_outgoing_reply_parent"
	platformTaskLinkKey          = "platform_task_parent"
)

// platformAnyTargetType is the sentinel a link type's endpoint list carries to mean
// "a record of any type" — the matrix's "Hangs off anything, including across
// subsystems" for the universal Task (matrix:520).
//
// IT IS NOT AN EMPTY LIST, and the difference is the whole of this task's
// signature risk. services.platformTypeAllowed returns FALSE for an empty list and
// the column's DB default is '[]'::jsonb, so a Task link type seeded without
// targets would permit NOTHING while reading as the polymorphic rule the
// client asked for: every attempt to hang a Task off anything refused at
// validation, in configuration that looks right.
//
// THE CONSTANT IT MIRRORS IS UNEXPORTED (services.platformAnyType,
// internal/services/platform_links.go) and package services imports package
// database, so this package cannot import it back and the literal has to be
// repeated. TestEoAnyTargetSentinelMatchesTheEngineConstant reads the other
// side's source and compares, because nothing else ties the two together.
//
// services.platformTypeAllowed accepts it as a bare JSON string or inside the array;
// the seed uses the ARRAY spelling for every link type, so one decoder reads
// them all.
const platformAnyTargetType = "any"

// platformDraftRaiseToHETransitionCode is the workflow transition an open Objection
// blocks: EO-DRF's raise-to-H.E. step. The matrix says an Objection "must be
// resolved or dismissed before the parent can go to H.E. Blocks the raising
// step, not closure" (matrix:154).
//
// TASK A5 MUST SEED THE DRAFT DECISION STUDY'S WORKFLOW WITH A TRANSITION
// WHOSE Code IS THIS CONSTANT. It is the same arrangement A2 used for
// platformAssignmentTypeKey, and for the same reason: the configuration that NAMES a
// thing is seeded before the thing exists, so the name has to be one both
// tasks read rather than one each task spells.
//
// WHAT IT IS COMPARED AGAINST, exactly: services.checkBlockingChildren passes
// `transition.Code` — models.WorkflowTransition.Code, not its name, not a
// state code — to services.BlockingChildren, which compares it with
// BlocksParentTransitionKey by string equality. A transition seeded under any
// other code leaves this rule matching nothing: an objection would be raised,
// recorded, and silently ignored by the step it exists to hold up. Nothing
// reports that, because an unknown transition key is not an error anywhere —
// it is simply a comparison that never comes out true.
//
// UNTIL A5 RUNS, THE RULE CANNOT FIRE AT ALL: there is no workflow bound to
// platform_draft_decision_study, so no transition can be executed on one. That is an
// ordering fact, not an unarmed mechanism — the rule is complete on this side.
const platformDraftRaiseToHETransitionCode = "raise_to_he"

// platformReferralDeadlineOffsetDays is how many days before the LETTER'S OWN
// deadline a Referral is due. services.DeriveDeadlineFromParent computes
// parent.DueDate minus this many calendar days and writes the child's
// rec.DueDate.
//
// THE CLIENT'S DOCUMENT GIVES NO NUMBER. It says only "Counted back from the
// sender's deadline" (matrix:300) and "Deadlines are derived, not invented".
// Three days is read from the one quantity the matrix does give: the reply
// goes out "two days inside the Ministry's deadline" (matrix:318), and the
// Office cannot send a consolidated answer it has not yet consolidated — so
// the bodies' answers are due a day before the reply is prepared. It is a
// reading, not a client instruction, and it is in the report as a §9 sign-off
// item.
//
// It is also the one value here that is SAFE TO CORRECT LATER: a link type is
// not a record type, so models.ValidateTypeEdit does not guard it, and the
// offset is read at create time only — changing it moves no deadline already
// derived. A zero offset is refused by platformLinkTypeRow, because "counted back"
// with nothing counted back is the letter's own date copied onto every branch.
const platformReferralDeadlineOffsetDays = 3

// platformLinkTypeSpec is one link type of the pilot, written in record-type KEYS.
// platformLinkTypeRow resolves them to ids and refuses a spec that would seed a rule
// nothing can apply.
//
// DIRECTION. The save pipeline writes the link FROM the child TO the parent
// (services.platformRecordService.applyLinkRules), so the CHILD's type is the source
// and the parent's the target. Seeding them the other way round would make
// every create fail validation with "does not allow a source record of type …".
type platformLinkTypeSpec struct {
	key   string
	label string // English only; platformUntranslatedLinkLabel puts it in both labels
	// childTypeKey is the sub type whose records carry this link.
	childTypeKey string
	// parentTypeKeys are the types a record of childTypeKey may hang off, or
	// the single entry platformAnyTargetType for the universal Task.
	parentTypeKeys []string
	// cardinality is models.PlatformCardinalityOne or ...Many, counted PER SOURCE
	// RECORD: "one" means a child may carry at most one outgoing link of this
	// type. It is an UPPER bound and says nothing about a minimum — it cannot
	// express "a record of this type must have a parent" (see the parentless
	// child item, which this task deliberately leaves open).
	cardinality string
	// blocksClosure is the matrix's "Blocks the parent from closing".
	blocksClosure bool
	// blocksTransitionCode is the matrix's "Blocks the raising step, not
	// closure": the Code of the one transition an open child holds up.
	blocksTransitionCode string
	// deriveDeadline and deadlineOffsetDays are the matrix's "Deadline
	// derived from the parent, not typed … counted back from the sender's
	// deadline".
	deriveDeadline     bool
	deadlineOffsetDays int
}

// platformPilotLinkTypes is the pilot's eight link types, in the matrix's order.
//
// WHAT IS NOT HERE, DELIBERATELY:
//
//	cascade_sensitivity. Spec §7.6 offers it ("a confidential parent's
//	children inherit its label") and Plan 1's smoke link type sets it, but no
//	paragraph of the client's matrix asks for it on any pilot type, and the
//	engine's cascade is NOT monotonic: applyLinkRules assigns
//	rec.Sensitivity = parent.Sensitivity outright, so a Confidential child
//	created under an Internal parent is silently DOWNGRADED. Turning it on
//	would be inventing client policy in the direction that loses
//	classification. It is in the report as a question for the client, with
//	that engine behaviour named. See platformLinkRuleDecisions.
//
//	a link type for the three ROOT types. They have no parent.
var platformPilotLinkTypes = []platformLinkTypeSpec{
	// ── EO-DIR ───────────────────────────────────────────────────────────
	{
		key: platformExecutionPlanLinkKey, label: "Parent directive",
		childTypeKey: platformExecutionPlanTypeKey, parentTypeKeys: []string{platformDirectiveTypeKey},
		cardinality: models.PlatformCardinalityOne,
		// "Blocks the parent from closing." (matrix:88)
		blocksClosure: true,
	},
	{
		key: platformStageLinkKey, label: "Parent execution plan",
		childTypeKey: platformStageTypeKey, parentTypeKeys: []string{platformExecutionPlanTypeKey},
		cardinality: models.PlatformCardinalityOne,
		// NO RULE: the eleventh type has no paragraph in the client's
		// document, so there is no statement to implement. See
		// platformLinkRuleDecisions.
	},
	{
		key: platformAssignmentLinkKey, label: "Parent directive or execution plan",
		childTypeKey: platformAssignmentTypeKey,
		// "Sub of Execution Plan, or of Directive directly." (matrix:105)
		// Both, in that order. There is no tension: an Assignment numbered
		// EO-DIR-YYYY-NNN-A# resolves its reference against the nearest
		// ancestor the pattern can render against, so under a plan it numbers
		// from the Directive (services.resolveParentReference). The link rules
		// run BEFORE the number is drawn. The link type states what the
		// client's document states.
		parentTypeKeys: []string{platformDirectiveTypeKey, platformExecutionPlanTypeKey},
		cardinality:    models.PlatformCardinalityOne,
		blocksClosure:  true,
	},

	// ── EO-DRF ───────────────────────────────────────────────────────────
	{
		key: platformObjectionLinkKey, label: "Parent draft decision study",
		childTypeKey: platformObjectionTypeKey, parentTypeKeys: []string{platformDraftStudyTypeKey},
		cardinality: models.PlatformCardinalityOne,
		// "Blocks the raising step, not closure." (matrix:154) The two rules
		// are distinct in services.BlockingChildren, which asks one question
		// or the other and never both.
		blocksTransitionCode: platformDraftRaiseToHETransitionCode,
	},
	{
		key: platformDecisionLinkKey, label: "Parent draft decision study",
		childTypeKey: platformDecisionTypeKey, parentTypeKeys: []string{platformDraftStudyTypeKey},
		cardinality: models.PlatformCardinalityOne,
		// "Closes the parent" (matrix:165) — the opposite of blocking it, and
		// not a link-type rule at all: no field of models.PlatformLinkType closes
		// anything. It is a workflow statement, and Task A5's. See
		// platformLinkRuleDecisions.
	},

	// ── EO-COM ───────────────────────────────────────────────────────────
	{
		key: platformReferralLinkKey, label: "Parent letter",
		childTypeKey: platformReferralTypeKey,
		// THE LETTER, AND ONLY THE LETTER — including for a SUB-REFERRAL.
		//
		// The matrix's sub-referral (`parent_referral`, "a sub-referral stays
		// visible in the parent letter's tree", matrix:304) is a LINK FIELD
		// on the referral, not a different record parent: the type's
		// paragraph says "Sub of Incoming Correspondence" and nothing else,
		// and the client's own sentence puts a sub-referral in THE PARENT
		// LETTER'S tree rather than under the referral it branched from.
		//
		// The client's own reference pattern points the same way:
		// services.RenderReference reads IN-YYYY-NNNN-R# as "a three-segment
		// parent reference plus one segment". A referral created under
		// another referral would have its number resolved against the
		// LETTER (the nearest ancestor of the right shape), so numbering does
		// not stop it; what refuses it is THIS link type, whose only target
		// is the letter. Create applies the link rules BEFORE drawing a
		// number, so the refusal burns no number from the letter's branch
		// counter. Permitting a Referral target here would therefore add a
		// permission that numbering would accept but the matrix never
		// described: a sub-referral is a link field, not a record parent.
		//
		// The consequence for the deadline is the matrix's own wording:
		// every referral, however deep the branch, counts back from THE
		// SENDER'S deadline (matrix:300), not from a sibling referral's.
		parentTypeKeys: []string{platformIncomingTypeKey},
		cardinality:    models.PlatformCardinalityOne,
		// "Blocks the parent from closing." (matrix:295)
		blocksClosure: true,
		// "Deadline derived from the parent, not typed … Counted back from
		// the sender's deadline." (matrix:295, matrix:300) THIS IS THE ONLY
		// THING THAT GIVES A REFERRAL A DEADLINE: A3 seeded the field `auto`
		// so no clerk may type one, and services.DeriveDeadlineFromParent
		// writes nothing unless this flag is set.
		deriveDeadline:     true,
		deadlineOffsetDays: platformReferralDeadlineOffsetDays,
	},
	{
		key: platformOutgoingLinkKey, label: "Parent letter",
		childTypeKey: platformOutgoingTypeKey, parentTypeKeys: []string{platformIncomingTypeKey},
		cardinality: models.PlatformCardinalityOne,
		// "Closes the parent." (matrix:311) See platform_decision_record above.
	},

	// ── Universal ────────────────────────────────────────────────────────
	{
		key: platformTaskLinkKey, label: "Parent record",
		childTypeKey: platformTaskTypeKey,
		// "Hangs off anything, including across subsystems." (matrix:520)
		// The sentinel, NOT an empty list: see platformAnyTargetType.
		parentTypeKeys: []string{platformAnyTargetType},
		// One parent per task, which is what the universal type's own
		// `parent_ticket` row means by "Link (any type)". The polymorphism is
		// in the TARGET list, not in the count.
		cardinality: models.PlatformCardinalityOne,
		// "Always blocks its parent from closing." (matrix:520)
		blocksClosure: true,
	},
}

// platformUntranslatedLinkLabel puts ONE English string in both of a link type's
// labels, the way platformUntranslatedLabel does for a field.
//
// IT CANNOT MARK THE ROW, and that is a gap rather than a decision:
// platform_link_types has no ar_untranslated column, so platformUntranslatedFields — the
// §9 sign-off query — cannot see these eight labels. Adding the column is a
// migration this task does not own; the report carries the obligation, and
// TestEoLinkLabelsAwaitArabicSignOff is what keeps invented Arabic out in the
// meantime.
func platformUntranslatedLinkLabel(lt models.PlatformLinkType, english string) models.PlatformLinkType {
	lt.Label = english
	lt.LabelAr = english
	return lt
}

// platformLinkTypeRow turns one spec into the row to write, resolving record type
// keys to ids. It is pure, so its refusals are testable without a database.
//
// EVERY GUARD HERE EXISTS BECAUSE THE FAILURE IT CATCHES IS SILENT. A link
// type with no endpoints permits nothing and says so only at the first create;
// a free-form cardinality is read as "not one" and so as unbounded; an offset
// with no derivation flag is a number services.DeriveDeadlineFromParent
// returns before ever reading; both block rules at once is a claim the
// client's document makes for no type. None of them is an error to the engine
// — each is configuration that looks complete and governs nothing.
func platformLinkTypeRow(spec platformLinkTypeSpec, ids map[string]uuid.UUID) (models.PlatformLinkType, error) {
	var lt models.PlatformLinkType
	if strings.TrimSpace(spec.key) == "" {
		return lt, fmt.Errorf("a link type with no key cannot be named by a create request or found by services.BlockingChildren")
	}
	if strings.TrimSpace(spec.label) == "" {
		return lt, fmt.Errorf("link type %q has no label; it would render as a blank row in the designer and on the record", spec.key)
	}
	switch spec.cardinality {
	case models.PlatformCardinalityOne, models.PlatformCardinalityMany:
	default:
		return lt, fmt.Errorf("link type %q has cardinality %q; it must be %q or %q, because the spec enumerates no values and services.ValidateLink reads anything else as unbounded",
			spec.key, spec.cardinality, models.PlatformCardinalityOne, models.PlatformCardinalityMany)
	}
	if spec.childTypeKey == platformAnyTargetType {
		return lt, fmt.Errorf("link type %q declares a polymorphic source; no row of the client's matrix asks for one, and %q as a source would let a record of ANY type carry this link type's rules",
			spec.key, platformAnyTargetType)
	}
	childID, ok := ids[spec.childTypeKey]
	if !ok || childID == uuid.Nil {
		return lt, fmt.Errorf("link type %q names the child record type %q, which the pilot does not seed", spec.key, spec.childTypeKey)
	}
	if len(spec.parentTypeKeys) == 0 {
		return lt, fmt.Errorf("link type %q names no parent record type, so it permits nothing: services.platformTypeAllowed refuses every target for an empty list, and the column's default is '[]'", spec.key)
	}
	targets := make([]string, 0, len(spec.parentTypeKeys))
	for _, key := range spec.parentTypeKeys {
		if key == platformAnyTargetType {
			if len(spec.parentTypeKeys) != 1 {
				return lt, fmt.Errorf("link type %q lists %q beside named parent types; %q already permits every type and the list would be two statements of different sizes",
					spec.key, platformAnyTargetType, platformAnyTargetType)
			}
			targets = append(targets, platformAnyTargetType)
			continue
		}
		id, ok := ids[key]
		if !ok || id == uuid.Nil {
			return lt, fmt.Errorf("link type %q names the parent record type %q, which the pilot does not seed", spec.key, key)
		}
		targets = append(targets, id.String())
	}
	if spec.blocksClosure && spec.blocksTransitionCode != "" {
		return lt, fmt.Errorf("link type %q blocks closure AND names the blocked transition %q; the client's matrix states one or the other for every type, and services.BlockingChildren asks one question or the other",
			spec.key, spec.blocksTransitionCode)
	}
	if spec.deriveDeadline != (spec.deadlineOffsetDays != 0) {
		return lt, fmt.Errorf("link type %q: derive_deadline_from_parent is %v with an offset of %d days; a derivation with no offset copies the parent's own deadline onto the child and an offset without the flag is a number services.DeriveDeadlineFromParent never reads",
			spec.key, spec.deriveDeadline, spec.deadlineOffsetDays)
	}
	// A NEGATIVE offset is the one shape the equality above lets through, and
	// it inverts the rule rather than breaking it: DeriveDeadlineFromParent
	// computes parent.DueDate.AddDate(0, 0, -offset), so -3 moves the CHILD'S
	// deadline three days LATER than its parent's. A child due after the
	// deadline it was counted back from is not a derived deadline at all — the
	// SLA clock arms on it, the parent goes overdue first, and the
	// configuration reads as if the child were being given time. The matrix
	// says "counted back", so the guard is "counted back by at least a day".
	if spec.deriveDeadline && spec.deadlineOffsetDays <= 0 {
		return lt, fmt.Errorf("link type %q derives a deadline with an offset of %d days; services.DeriveDeadlineFromParent subtracts it, so a non-positive offset makes the child due no earlier than its parent — the opposite of a deadline counted back",
			spec.key, spec.deadlineOffsetDays)
	}

	source, err := json.Marshal([]string{childID.String()})
	if err != nil {
		return lt, fmt.Errorf("encode the source types of link type %q: %w", spec.key, err)
	}
	target, err := json.Marshal(targets)
	if err != nil {
		return lt, fmt.Errorf("encode the target types of link type %q: %w", spec.key, err)
	}
	lt = models.PlatformLinkType{
		ID:                        uuid.New(),
		Key:                       spec.key,
		SourceTypeIDs:             datatypes.JSON(source),
		TargetTypeIDs:             datatypes.JSON(target),
		Cardinality:               spec.cardinality,
		DeriveDeadlineFromParent:  spec.deriveDeadline,
		DeadlineOffsetDays:        spec.deadlineOffsetDays,
		BlocksParentClosure:       spec.blocksClosure,
		BlocksParentTransitionKey: spec.blocksTransitionCode,
		// CascadeSensitivity is left false on every pilot link type; see
		// platformPilotLinkTypes and platformLinkRuleDecisions.
	}
	return platformUntranslatedLinkLabel(lt, spec.label), nil
}

// platformSeedLinkTypes is the pilot seed's "seed_link_types" step.
//
// A STEP OF ITS OWN, like A3's: the applied rows for seed_root_types and
// seed_child_types already exist on every database that has booted Task A2 or
// A3, so work folded into either would never run there (see platformPilotStep).
//
// It fails closed on a missing record type rather than skipping the link type:
// a sub type with no link type cannot be created with a parent at all
// (platformRecordService.Create refuses a parent given with no link type key, and
// the five parent-derived types cannot be numbered without one), so a
// half-seeded set of link types is a pilot that cannot record a referral.
func platformSeedLinkTypes(tx *gorm.DB) (bool, error) {
	var types []models.PlatformRecordType
	if err := tx.Where("key IN ?", platformPilotTypeKeys).Find(&types).Error; err != nil {
		return false, fmt.Errorf("read the pilot record types: %w", err)
	}
	ids := make(map[string]uuid.UUID, len(types))
	for _, ty := range types {
		ids[ty.Key] = ty.ID
	}
	for _, key := range platformPilotTypeKeys {
		if ids[key] == uuid.Nil {
			return false, fmt.Errorf("record type %q is missing; the pilot's record types must be seeded before its link types", key)
		}
	}

	for _, spec := range platformPilotLinkTypes {
		lt, err := platformLinkTypeRow(spec, ids)
		if err != nil {
			return false, err
		}
		if err := tx.Create(&lt).Error; err != nil {
			return false, fmt.Errorf("create link type %q: %w", spec.key, err)
		}
		log.Printf("EO pilot: seeded link type %q (%s -> %v, %s)", spec.key, spec.childTypeKey, spec.parentTypeKeys, spec.cardinality)
	}
	return true, nil
}

// platformLinkRuleDecision records what one link type does with the sentence the
// client's matrix writes about its type — including the two types whose
// answer is "no rule" and the one type the document does not mention.
//
// It exists for the same reason platformConditionalDecisions does: a rule that is
// ABSENT and a rule that was deliberately NOT SEEDED look identical in a row
// of configuration, and the engine reports neither. MatrixProse is checked
// against the client's document and ChildTypeKey against the seeded spec by
// TestEoLinkRuleDecisionsCoverEverySeededLinkType, so an entry cannot drift
// from either.
type platformLinkRuleDecision struct {
	LinkKey      string
	ChildTypeKey string
	// MatrixProse is the client's own sentence, verbatim, from the paragraph
	// under that type's heading. Empty ONLY for platform_execution_plan_stage,
	// which has no section at all.
	MatrixProse string
	// Rule is what was seeded, in the engine's terms.
	Rule string
	// Mechanism names the code that reads the rule.
	Mechanism string
	Why       string
}

// platformLinkRuleDecisions is the registry, in the order the matrix states them.
var platformLinkRuleDecisions = []platformLinkRuleDecision{
	{platformExecutionPlanLinkKey, platformExecutionPlanTypeKey,
		"Blocks the parent from closing.",
		"blocks_parent_closure, no transition key",
		"services.BlockingChildren with an empty transition key, from platformTransitionService.checkBlockingChildren on every move into a TERMINAL state",
		"The matrix's \"partial closure is not closure\" (spec §7.6) for EO-DIR. An OPEN plan blocks; services.BlockingChildren drops a child whose closed_at is set, so closing the plan releases the directive without any further configuration."},

	{platformStageLinkKey, platformStageTypeKey,
		"",
		"no rule: hierarchy only",
		"services.ValidateLink (the endpoints and the cardinality) and platformRecordService.applyLinkRules, which needs A link type to create a child with a parent at all",
		"THE ELEVENTH TYPE, which the client's matrix has no section for: it exists because spec §7.3 drops the `table` kind, so Execution Plan's `plan_stages` became a child record type (see platformMatrixFieldsNotSeeded). There is therefore no client sentence to implement, and a blocking rule invented for it would hold a plan open on the strength of nobody's instruction. It is seeded BECAUSE the type is parent-derived and so uncreatable without a link type — services.RenderReference refuses to number it with no parent, and Create refuses a parent given with no link type key — not because it carries a rule. If the client wants an unfinished stage to hold its plan open, this is the row that changes."},

	{platformAssignmentLinkKey, platformAssignmentTypeKey,
		"Sub of Execution Plan, or of Directive directly. Blocks the parent from closing.",
		"blocks_parent_closure, with BOTH parent types permitted",
		"services.BlockingChildren with an empty transition key; the endpoint list is read by services.platformTypeAllowed through ValidateLink",
		"Two target types, because the client's sentence names two. Numbering is not an obstacle to either: services.platformRecordService.resolveParentReference resolves EO-DIR-YYYY-NNN-A# against the nearest ancestor of the pattern's shape, so an Assignment under a plan numbers from the Directive (EO-DIR-YYYY-NNN-A#), exactly as under a Directive directly. The link rules run before a number is drawn."},

	{platformObjectionLinkKey, platformObjectionTypeKey,
		"Must be resolved or dismissed before the parent can go to H.E. Blocks the raising step, not closure.",
		"blocks_parent_transition_key = " + platformDraftRaiseToHETransitionCode + ", blocks_parent_closure FALSE",
		"services.BlockingChildren with transition.Code, from checkBlockingChildren on EVERY transition that has a code",
		"The first producer of blocks_parent_transition_key in this programme: Plan 1 implemented it and left it unseeded, so the branch has never run on seeded configuration. The two rules are not interchangeable — closure is asked only on a move into a terminal state, the named one on every coded transition — and the matrix is explicit that an objection blocks the raising step and NOT closure, so a study with an open objection may still be closed (returned, withdrawn) while it may not be put in front of H.E. THE ORDERING: the transition this names is Task A5's to seed, under platformDraftRaiseToHETransitionCode. Until it does, there is no workflow on the type at all, so nothing can be transitioned and the rule cannot fire — it is unreachable, not unarmed."},

	{platformDecisionLinkKey, platformDecisionTypeKey,
		"Closes the parent, then joins the base that checks the next draft.",
		"no block of either kind",
		"services.ValidateLink and applyLinkRules; the CLOSING is not a link-type rule and no field of models.PlatformLinkType expresses it",
		"\"Closes the parent\" is the opposite of blocking it, and the engine's link types cannot say it: there is no close_parent flag, and nothing in the save or transition pipeline closes one record because another was created. It is a WORKFLOW statement — a transition on the Draft Decision Study that the Decision Record's creation drives — and so Task A5's, through a transition action (spec §7.8). Seeding blocks_parent_closure here would be the exact inversion of the client's sentence: a decision record that held its study open for ever."},

	{platformReferralLinkKey, platformReferralTypeKey,
		"Deadline derived from the parent, not typed. Blocks the parent from closing.",
		fmt.Sprintf("derive_deadline_from_parent with an offset of %d days, and blocks_parent_closure", platformReferralDeadlineOffsetDays),
		"services.DeriveDeadlineFromParent, called by applyLinkRules on create, writing the child's rec.DueDate column; and services.BlockingChildren for the closure half",
		"THE RULE A3 LEFT UNARMED AND THIS TASK ARMS. Referral's `deadline` is the inherited due_date column, narrowed to provenance `auto` so no clerk may supply one (ValidateRecordValues refuses a submitted value for an auto field), and DeriveDeadlineFromParent is the only mechanism that fills it. Until this flag was seeded every Referral had an empty deadline and no way to acquire one — and an absent deadline is not an error anywhere in the engine, so nothing would have reported it. The offset is a READING of the matrix, not a client figure; see platformReferralDeadlineOffsetDays. The parent value it reads is populated because A2 made the letter's `sender_deadline` BE the due_date column and required it. THE TARGET IS THE LETTER ALONE, sub-referrals included: a referral under a referral is refused by THIS link type's target list (services.ValidateLink), which runs before a number is drawn, and the matrix carries the sub-referral on the `parent_referral` LINK FIELD instead. Every referral therefore counts back from the sender's deadline, which is what matrix:300 says."},

	{platformOutgoingLinkKey, platformOutgoingTypeKey,
		"Closes the parent. One per letter, however many rounds of direction it took.",
		"no block of either kind",
		"services.ValidateLink and applyLinkRules; see platform_decision_record_parent for the closing half",
		"The same statement as the Decision Record's and the same answer. \"One per letter\" is NOT what Cardinality says — cardinality is counted per SOURCE record, so `one` here means one reply carries one parent link, not that one letter carries one reply. Nothing in the link-type model bounds the children of a parent; what makes a second reply visible is the OUT sequence, and holding the client to \"one per letter\" is a workflow matter."},

	{platformTaskLinkKey, platformTaskTypeKey,
		"Hangs off anything, including across subsystems. Always blocks its parent from closing.",
		"target types = the \"" + platformAnyTargetType + "\" sentinel, blocks_parent_closure",
		"services.platformTypeAllowed, which accepts the sentinel for any target type; services.BlockingChildren for the block",
		"The polymorphic type, and the one place where leaving a field UNSET would have produced this programme's signature defect in its purest form: an empty target list permits nothing, so a Task \"hanging off anything\" would have been refused by everything. The sentinel is the literal string services.platformAnyType carries, repeated here because that constant is unexported in a package this one cannot import, and tied to it by TestEoAnyTargetSentinelMatchesTheEngineConstant. WHAT THIS DOES NOT CLOSE: nothing refuses a PARENTLESS Task. Cardinality is an upper bound and applyLinkRules returns early on a nil parent, so ValidateLink is never reached; the work is a create-path rule. That item stays OPEN — see platformEngineKeyDecisions (platform_task.parent_ticket)."},
}

// ── Task A6: the capability entries (spec §7.9) ─────────────────────────────
//
// A capability is behaviour a record type cannot express as configuration: a
// Go module registered by key, enabled per record type, handed that type's
// config blob on every call (services.Capability). Up to this task every
// pilot type carried `Capabilities: []` — the two capabilities Tasks B2 and
// B3 built were registered and enabled nowhere, which is "present, plausible,
// wired to nothing". This is where they are turned on.
//
// THE KEYS AND THE CONFIG SHAPES ARE REPEATED HERE AS LITERALS because they
// are defined in package services, which this package cannot import (services
// imports database). Nothing here can type-check against them, so the pairing
// is held by the tests in internal/services/platform_pilot_capabilities_test.go,
// which resolve EVERY seeded type through services.CapabilitiesFor and parse
// every config: both decode with DisallowUnknownFields, so a stray or
// misspelled key is a hard error — raised at the FIRST REQUEST against the
// type, not at seed time, which is exactly why that test exists.
//
// WHICH TYPES, AND WHY NOT THE OTHERS. The task text asks for `approval`
// "where the matrix has a sign-off" as well. It is enabled on NO type, and
// that is a decision rather than an omission: see
// platformApprovalCapabilityNotEnabled below.
const (
	// platformDecisionsBaseCapabilityKey is services.PlatformDecisionsBaseKey.
	platformDecisionsBaseCapabilityKey = "decisions_base"
	// platformReferralTreeCapabilityKey is services.PlatformReferralTreeKey.
	platformReferralTreeCapabilityKey = "referral_tree"
	// platformUniqueValuesCapabilityKey is services.PlatformUniqueValuesKey.
	platformUniqueValuesCapabilityKey = "unique_values"
	// platformPlanGateCapabilityKey is services.PlatformPlanGateKey.
	platformPlanGateCapabilityKey = "plan_gate"
	// platformPlanRouteCapabilityKey is services.PlatformPlanRouteKey.
	platformPlanRouteCapabilityKey     = "plan_route"
	platformPlanAlignmentCapabilityKey = "plan_alignment"
	// platformApprovalCapabilityKey is services.PlatformApprovalKey. Nothing enables it;
	// it is named so the decision below can be grepped from the key.
	platformApprovalCapabilityKey = "approval"
)

// platformCapabilityEnablement is one capability turned on for one record type.
//
// The order within a type is the order the engine runs the hooks in
// (services.platformCapabilityRegistry.resolve preserves it), so the slice order is
// configuration, not presentation.
type platformCapabilityEnablement struct {
	TypeKey string
	// CapabilityKey is the registry key, as services registers it.
	CapabilityKey string
	// Config is the blob the capability is handed, verbatim.
	Config string
	// Why is the client sentence or spec clause this implements.
	Why string
}

// platformPilotCapabilities is every capability the pilot enables.
//
// HOW FAR AN ENTRY ADDED HERE REACHES, which is NOT "every existing
// database" and must not be read as it. `enable_capabilities` is convergent,
// but Plan 3's Task A3 narrowed its gate to types whose capability column has
// NEVER BEEN CONFIGURED (platformCapabilitiesNeverConfigured), because an
// administrator writes that column through
// PUT /api/v1/admin/platform-record-types/:id. So:
//
//   - A NEW TYPE KEY here — one no entry named before, whose column is still
//     the default `[]` — is written on every existing database at the next
//     boot. That is the case this registry is normally extended for.
//   - A CHANGE to an entry whose type is already configured, or a SECOND
//     capability on such a type, reaches a fresh database and NO existing
//     one. platformLogCapabilitiesAnAdministratorHasEdited prints the divergence on
//     every boot, and the way to land it everywhere is an appended one-shot
//     step with a new key, which is a deliberate overwrite rather than a side
//     effect of a gate.
//
// ENABLING ONE ON A RECORD TYPE THAT DOES NOT EXIST YET. The step is
// fail-closed, and a type key that resolves to nothing rolls the
// whole pilot seed back with that type named. If the type is being added in
// the same change, put the step that CREATES it before the
// `enable_capabilities` entry in platformPilotSteps rather than appending it at the
// end. (The per-type permission codes need no such care: that step is asked
// again after the whole list, so a type created by an appended step still
// gets its codes on the same boot.)
var platformPilotCapabilities = []platformCapabilityEnablement{
	{
		TypeKey:       platformDraftStudyTypeKey,
		CapabilityKey: platformDecisionsBaseCapabilityKey,
		Config: `{"base_type_key":"` + platformDecisionTypeKey + `",` +
			`"subject_key":"keywords",` +
			`"standing_key":"standing","standing_values":["in_force"]}`,
		Why: "EO-DRF step 2.1, \"the platform pulls up what bears on the subject\": the Draft Decision Study's `related_refs` row is Auto, and the standing base it is pulled from is the Decision Record (matrix:165, \"joins the base that checks the next draft\"). `standing_key`/`standing_values` are that type's own `standing` dropdown, whose three options are in_force, superseded and revoked — only the first is standing, and the capability's filter is POSITIVE, so a record with no standing is left out rather than pulled up. `target_key` is left at its default, `related_refs`, which is the matrix's own key and the one the field definition removed by platformCapabilityReservedFieldRemovals used to carry. `max_refs` is left at its default of 50. WHAT THIS DOES NOT DO YET, said plainly rather than papered over: `subject_key` names `keywords`, which Decision Record HAS (Required Yes, Options \"Subject taxonomy\") and the Draft Decision Study DOES NOT — the matrix gives the draft no subject-taxonomy field at all — and the taxonomy itself is a client vocabulary that exists in no document here. So the capability writes an EMPTY list on every save until the client supplies the taxonomy and the draft type gains the field. That is Task B2's designed degradation (a first draft against an empty base must still save) and it is recorded as an open obligation, not as a working conflict check.",
	},
	{
		TypeKey:       platformIncomingTypeKey,
		CapabilityKey: platformReferralTreeCapabilityKey,
		Config:        `{"branch_type_key":"` + platformReferralTypeKey + `"}`,
		Why:           "EO-COM step 6.1, the consolidation: one letter is referred to several bodies and each referral may be referred on again, and the Office answers once. `branch_type_key` is the seeded Referral type; `parent_key` is left at its default, `parent_referral`, which is the VALUES key the matrix gives a sub-referral (no `parent_referral` link type is seeded, and PlatformRecordHandler.CreateLink refuses a link type that resolves to none, so the shape cannot live in platform_record_links); `target_key` is left at its default, `referral_tree`, which no seeded field definition claims — unlike decisions_base's key, this one needed no cleanup. The letter's own `consolidated` field is left alone: it is the officer's prose, and the capability refuses it as a target by name.",
	},
	{
		TypeKey:       platformDirectiveTypeKey,
		CapabilityKey: platformUniqueValuesCapabilityKey,
		Config:        `{"keys":["subject_ar","subject_en"]}`,
		Why:           "QA defect: two Directives with identical details (EO-DIR-2026-005 and -006, \"Update the visitor protocol\") both saved, because the only unique thing about a Directive is its engine-drawn reference. A Directive's subject must be unique within the type: the Arabic subject and the English subject are each checked on their own, ignoring case and spacing, against every live Directive, closed ones included. Directive is a type key no entry named before, so its capability column is still the default `[]` and this entry reaches existing databases at the next boot, not only fresh ones.",
	},
	{
		TypeKey:       platformAssignmentTypeKey,
		CapabilityKey: platformPlanGateCapabilityKey,
		Config: `{"plan_type_key":"` + platformExecutionPlanTypeKey + `",` +
			`"approved_states":["approved"],` +
			`"plan_required_key":"plan_required"}`,
		Why: "AMAX-4706 / AC-05.2, AC-05.3, EO-DIR step 2.2: \"no assignment can be issued before the plan is approved\". An Assignment issued under an Execution Plan needs that plan in `approved`; one issued directly under a Directive needs the Directive's plan approved if it has one, and is refused if the Directive answered Q1 `plan_required` yes but has no plan yet. A Directive that answered no is assigned directly, as `assign_directly` intends. Only the issue is gated, not later edits or transitions. Assignment had no capabilities configured, so this entry reaches existing databases at the next boot.",
	},
	{
		TypeKey:       platformDirectiveTypeKey,
		CapabilityKey: platformPlanRouteCapabilityKey,
		Config:        platformDirectivePlanRouteConfig,
		Why:           "EO-DIR Q1 and step 2.2: the Directive's own `plan_required` answer chooses its route, and the plan branch leads to execution only through an approved plan. `require_plan` runs only when `plan_required` is yes and `assign_directly` only when it is no; `plan_approved` runs only when the directive has an Execution Plan in `approved`. Before this the three transitions were offered and run regardless, so a directive needing a plan could be assigned directly, and one whose plan was still in drafting could enter execution. The Directive was configured before this entry existed, so existing databases receive it from the one-shot step platformEnableDirectivePlanRoute.",
	},
	{
		TypeKey:       platformTaskTypeKey,
		CapabilityKey: platformPlanAlignmentCapabilityKey,
		Config: `{"assignment_type_key":"` + platformAssignmentTypeKey + `",` +
			`"plan_type_key":"` + platformExecutionPlanTypeKey + `",` +
			`"approved_states":["approved"],` +
			`"plan_start_key":"plan_start","plan_end_key":"plan_end","start_key":"start_date"}`,
		Why: "AMAX-4709 / AC-08.3: tasks an assignment is broken into follow the approved plan. A Task issued under an Assignment whose Execution Plan is not approved is refused, and its dates must fall inside the approved plan's start and end and not after the Assignment's own due date. Task had no capabilities configured, so this entry reaches existing databases at the next boot.",
	},
}

// platformCapabilityNotEnabled records a registered capability that NO pilot type
// carries, and why. It exists so that "nothing enables this" is a stated
// decision with a reason attached rather than an absence nobody can tell from
// an oversight — the shape platformMatrixFieldsNotSeeded and platformLinkRuleDecisions
// already use for the same question about fields and link rules.
//
// TestEoCapabilitiesNotEnabledAreRecordedAndAbsent checks both halves against
// the seeded rows: the reason is non-empty, and no type enables the key.
type platformCapabilityNotEnabled struct {
	CapabilityKey string
	// Deadline is the moment after which the decision can no longer be
	// revisited cheaply. Empty when there is none.
	Deadline string
	Why      string
}

// platformCapabilitiesNotEnabled is the whole of it.
var platformCapabilitiesNotEnabled = []platformCapabilityNotEnabled{
	{
		CapabilityKey: platformApprovalCapabilityKey,
		Deadline:      "before the pilot's first Outgoing Reply record",
		Why: "THE TASK TEXT ASKS FOR `approval` \"where the matrix has a sign-off\" AND IT IS ENABLED NOWHERE. " +
			"THE FACT: services.platformApprovalCapability reads and writes two DECLARED input fields named " +
			"`<stamp_key>_authority` and `<stamp_key>_delegation_note`. The suffixes are string-concatenated in Go " +
			"and are not configurable, and `parse` substitutes \"approval\" for an empty `stamp_key`, so NO " +
			"configuration makes the capability read a field called `delegation_note`. The client's matrix names the " +
			"two things on Outgoing Reply (6.2, \"one signature on the way out: H.E. or his delegate\") `approved_by` " +
			"and `delegation_note`. " +
			"SO ENABLING IT MEANS RE-KEYING TWO CELLS OF THE CLIENT'S MATRIX, and in this codebase that is not a " +
			"two-line change: platformMatrixKeys is keyed by MATRIX SPELLING ALONE and `approved_by` appears on Execution " +
			"Plan as well as on Outgoing Reply, so a rename there would fold both types onto one engine key — which " +
			"TestEoTypeSpecificRenamesAreUnambiguousAcrossTheMatrix refuses in as many words: \"key the rename by " +
			"(type, matrix key) before seeding any of them\". A type-keyed rename mechanism, a re-key step, a values " +
			"backfill and entries in platformEngineKeyDecisions are the real cost. " +
			"AND THE WINDOW IS NOT ONE-WAY, which is the premise that argued for doing it now regardless: " +
			"models.ValidateTypeEdit refuses removing a field while records exist, but it governs the API type-edit " +
			"path, and a SEED STEP writes field definitions directly and is not subject to it — this very task " +
			"deletes `related_refs` that way, records or no records. A later enablement is a seed step plus one jsonb " +
			"UPDATE moving two values per record, not a blocked migration. " +
			"WHAT WOULD MAKE THE QUESTION GO AWAY, and the recommendation: two optional keys on " +
			"services.platformApprovalConfig — `authority_key` and `delegation_note_key`, defaulting to today's suffixes. " +
			"The client keeps `approved_by` and `delegation_note`, the stamp keeps its sealed key, and no type is ever " +
			"renamed. That is a Plan 1 engine change and so not this task's to make. " +
			"THE RESIDUAL WHILE IT IS NOT ENABLED: `approved_by` on an Outgoing Reply is an ordinary editable user " +
			"field. Nothing records WHO typed the approval or WHEN, and nothing stops it being changed after the " +
			"reply is approved or sent. On a statutory register that is the control 6.2 describes and the pilot does " +
			"not have.",
	},
}

// platformCapabilityReservedFieldRemoval is a field definition the pilot seeded and
// an enabled capability's ReservedKeys requires gone.
//
// WHY A REMOVAL IS EVER NEEDED. A capability's reserved keys are the values
// keys it writes itself, and services.platformCapabilitiesCheckConfig refuses a
// record type whose field definitions name one — "field %q is written by the
// capability and must not be defined". The refusal fires at the FIRST REQUEST
// against the type, not at seed time: a type enabled with the declaration
// still standing is seeded looking healthy and is dead on arrival, loudly,
// naming the key. A derived value needs no field definition (capability
// values are written through platformApplyValues, not the request path), which is
// how the approval stamp's sealed key already works.
//
// WHY A STEP OF THIS SEED RATHER THAN AN EDIT TO THE SPEC THAT SEEDED IT.
// The step that seeded the field has already written its applied row on every
// database that has booted, so editing its spec would never re-run there: the
// field would survive, and the capability enabled beside it would make the
// type unusable. The removal and the enablement therefore land in ONE step,
// which is also what keeps them from being separable by accident.
//
// WHAT IT COSTS, recorded rather than worked around. With no field definition
// nothing describes the key — no label, no Arabic, no entry in the effective
// field set — so a definition-driven UI has nothing to render the
// capability-written value with. The client's matrix lists it as a labelled
// field, so this is visible to them. It is an engine gap (a capability that
// owns a key should be able to describe it), not something to fix by keeping
// a declaration that disables the type.
type platformCapabilityReservedFieldRemoval struct {
	TypeKey string
	// FieldKey is the ENGINE key of the definition removed.
	FieldKey string
	// MatrixKey is the client matrix's spelling, for platformMatrixFieldsNotSeeded.
	MatrixKey string
	// CapabilityKey is the capability that reserves it.
	CapabilityKey string
	Why           string
}

// platformCapabilityReservedFieldRemovals is the whole of it.
var platformCapabilityReservedFieldRemovals = []platformCapabilityReservedFieldRemoval{
	{
		TypeKey:       platformDraftStudyTypeKey,
		FieldKey:      "related_refs",
		MatrixKey:     "related_refs",
		CapabilityKey: platformDecisionsBaseCapabilityKey,
		Why:           "Task A3 declares `related_refs` on the Draft Decision Study as an Auto multi_link field, because the matrix gives it a label and a kind. Task B2's decisions_base returns the same key from ReservedKeys, because it is the key the capability writes. Both are right and they cannot both stand: ReservedKeys is the ONLY guard against a request writing a key the capability owns — a transition field change needs no field definition to be admitted — so the reservation is what must survive, and the declaration goes.",
	},
}

// platformEnableCapabilities is Task A6's step: it removes the field definitions an
// enabled capability reserves and then writes each type's capability blob.
//
// THE TWO HALVES MUST NOT BE SEPARATED. Enabling a capability while a type
// still declares one of its reserved keys makes that type unusable at the
// first request against it, so they are one step with one applied row: there
// is no ordering in which a database is left with one half applied.
//
// It is fail-closed throughout, like every other step: a type key that
// resolves to nothing is an error that rolls the whole pilot seed back, not a
// capability silently enabled on nothing.
//
// IT WRITES ONLY A TYPE THAT HAS NEVER BEEN CONFIGURED, and it removes a
// reserved field definition only from a type that WILL CARRY the capability
// reserving it. See platformCapabilitiesNeverConfigured for the rule and what it
// costs, and platformTypeWillEnableCapability for why the removal is conditional.
func platformEnableCapabilities(tx *gorm.DB) (bool, error) {
	for _, r := range platformCapabilityReservedFieldRemovals {
		var ty models.PlatformRecordType
		if err := tx.Where("key = ?", r.TypeKey).Limit(1).Find(&ty).Error; err != nil {
			return false, fmt.Errorf("find record type %q: %w", r.TypeKey, err)
		}
		if ty.ID == uuid.Nil {
			return false, fmt.Errorf("capability %q reserves %q on record type %q, which is not seeded", r.CapabilityKey, r.FieldKey, r.TypeKey)
		}
		// THE REMOVAL IS A HARD, UNSCOPED DELETE, so it must not fire on a
		// type that does not carry the capability doing the reserving. An
		// administrator who disables `decisions_base` on the Draft Decision
		// Study is entitled to declare `related_refs` again — nothing writes
		// that key any more, and services.platformCapabilitiesCheckConfig only
		// refuses a reserved key for a capability the type ENABLES. Deleting
		// it anyway would orphan its values on every boot after the
		// declaration, which is the same class of act this task exists to
		// stop.
		will, err := platformTypeWillEnableCapability(tx, ty, r.CapabilityKey)
		if err != nil {
			return false, err
		}
		if !will {
			log.Printf("EO pilot: record type %q does not enable capability %q, so its reserved field %q is left in place; nothing writes that key while the capability is off",
				r.TypeKey, r.CapabilityKey, r.FieldKey)
			continue
		}
		// Unscoped: a soft-deleted definition still occupies the
		// (record_type_id, key) unique index, and the point is that the key
		// is owned by the capability from here on.
		res := tx.Unscoped().Where("record_type_id = ? AND key = ?", ty.ID, r.FieldKey).Delete(&models.PlatformFieldDef{})
		if res.Error != nil {
			return false, fmt.Errorf("remove field definition %q from %q: %w", r.FieldKey, r.TypeKey, res.Error)
		}
		log.Printf("EO pilot: removed field definition %q from %q: capability %q writes that key and reserves it (%d row(s))",
			r.FieldKey, r.TypeKey, r.CapabilityKey, res.RowsAffected)
	}

	order, byType := platformCapabilitiesByType()
	for _, typeKey := range order {
		blob, err := platformCapabilityBlob(byType[typeKey])
		if err != nil {
			return false, err
		}
		var ty models.PlatformRecordType
		if err := tx.Where("key = ?", typeKey).Limit(1).Find(&ty).Error; err != nil {
			return false, fmt.Errorf("find record type %q: %w", typeKey, err)
		}
		if ty.ID == uuid.Nil {
			return false, fmt.Errorf("capabilities are enabled on record type %q, which is not seeded", typeKey)
		}
		// THE GUARD AND THE GATE ARE THE SAME QUESTION, asked here as well
		// because the step runs whenever platformCapabilitiesPending opens for ANY
		// reason — one never-configured type opens it for all of them, and a
		// reappearing reserved field opens it with none of them pending —
		// and without this line either would rewrite every configured column
		// on the way past. BOTH PATHS ARE TESTED:
		// TestEoSeedStillConvergesATypeNeverConfigured drives the first and
		// TestEoSeedLeavesEditedColumnsAloneWhenAReservedFieldReappears the
		// second. (platformReportPilotObligations is where a divergence is
		// reported; this loop stays silent, because an operator already gets
		// that line on every boot.)
		never, err := platformCapabilitiesNeverConfigured(tx, typeKey, ty.Capabilities)
		if err != nil {
			return false, err
		}
		if !never {
			// THE MARKER IS BACKFILLED HERE, on a type whose column is
			// already configured but carries no row: a database seeded by a
			// release before this marker existed gets one the first time the
			// writer runs, and is protected from then on. It costs one row
			// and closes most of the upgrade window described on
			// platformCapabilitiesNeverConfigured.
			if err := platformMarkCapabilitiesConfigured(tx, typeKey); err != nil {
				return false, err
			}
			continue
		}
		if err := tx.Model(&models.PlatformRecordType{}).Where("id = ?", ty.ID).
			Update("capabilities", datatypes.JSON(blob)).Error; err != nil {
			return false, fmt.Errorf("enable capabilities on %q: %w", typeKey, err)
		}
		// IN THE SAME TRANSACTION AS THE COLUMN WRITE, so "this column has
		// been configured" is a durable fact and never an inference from the
		// column's content — the same contract models.PlatformSeedStep already
		// carries for a step, applied to a type.
		if err := platformMarkCapabilitiesConfigured(tx, typeKey); err != nil {
			return false, err
		}
		keys := make([]string, 0, len(byType[typeKey]))
		for _, e := range byType[typeKey] {
			keys = append(keys, e.CapabilityKey)
		}
		log.Printf("EO pilot: record type %q enables %v", typeKey, keys)
	}
	return true, nil
}

// platformCapabilitiesByType groups platformPilotCapabilities by the type that enables
// them, keeping first-appearance order. Shared by the step and by its pending
// check so the two cannot disagree about what "configured" means.
func platformCapabilitiesByType() ([]string, map[string][]platformCapabilityEnablement) {
	byType := map[string][]platformCapabilityEnablement{}
	order := []string{}
	for _, e := range platformPilotCapabilities {
		if _, seen := byType[e.TypeKey]; !seen {
			order = append(order, e.TypeKey)
		}
		byType[e.TypeKey] = append(byType[e.TypeKey], e)
	}
	return order, byType
}

// platformCapabilitiesPending is platformEnableCapabilities' gate: it asks the database
// whether the configuration platformPilotCapabilities describes is the one the
// database carries.
//
// WHY THIS AND NOT AN APPLIED ROW. The step's job is "every type that enables
// a capability has it enabled, and no type declares a key a capability
// reserves". That is a statement about the configuration as it NOW stands, so
// adding a twelfth record type with a capability must make it true again —
// which an applied row from a boot months ago cannot express.
//
// It is deliberately conservative: anything it cannot confirm is reported as
// pending, and platformEnableCapabilities — which is fail-closed — then either does
// the work or produces the error. It never swallows a problem to stay quiet.
//
// WHAT IT NO LONGER ASKS, and why that is the whole of Plan 3 Task A3. It
// used to ask whether the stored blob EQUALS the registry's, which made every
// difference work to do. PUT /api/v1/admin/platform-record-types/:id writes that
// exact column, so from Plan 2's fix wave onwards an administrator's edit was
// reverted on the next restart. The question is now "has this type ever been
// configured" — see platformCapabilitiesNeverConfigured.
func platformCapabilitiesPending(db *gorm.DB) (bool, error) {
	for _, r := range platformCapabilityReservedFieldRemovals {
		var ty models.PlatformRecordType
		if err := db.Where("key = ?", r.TypeKey).Limit(1).Find(&ty).Error; err != nil {
			return false, fmt.Errorf("find record type %q: %w", r.TypeKey, err)
		}
		if ty.ID == uuid.Nil {
			// Either the type steps have not run yet on this database, or
			// the type key is wrong. The step says which, loudly.
			return true, nil
		}
		// Unscoped for the same reason the removal is: a soft-deleted
		// definition still holds the (record_type_id, key) unique index.
		var n int64
		if err := db.Unscoped().Model(&models.PlatformFieldDef{}).
			Where("record_type_id = ? AND key = ?", ty.ID, r.FieldKey).Count(&n).Error; err != nil {
			return false, fmt.Errorf("look for the reserved field %q on %q: %w", r.FieldKey, r.TypeKey, err)
		}
		if n == 0 {
			continue
		}
		// THE SAME CONDITION THE WRITER APPLIES, so the gate cannot open on
		// a removal the writer would then decline — the never-terminating
		// gate, which this file has closed twice already.
		will, err := platformTypeWillEnableCapability(db, ty, r.CapabilityKey)
		if err != nil {
			return false, err
		}
		if will {
			return true, nil
		}
	}

	order, byType := platformCapabilitiesByType()
	for _, typeKey := range order {
		if _, err := platformCapabilityBlob(byType[typeKey]); err != nil {
			// A malformed config is a seed failure with a precise message,
			// and that message is the step's to write.
			return true, nil
		}
		var ty models.PlatformRecordType
		if err := db.Where("key = ?", typeKey).Limit(1).Find(&ty).Error; err != nil {
			return false, fmt.Errorf("find record type %q: %w", typeKey, err)
		}
		if ty.ID == uuid.Nil {
			return true, nil
		}
		never, err := platformCapabilitiesNeverConfigured(db, typeKey, ty.Capabilities)
		if err != nil {
			return false, err
		}
		if never {
			return true, nil
		}
	}
	return false, nil
}

// platformCapabilitiesNeverConfigured is the whole of `enable_capabilities`'
// convergence rule, and the one judgement Plan 3 Task A3 had to make.
//
// THE RULE: converge a record type whose capability column has never been
// configured; leave a type whose column has been written alone. It is the
// rule the fix wave's own author wrote for the sibling step and did not apply
// here — "a grant revoked by an administrator is a deliberate act and must
// not be reinstated at boot" (platformTypePermissionsPending) — and
// PUT /api/v1/admin/platform-record-types/:id writes `capabilities` WHOLE
// (handlers.platformRecordTypeRequest.applyTo), so an edit through it is exactly
// such an act.
//
// "NEVER CONFIGURED" IS THE COLUMN'S OWN DEFAULT. models.PlatformRecordType
// declares `default:'[]'::jsonb`, so a type created by a step, by a later
// release's appended step, or by the type designer carries an empty list
// until something enables a capability on it. That is the state the step
// exists to fix, and it is the state this returns true for.
//
// THE QUESTION IT REFUSES TO ANSWER, stated rather than papered over. An
// administrator's edit and a change to the SEEDED value between releases both
// present as "the column differs from platformPilotCapabilities", and nothing in
// this schema records who last wrote the column — there is no authored-by, no
// seeded-value history, and the updated_at a seed write bumps is the one an
// edit bumps. So the two cannot be told apart, and this treats EVERY written
// column as an administrator's.
//
// WHAT THAT COSTS IN EACH DIRECTION:
//
//   - Wrong this way (it was really a release changing the seeded value): the
//     new configuration does not reach that type, on that deployment, ever —
//     the database keeps the old blob and the code says something else. The
//     operator is told: platformLogCapabilitiesAnAdministratorHasEdited prints the
//     stored blob beside the configured one on EVERY boot, naming the type.
//     The supported way to land such a change is the mechanism's own, an
//     APPENDED ONE-SHOT STEP with a new key, which runs exactly once on every
//     existing database and is a deliberate decision to overwrite rather than
//     a side effect of a gate.
//   - Wrong the other way (treat a difference as drift, which is what shipped):
//     the administrator's edit is reverted on the next restart, silently,
//     because the seed believes it is correcting itself. Nothing could report
//     it: the reverting write IS the seed's normal behaviour.
//
// DISABLING EVERY CAPABILITY, which the column alone cannot express and a
// MARKER ROW CAN. `handlers.platformRecordTypeRequest.applyTo` writes this column
// only when the request carries a non-empty value, so omitting the key means
// "leave alone" and an administrator who wants NO capabilities must send
// `[]` — exactly the byte pattern the column's default has. Read from the
// column alone, that deliberate act is indistinguishable from a type the
// seed has not reached, and re-enabling it is not merely noisy: the gate is
// then open on every boot, the writer's reserved-field half runs with it,
// and a `related_refs` the administrator re-declared once the capability was
// off is HARD-DELETED UNSCOPED, orphaning its values, with nothing in the UI
// to say so.
//
// So "never configured" is two facts, not one: the column is still its
// default AND there is no platformCapabilitiesConfiguredMarker row for the type.
// The marker is written in the same transaction as the column
// (platformMarkCapabilitiesConfigured), which is the contract models.PlatformSeedStep
// already carries for a step — "applied" is durable, never inferred from
// content. IT NEEDS NO MIGRATION: platform_seed_steps already exists, and
// platformPilotSeedNeeded counts only the rows whose key is a ONE-SHOT STEP's, so
// rows under any other key are invisible to the fast path.
//
// WHAT IS STILL NOT CLOSED, bounded and stated rather than implied away. A
// database configured by a release that predates the marker has no row for
// its types. For a type whose column is non-empty this costs nothing — the
// column test alone answers, and the writer backfills the marker the next
// time it runs. For a type whose column is ALREADY `[]` when this change
// first boots, there is no evidence anywhere that the `[]` was deliberate,
// so that FIRST boot converges it once and writes the marker; every `[]`
// after that is honoured. The residual is therefore one boot per type, on
// upgrade only, and not a standing condition.
func platformCapabilitiesNeverConfigured(db *gorm.DB, typeKey string, raw datatypes.JSON) (bool, error) {
	if !platformCapabilityColumnIsDefault(raw) {
		return false, nil
	}
	var n int64
	if err := db.Model(&models.PlatformSeedStep{}).
		Where("key = ?", platformCapabilitiesConfiguredMarker(typeKey)).Count(&n).Error; err != nil {
		return false, fmt.Errorf("look for the capability marker of %q: %w", typeKey, err)
	}
	return n == 0, nil
}

// platformCapabilitiesConfiguredMarker is the platform_seed_steps key that records that
// this seed has written one record type's capability column at least once.
//
// IT IS A PERMANENT IDENTIFIER, like every other key in that table, and must
// never be renamed: a renamed key is a type that has never been configured,
// and the next boot would overwrite the column the row was protecting. It is
// namespaced with a colon so it can never collide with an platformPilotSteps key,
// which TestEoCapabilityMarkerKeysCannotCollideWithAStepKey pins.
func platformCapabilitiesConfiguredMarker(typeKey string) string {
	return "capabilities_configured:" + typeKey
}

// platformMarkCapabilitiesConfigured writes that marker, idempotently: the writer
// may be reached twice in one boot (the position pass and the second
// convergent pass), and the key is the table's primary key.
func platformMarkCapabilitiesConfigured(tx *gorm.DB, typeKey string) error {
	key := platformCapabilitiesConfiguredMarker(typeKey)
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
		Create(&models.PlatformSeedStep{Key: key}).Error; err != nil {
		return fmt.Errorf("record that the capabilities of %q have been configured: %w", typeKey, err)
	}
	return nil
}

// platformCapabilityColumnIsDefault is the COLUMN half of the question: is this the
// value models.PlatformRecordType declares as its default (`'[]'::jsonb`) and that
// all three arrival routes write — the root and child type steps, and a type
// created through the designer?
func platformCapabilityColumnIsDefault(raw datatypes.JSON) bool {
	if len(raw) == 0 {
		return true
	}
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		// UNREACHABLE ON A LIVE DATABASE and kept only so the helper is
		// total: the column is jsonb, so Postgres refuses anything that is
		// not JSON at write time. If it is ever reached, the step's own
		// write is the only repair available, so "default" is the answer
		// that leads somewhere.
		return true
	}
	switch t := v.(type) {
	case nil:
		return true
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	}
	return false
}

// platformTypeWillEnableCapability answers, for the removal of a reserved field
// definition: will this record type carry that capability once this step has
// finished?
//
// IT ASKS ABOUT THE END OF THE STEP, not the start. On a fresh database the
// column is still its default when the removal loop runs — the blob is
// written later in the same function — so the start-state variant ("does the
// stored blob name this capability") answers NO for every type and skips
// every removal in that first pass.
//
// WHY THAT IS A BUG, STATED CORRECTLY. An earlier wording here said the
// start-state variant would leave the type "seeded with a reserved key
// declared and the capability enabled beside it: dead on arrival". THAT IS
// NOT WHAT HAPPENS, and the claim was disproved by mutation: the whole
// package passes with the start-state variant, because platformSeedPilotTx runs a
// SECOND CONVERGENT PASS after the list, by which time the column is written
// and the start-state question answers YES — so the removal still lands
// inside the same transaction and the committed database is identical.
//
// The real cost is an INTRA-BOOT ORDERING HAZARD, and it is the reason the
// step sits where it does. `seed_spawn_actions` runs BETWEEN
// `enable_capabilities` and that second pass, and it reads the field
// definitions the removal leaves behind: platformCheckSpawnFieldMap validates each
// spawn's field map against the target type's definitions AS TASK A6 LEFT
// THEM. Deferring every removal to the second pass means that check runs
// against definitions this step is about to delete. Today's single removal
// (`related_refs` on the Draft Decision Study) is on a type no seeded spawn
// targets, so the hazard is latent rather than live — which is exactly why
// nothing failed, and exactly why the direction must be pinned by a test
// rather than by the package happening to pass.
//
// So a never-configured type is asked of the REGISTRY (what the step is
// about to write) and a configured one is asked of its own column (what an
// administrator has left there).
// TestEoTypeWillEnableCapabilityAsksTheEndState pins both directions.
func platformTypeWillEnableCapability(db *gorm.DB, ty models.PlatformRecordType, capabilityKey string) (bool, error) {
	never, err := platformCapabilitiesNeverConfigured(db, ty.Key, ty.Capabilities)
	if err != nil {
		return false, err
	}
	if never {
		_, byType := platformCapabilitiesByType()
		for _, e := range byType[ty.Key] {
			if e.CapabilityKey == capabilityKey {
				return true, nil
			}
		}
		return false, nil
	}
	var entries []struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal([]byte(ty.Capabilities), &entries); err != nil {
		// A blob the engine cannot decode enables nothing it can name, but
		// it is also not something an administrator produced through a route
		// that validates. The CONSERVATIVE answer is the one that keeps the
		// reservation: a reserved key left standing beside a capability that
		// turns out to be enabled makes the type unusable at the first
		// request, which is worse than a field definition removed from a
		// type nobody can use until the blob is repaired.
		log.Printf("EO pilot: the capability blob of %q does not decode (%v), so the reserved key of %q is treated as still reserved", ty.Key, err, capabilityKey)
		return true, nil
	}
	for _, e := range entries {
		if e.Key == capabilityKey {
			return true, nil
		}
	}
	return false, nil
}

// platformLogCapabilitiesAnAdministratorHasEdited is how an operator discovers the
// case platformCapabilitiesNeverConfigured decides not to handle — a release that
// changes a seeded capability config: a record type whose capability column
// differs from what this build seeds, and which the convergent step
// therefore left alone. A column an administrator emptied to `[]` is
// reported too, because that also differs from the configuration and is also
// now honoured.
//
// IT IS CALLED FROM platformReportPilotObligations, WHICH RUNS ON EVERY BOOT, and
// not from platformEnableCapabilities — for the reason platformLogTypesWithNoLiveCodes
// records about itself. Inside the writer it could not fire in the state it
// exists for: the writer runs only when the gate opens, and "every type is
// configured, one of them differently" is precisely the state where the gate
// is SHUT.
//
// It is a log and not a failure because a divergent column is a legitimate
// state — it is what an administrator's edit looks like — and the seed does
// not undo administrative acts.
func platformLogCapabilitiesAnAdministratorHasEdited(db *gorm.DB) {
	order, byType := platformCapabilitiesByType()
	for _, typeKey := range order {
		want, err := platformCapabilityBlob(byType[typeKey])
		if err != nil {
			// The step itself fails on this with a precise message; the
			// report has nothing to add.
			continue
		}
		var ty models.PlatformRecordType
		if err := db.Where("key = ?", typeKey).Limit(1).Find(&ty).Error; err != nil {
			log.Printf("EO pilot: could not read record type %q to compare its capabilities: %v", typeKey, err)
			continue
		}
		if ty.ID == uuid.Nil {
			// A missing type is the seed's to report, loudly.
			continue
		}
		never, err := platformCapabilitiesNeverConfigured(db, typeKey, ty.Capabilities)
		if err != nil {
			log.Printf("EO pilot: could not tell whether %q has ever been configured: %v", typeKey, err)
			continue
		}
		if never {
			// About to be converged; there is nothing to leave alone.
			continue
		}
		same, err := platformSameJSON(want, []byte(ty.Capabilities))
		if err != nil {
			log.Printf("EO pilot: could not compare the capabilities of %q with the configuration: %v", typeKey, err)
			continue
		}
		if same {
			continue
		}
		log.Printf("EO pilot: record type %q carries a capability configuration that differs from the configuration this build seeds, and was LEFT ALONE: stored %s, configured %s. The seed converges a type that has never been configured and never overwrites one that has, because PUT /api/v1/admin/platform-record-types/:id writes this column and an edit through it is a deliberate act. A release that changes the seeded value does NOT reach this type. Apply it through that route; or, to let the next boot write the configured value, DELETE the platform_seed_steps row whose key is %q. Clearing the column to '[]' is NOT a remedy: \"never configured\" is the default column AND the absence of that marker row, and the marker is written for every configured type on every boot, so a cleared column converges nothing and this line reprints unchanged for ever.",
			typeKey, ty.Capabilities, want, platformCapabilitiesConfiguredMarker(typeKey))
	}
}

// platformSameJSON compares two JSON documents by VALUE. The column is jsonb, which
// normalises whitespace and reorders object keys, so comparing the bytes we
// wrote with the bytes Postgres returns would report a difference on every
// boot.
//
// WHAT THAT COSTS TODAY, stated exactly, because the older wording ("and
// rewrite every blob for ever") stopped being true the moment Plan 3's Task
// A3 narrowed the gate. NOTHING ON A WRITE PATH COMPARES VALUES ANY MORE:
// this function has exactly ONE caller,
// platformLogCapabilitiesAnAdministratorHasEdited, and that caller only logs. A
// byte comparison here would produce a spurious boot line, not a rewrite.
//
// DO NOT READ THAT AS PERMISSION TO PUT A VALUE COMPARISON BACK IN A GATE.
// "The stored blob differs from the seeded one" is the question that
// reverted administrators' edits, and removing it is what A3 was for; see
// platformCapabilitiesNeverConfigured for what replaced it.
func platformSameJSON(a, b []byte) (bool, error) {
	var av, bv any
	if len(a) == 0 {
		a = []byte("null")
	}
	if len(b) == 0 {
		b = []byte("null")
	}
	if err := json.Unmarshal(a, &av); err != nil {
		return false, fmt.Errorf("decode %s: %w", a, err)
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		return false, fmt.Errorf("decode %s: %w", b, err)
	}
	return reflect.DeepEqual(av, bv), nil
}

// platformTypePermissionsPending is platformSeedPilotTypePermissions' gate. It asks two
// questions, and the second one is the one that was missing:
//
//  1. does every concrete record type already carry spec §7.11's three codes?
//  2. does any row still carry the PRE-A2 inert sentence?
//
// TWO COUNTS, whatever the number of types, because this is on the boot fast
// path. The codes are built by models.PlatformTypePermissionCode — the same
// function the writer, the route gate and the register's list filter use — so
// the question and the answer cannot drift apart. Hand-spelling the format
// here was harmless while the format was fixed, and silently catastrophic if
// it ever changed: `pending` would compare old-format codes against a
// new-format table, return true for ever, and run the seed transaction on
// every boot.
//
// WHY THE SECOND QUESTION EXISTS. Task A2 replaced the seeded wording, which
// used to tell an administrator the code "applies no control", with wording
// that says it is enforced. On an already-seeded database this step is the
// ONLY path that reaches the writer — seedPlatformEngine returns early once
// platform_base exists — so a gate that asked only about MISSING CODES left every
// production database reading the old sentence for ever. A stale description
// is not a missing code, and the first question cannot see it.
//
// It does not check the GRANTS. A missing code is what a newly added type
// has, and the writer re-applies the grant for every code on every call, so
// the code's absence is a sufficient trigger. A grant revoked by an
// administrator is a deliberate act and must not be reinstated at boot — and
// for the same reason the stale check keys on the OLD SENTENCE rather than on
// "the description differs from the computed one": an administrator may edit a
// description through PUT /api/v1/admin/permissions/:id, and that edit is not
// drift to be corrected.
func platformTypePermissionsPending(db *gorm.DB) (bool, error) {
	var concrete []models.PlatformRecordType
	if err := db.Where("is_abstract = ?", false).Find(&concrete).Error; err != nil {
		return false, fmt.Errorf("list concrete record types: %w", err)
	}
	if len(concrete) == 0 {
		return false, nil
	}
	codes := make([]string, 0, len(concrete)*len(models.PlatformTypePermissionActions))
	for _, t := range concrete {
		for _, a := range models.PlatformTypePermissionActions {
			codes = append(codes, models.PlatformTypePermissionCode(t.Key, a.Action))
		}
	}
	// THE COUNT IS UNSCOPED, matching the writer's create. permissions.code
	// is uniquely indexed with no deleted_at predicate, so a soft-deleted row
	// still occupies its code and the writer (which is unscoped) will not
	// create it. A scoped count here would report that code missing for ever:
	// the step would open on every boot, the writer would decline, and the
	// gate's contract — it opens only when the writer has work — would be
	// broken in the direction that never terminates.
	//
	// THE STALE-DESCRIPTION READ BELOW IS SCOPED, and the asymmetry is
	// deliberate; the comment there has the whole of it. An earlier wording
	// here said "BOTH READS ARE UNSCOPED", which stopped being true in Task
	// A2's fourth fix round and was contradicted twenty lines down. Acting
	// on it reintroduces the never-terminating gate from the other side.
	var have int64
	if err := db.Unscoped().Model(&models.Permission{}).Where("code IN ?", codes).Count(&have).Error; err != nil {
		return false, fmt.Errorf("count the per-type permission codes: %w", err)
	}
	if have < int64(len(codes)) {
		return true, nil
	}
	// The stale rows are found by reading the two description columns of the
	// rows the codes name. The sentences hold no LIKE metacharacter, so they
	// are matched literally; the predicate itself is platformTypePermissionIsStale,
	// which the writer also applies, so the step cannot open on a row the
	// writer would then decline to rewrite.
	//
	// THIS READ IS SCOPED while the count above is not, and the asymmetry is
	// the whole of it: the three reads here have three different jobs. The
	// count asks "is this code occupied", and a deleted row occupies its code
	// — that is the unique index with no deleted_at predicate, and the bug
	// the Unscoped() count fixes. This one asks "is there a description to
	// correct", and a DELETED row's description is read by nobody and cannot
	// be corrected anyway: platformSeedTypePermissions's refresh is a scoped
	// Updates, so it would match zero rows. Unscoped here opens the step on a
	// row the writer cannot converge, and the next boot is identical — the
	// never-terminating gate, reintroduced one line away from where it was
	// closed. Pinned by TestEoGateShutsOnADeletedStaleDescription.
	var rows []models.Permission
	if err := db.Where("code IN ?", codes).Find(&rows).Error; err != nil {
		return false, fmt.Errorf("read the per-type permission descriptions: %w", err)
	}
	for _, p := range rows {
		if platformTypePermissionIsStale(p) {
			return true, nil
		}
	}
	return false, nil
}

// platformCapabilityBlob renders one type's entries as the list
// services.platformCapabilityRegistry.resolve decodes: [{key, config}, ...].
//
// Each Config is parsed before it is embedded, so a malformed blob is a seed
// failure rather than a column of text the engine rejects on the first
// request. It cannot check the config against the capability that reads it —
// that is what the services-side test does — but it can refuse what is not
// JSON at all.
func platformCapabilityBlob(entries []platformCapabilityEnablement) ([]byte, error) {
	type wire struct {
		Key    string          `json:"key"`
		Config json.RawMessage `json:"config"`
	}
	out := make([]wire, 0, len(entries))
	seen := map[string]bool{}
	for _, e := range entries {
		if e.CapabilityKey == "" {
			return nil, fmt.Errorf("record type %q enables a capability with no key", e.TypeKey)
		}
		if seen[e.CapabilityKey] {
			return nil, fmt.Errorf("record type %q enables capability %q twice", e.TypeKey, e.CapabilityKey)
		}
		seen[e.CapabilityKey] = true
		if !json.Valid([]byte(e.Config)) {
			return nil, fmt.Errorf("record type %q: the config for capability %q is not JSON: %s", e.TypeKey, e.CapabilityKey, e.Config)
		}
		out = append(out, wire{Key: e.CapabilityKey, Config: json.RawMessage(e.Config)})
	}
	return json.Marshal(out)
}

// ── Task A6: the per-type permission codes (spec §7.11) ─────────────────────

// platformSeedPilotTypePermissions writes eo:<type_key>:view|create|update for the
// pilot's eleven types and grants them to admin and executive_office.
//
// IT IS A STEP OF THE PILOT SEED because platformSeedTypePermissions runs inside
// the PLATFORM seed, which is guarded by the base type's existence and had
// therefore already run before any pilot type existed: none of the eleven had
// a single code (docs/superpowers/eo-plan1-carry-forward.md records them as
// found-absent). The function is reused rather than copied — it lists every
// CONCRETE type and skips a code that already exists, so running it a second
// time adds exactly the types seeded since the first.
//
// THE CODES ARE ENFORCED as of Task A2 — the route gate
// (middleware.PlatformTypePermission) and the register's list filter
// (repository.applyPlatformRecordTypePermissions) both consult them — and the
// wording an administrator reads says so; see models.PlatformTypePermissionEnforcedEN.
func platformSeedPilotTypePermissions(tx *gorm.DB) (bool, error) {
	return true, platformSeedTypePermissions(tx)
}

// ── Task A6: the capability input the configuration does not yet provide ────
//
// WHY THIS IS REPORTED AT BOOT. `decisions_base` is enabled on the Draft
// Decision Study and matches nothing, deliberately: its `subject_key` names
// `keywords`, which Decision Record carries and the draft type does not,
// because the client's matrix gives the draft no subject-taxonomy field and
// the taxonomy itself exists in no document here. The capability therefore
// writes an empty list on every save — the honest degradation Task B2 chose
// over a text-similarity fallback — and NOTHING SAYS SO. The seed already
// tells an operator how many labels await Arabic and how many state machines
// await sign-off; without this line, an operator reading a clean startup log
// would never learn that the conflict check the client is expecting cannot
// fire yet.
//
// It is FACTUAL, not alarming: this is the expected state until the client
// supplies the taxonomy and the draft type gains the field.
//
// WHAT IT DOES NOT CHECK, so nobody reads more into it than it says. Only the
// config keys that name a values key on the record type CARRYING the
// capability. `decisions_base`'s `match_key`, `standing_key` and
// `standing_values` name things on the BASE type, and `referral_tree`'s
// `parent_key` names a key on the BRANCH type — none of those is checked by
// anything, which is recorded as an open item in
// docs/superpowers/eo-plan1-carry-forward.md ("Opened by Task A6").
// A config key absent from the blob is skipped: the capability's own default
// then applies, and the defaults are not modelled here.

// platformCapabilityOwnTypeInputKeys is, per capability, the config keys that name a
// values key ON THE TYPE THAT ENABLES IT.
var platformCapabilityOwnTypeInputKeys = map[string][]string{
	platformDecisionsBaseCapabilityKey: {"subject_key"},
}

// platformCapabilityInputGap is one such key that no effective field definition
// provides.
type platformCapabilityInputGap struct {
	TypeKey       string
	CapabilityKey string
	// ConfigKey is the key in the capability's config blob.
	ConfigKey string
	// ValuesKey is what that config key names.
	ValuesKey string
}

// platformCapabilityInputsWithoutFieldDefs is the set, in the order of the entries
// it is given.
//
// It takes the entries rather than reading platformPilotCapabilities directly so
// that the branch for "the config does not name this key at all" — where the
// capability's own default applies and this function has nothing to say — is
// reachable from a test. The production caller passes the real registry, and
// the test that matters asserts against that one.
func platformCapabilityInputsWithoutFieldDefs(db *gorm.DB, entries []platformCapabilityEnablement) ([]platformCapabilityInputGap, error) {
	var out []platformCapabilityInputGap
	for _, e := range entries {
		wanted := platformCapabilityOwnTypeInputKeys[e.CapabilityKey]
		if len(wanted) == 0 {
			continue
		}
		cfg := map[string]any{}
		if err := json.Unmarshal([]byte(e.Config), &cfg); err != nil {
			return nil, fmt.Errorf("capability %q on %q: config does not decode: %w", e.CapabilityKey, e.TypeKey, err)
		}
		for _, configKey := range wanted {
			valuesKey, _ := cfg[configKey].(string)
			valuesKey = strings.TrimSpace(valuesKey)
			if valuesKey == "" {
				continue
			}
			has, err := platformTypeHasEffectiveField(db, e.TypeKey, valuesKey)
			if err != nil {
				return nil, err
			}
			if !has {
				out = append(out, platformCapabilityInputGap{
					TypeKey: e.TypeKey, CapabilityKey: e.CapabilityKey,
					ConfigKey: configKey, ValuesKey: valuesKey,
				})
			}
		}
	}
	return out, nil
}

// platformTypeHasEffectiveField reports whether key is defined anywhere on a type's
// ancestor chain — the same resolution spec §7.2 gives the effective field set.
func platformTypeHasEffectiveField(db *gorm.DB, typeKey, key string) (bool, error) {
	var n int64
	err := db.Raw(`
		WITH RECURSIVE chain AS (
			SELECT id, parent_type_id FROM platform_record_types WHERE key = ? AND deleted_at IS NULL
			UNION ALL
			SELECT p.id, p.parent_type_id FROM platform_record_types p JOIN chain c ON p.id = c.parent_type_id
			WHERE p.deleted_at IS NULL
		)
		SELECT count(*) FROM platform_field_defs
		WHERE record_type_id IN (SELECT id FROM chain) AND key = ? AND deleted_at IS NULL`,
		typeKey, key).Scan(&n).Error
	if err != nil {
		return false, fmt.Errorf("look for field %q on record type %q: %w", key, typeKey, err)
	}
	return n > 0, nil
}

// platformLogCapabilityInputGaps is the boot-time line, in the shape the two beside
// it already use.
func platformLogCapabilityInputGaps(db *gorm.DB) {
	gaps, err := platformCapabilityInputsWithoutFieldDefs(db, platformPilotCapabilities)
	if err != nil {
		log.Printf("EO pilot seed: %v", err)
		return
	}
	for _, g := range gaps {
		log.Printf("EO pilot: capability %q on %q reads %s=%q, which no field definition on that type provides, so it matches nothing and writes an empty result on every save; expected until the client supplies it",
			g.CapabilityKey, g.TypeKey, g.ConfigKey, g.ValuesKey)
	}
}

// ── the subject taxonomy (Task B1 of the pilot remediation) ─────────────────

// platformSeedSubjectTaxonomyStepKey is this step's PERMANENT identifier. The step is
// convergent, so no applied row is ever written or read; the key only has to be
// unique in platformPilotSteps and never reused for a one-shot step.
const platformSeedSubjectTaxonomyStepKey = "seed_subject_taxonomy"

// platformSubjectTaxonomyCode is the lookup category platform_decision_record.keywords
// resolves its options from (its option_source configuration).
const platformSubjectTaxonomyCode = "platform_subject_taxonomy"

// platformSubjectTaxonomyDescription says in plain words that the list is not the
// client's. The category carries no other marker of that, so the words are the
// marker; TestSeedPlatformPilot_SeedsSubjectTaxonomy pins them.
const platformSubjectTaxonomyDescription = "PROVISIONAL, pending client sign-off: the subject keywords a Decision Record is filed under. Derived from the subjects the pilot demo data uses; the Executive Office has not yet approved this list or its Arabic names."

type platformSubjectValue struct{ code, name, nameAr string }

// platformSubjectTaxonomyValues is the provisional set. A value's code is the slug a
// Decision Record stores in `keywords`, so the first five are exactly the
// slugs scripts/platform-demo-data.py emits (pinned by a test that reads them from
// the script). The Arabic names are implementer-written, like the field
// labels, and share the category's provisional status.
var platformSubjectTaxonomyValues = []platformSubjectValue{
	{"parking", "Parking", "مواقف السيارات"},
	{"tariffs", "Tariffs and fees", "التعرفة والرسوم"},
	{"central_district", "Central district", "النطاق المركزي"},
	{"food_trucks", "Food trucks", "عربات الأغذية المتنقلة"},
	{"licensing", "Licensing", "التراخيص"},
	{"building_permits", "Building permits", "رخص البناء"},
	{"road_safety", "Road safety", "السلامة المرورية"},
	{"drainage", "Storm-water drainage", "تصريف مياه الأمطار"},
	{"street_lighting", "Street lighting", "إنارة الشوارع"},
	{"food_safety", "Food safety and inspection", "سلامة الأغذية والرقابة عليها"},
}

// platformSubjectTaxonomyPending asks, cheaply, whether the category or any of its
// values is missing. The category is looked up Unscoped because its code's
// unique index covers deleted rows (and is_system blocks deleting it anyway).
// VALUES COUNT ONLY WHEN LIVE: DeleteValue has no is_system guard, so a
// soft-deleted value is one `keywords` has silently lost. lookup_values has no
// unique index on (category, code), so the step restores that row rather than
// inserting beside it.
func platformSubjectTaxonomyPending(db *gorm.DB) (bool, error) {
	var cat models.LookupCategory
	res := db.Unscoped().Where("code = ?", platformSubjectTaxonomyCode).Limit(1).Find(&cat)
	if res.Error != nil {
		return false, fmt.Errorf("look up category %q: %w", platformSubjectTaxonomyCode, res.Error)
	}
	if res.RowsAffected == 0 {
		return true, nil
	}
	codes := make([]string, len(platformSubjectTaxonomyValues))
	for i, v := range platformSubjectTaxonomyValues {
		codes[i] = v.code
	}
	var have int64
	if err := db.Model(&models.LookupValue{}).
		Where("category_id = ? AND code IN ?", cat.ID, codes).Count(&have).Error; err != nil {
		return false, fmt.Errorf("count the values of %q: %w", platformSubjectTaxonomyCode, err)
	}
	return have < int64(len(codes)), nil
}

// platformSeedSubjectTaxonomy creates the category if absent and any missing value.
// It never edits a live row: an administrator's rename stands. A soft-deleted
// value is restored (deleted_at cleared), not duplicated.
func platformSeedSubjectTaxonomy(tx *gorm.DB) (bool, error) {
	var cat models.LookupCategory
	res := tx.Unscoped().Where("code = ?", platformSubjectTaxonomyCode).Limit(1).Find(&cat)
	if res.Error != nil {
		return false, fmt.Errorf("look up category %q: %w", platformSubjectTaxonomyCode, res.Error)
	}
	if res.RowsAffected == 0 {
		cat = models.LookupCategory{
			Code:        platformSubjectTaxonomyCode,
			Name:        "EO subject taxonomy",
			NameAr:      "تصنيف موضوعات المكتب التنفيذي",
			Description: platformSubjectTaxonomyDescription,
			IsSystem:    true,
			IsActive:    true,
			FieldType:   "select",
		}
		if err := tx.Create(&cat).Error; err != nil {
			return false, fmt.Errorf("create category %q: %w", platformSubjectTaxonomyCode, err)
		}
	}
	for i, v := range platformSubjectTaxonomyValues {
		var existing []models.LookupValue
		if err := tx.Unscoped().Where("category_id = ? AND code = ?", cat.ID, v.code).
			Find(&existing).Error; err != nil {
			return false, fmt.Errorf("check value %q: %w", v.code, err)
		}
		live := false
		for _, e := range existing {
			if !e.DeletedAt.Valid {
				live = true
			}
		}
		if live {
			continue
		}
		if len(existing) > 0 {
			if err := tx.Unscoped().Model(&models.LookupValue{}).Where("id = ?", existing[0].ID).
				Update("deleted_at", nil).Error; err != nil {
				return false, fmt.Errorf("restore value %q: %w", v.code, err)
			}
			continue
		}
		lv := models.LookupValue{CategoryID: cat.ID, Code: v.code, Name: v.name, NameAr: v.nameAr,
			SortOrder: i + 1, IsActive: true}
		if err := tx.Create(&lv).Error; err != nil {
			return false, fmt.Errorf("create value %q: %w", v.code, err)
		}
	}
	return true, nil
}

// ── Task B5 (remediation): the process roles can read their registers ───────
//
// Measured before this task: head_of_office, public_relations, protocol,
// department_user and escalation_manager held eo:view, eo:update and
// eo:transition and NOT ONE per-type code, so each could open a register and
// read no row of it (the server requires the module code AND the per-type
// code). platform_admin held eo:types:manage and no workflows:view, so the type
// designer's workflow tab met an open gate with a disabled picker.

const (
	// PERMANENT identifiers; never rename or reuse (see platformPilotStep).
	platformGrantWorkflowsViewStepKey         = "grant_workflows_view_to_platform_admin"
	platformGrantProcessRoleRegistersStepKey  = "grant_process_role_registers"
	platformGrantHeadOfOfficeOversightStepKey = "grant_head_of_office_oversight"
)

// platformAdminRoleCode is the role that configures the platform.
const platformAdminRoleCode = "platform_admin"

// platformRolesDeliberatelyWithoutTypeCodes are the roles that hold an Platform module
// permission and NO per-type record code BY DECISION, not by oversight.
//
// Platform ADMINISTRATOR GETS NO PER-TYPE RECORD CODES, ON PURPOSE. It configures
// the platform (types, fields, workflow association); it does not need to
// read the Executive Office's correspondence, and handing it every register
// would give the person who designs the forms sight of the records. That its
// per-type count is zero looks exactly like the defect this task fixed for
// five other roles. It is not one. Do not "fix" it: decided with the client.
var platformRolesDeliberatelyWithoutTypeCodes = map[string]bool{platformAdminRoleCode: true}

// platformRegisterGrant is one role's reach into the registers: the type keys it may
// VIEW and the (sub)set it may UPDATE. `create` is granted to nobody here: none
// of these roles holds the module-level eo:create, so a per-type create code
// would be inert and would only suggest an ability they do not have.
type platformRegisterGrant struct {
	roleCode string
	view     []string
	update   []string
}

// platformPilotRegisterKeys is the eleven concrete pilot registers, in one place so the
// oversight role's "all of them" is a list and not a claim.
var platformPilotRegisterKeys = []string{
	"platform_directive", "platform_execution_plan", "platform_execution_plan_stage", "platform_assignment",
	"platform_draft_decision_study", "platform_objection", "platform_decision_record",
	"platform_incoming_correspondence", "platform_referral", "platform_outgoing_reply", "platform_task",
}

// platformHeadOfOfficeRegisterKeys is every pilot register: the oversight role reads
// all eleven, Referral included, since 2026-11-25. A register added to this
// list reaches the role ONLY ON A FRESH DATABASE: the step that applies it is
// one-shot and has already run on every booted database, so a register added
// later needs its own new grant step there, exactly as the Referral view did
// (platformGrantHeadOfOfficeOversight). Editing this list does not propagate.
var platformHeadOfOfficeRegisterKeys = platformPilotRegisterKeys

// platformProcessRoleRegisters is the PROVISIONAL mapping from the pilot's three
// processes (EO-DIR, EO-DRF, EO-COM in docs/superpowers/specs/eo-field-matrix.md)
// to the registers each process role touches. It goes to the client for
// sign-off; a correction is an edit to this table, applied on a database that
// has already booted by a new step, never by editing history.
//
//   - head_of_office: oversight, so VIEW on all eleven and update on none.
//     The matrix gives the Head of Office an approval only in EO-MED
//     (outside the pilot); this is an invention, disclosed as such.
//     platform_referral WAS withheld (Plan 5) because row-level visibility admits a
//     referral only to an admin, its creator, or a caller whose bodies match
//     visible_to, and Head of Office has no body: the view code could never
//     return a row. DECIDED BY THE CLIENT 2026-11-25: oversight DOES bypass
//     body-scoping. That is the explicit permission
//     models.PlatformPermissionViewAllBodies (eo:records:view_all_bodies), which
//     applyPlatformRecordVisibility honours; it COMPOSES with the per-type codes and
//     grants no register by itself. The permission and the restored
//     eo:platform_referral:view are granted by platformGrantHeadOfOfficeOversight, a
//     separate one-shot step, because the step that applies this table has
//     already run on every booted database.
//   - escalation_manager: EO-DIR's escalation ladder (+3/+7/+14 days) acts on
//     directives, their plans, assignments and tasks.
//   - department_user: the executing bodies. Assignments (owner, completion,
//     evidence), referrals (the body's view is submitted on its Referral) and
//     tasks; plan stages are read-only context for an assignment's from_stage.
//   - public_relations: Task (view+update) and Incoming Correspondence VIEW
//     ONLY. The correspondence grant is an INFERENCE WITH NO MATRIX SUPPORT:
//     `intake_route` ("Public relations") appears only under EO-MED Media
//     Appearance, outside the pilot, and EO-COM's Incoming Correspondence has
//     no such field. It is therefore read-only: a write on the Office's
//     letter register must not ship as a default on a misread. OPEN CLIENT
//     QUESTION: should Public Relations see, or edit, Incoming Correspondence?
//   - protocol: no pilot process is Protocol's (EO-VIS is outside the pilot);
//     it holds the universal Task, which is what EO-VIS raises for it.
var platformProcessRoleRegisters = []platformRegisterGrant{
	{roleCode: "head_of_office", view: platformHeadOfOfficeRegisterKeys},
	{roleCode: "escalation_manager",
		view:   []string{"platform_directive", "platform_execution_plan", "platform_assignment", "platform_task"},
		update: []string{"platform_directive", "platform_execution_plan", "platform_assignment", "platform_task"}},
	{roleCode: "department_user",
		view:   []string{"platform_assignment", "platform_referral", "platform_task", "platform_execution_plan_stage"},
		update: []string{"platform_assignment", "platform_referral", "platform_task"}},
	{roleCode: "public_relations",
		view:   []string{"platform_incoming_correspondence", "platform_task"},
		update: []string{"platform_task"}},
	{roleCode: "protocol",
		view:   []string{"platform_task"},
		update: []string{"platform_task"}},
}

// platformGrantWorkflowsViewToPlatformAdmin gives platform_admin workflows:view, which is what
// makes the type designer's workflow tab usable for the persona it was built
// for. The role and the permission are both created by Seed before the Platform
// seed runs; if either is absent (a database that predates them, a role an
// administrator deleted) the step grants nothing and returns done=false so it
// is asked again, rather than recording a grant that never happened.
func platformGrantWorkflowsViewToPlatformAdmin(tx *gorm.DB) (bool, error) {
	var role models.Role
	if err := tx.Where("code = ?", platformAdminRoleCode).First(&role).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			log.Printf("EO pilot: role %q not found; workflows:view was not granted and will be retried on the next boot", platformAdminRoleCode)
			return false, nil
		}
		return false, fmt.Errorf("read role %q: %w", platformAdminRoleCode, err)
	}
	var perm models.Permission
	if err := tx.Where("code = ?", "workflows:view").First(&perm).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			log.Printf("EO pilot: permission workflows:view not found; it was not granted to %q and will be retried on the next boot", platformAdminRoleCode)
			return false, nil
		}
		return false, fmt.Errorf("read permission workflows:view: %w", err)
	}
	if err := tx.Model(&role).Association("Permissions").Append(&perm); err != nil {
		return false, fmt.Errorf("grant workflows:view to %q: %w", platformAdminRoleCode, err)
	}
	return true, nil
}

// platformGrantProcessRoleRegisters applies platformProcessRoleRegisters. ALL-OR-NOTHING:
// if any named role is missing it grants to none and returns done=false (and
// says so). Consequence, stated plainly: while a role is missing nothing is
// recorded, and when it reappears the step appends to ALL five roles, so a
// grant an administrator revoked in the meantime from the others IS
// reinstated. This needs a database whose roles were absent at boot (Seed
// recreates them before this runs, so in practice a fresh or test database).
// A type's code that is absent or deleted is skipped and named: a deleted
// permission is not one to hand out. The append is idempotent (the join table
// is keyed on the pair).
//
// A record type added AFTER this step ran is not granted to these roles: who
// else sees a new register is a decision, and the boot report says which
// roles hold no code at all.
func platformGrantProcessRoleRegisters(tx *gorm.DB) (bool, error) {
	roles := make(map[string]models.Role, len(platformProcessRoleRegisters))
	for _, g := range platformProcessRoleRegisters {
		var role models.Role
		if err := tx.Where("code = ?", g.roleCode).First(&role).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				log.Printf("EO pilot: role %q not found; the register grants were NOT applied to any role and will be retried on the next boot", g.roleCode)
				return false, nil
			}
			return false, fmt.Errorf("read role %q: %w", g.roleCode, err)
		}
		roles[g.roleCode] = role
	}
	for _, g := range platformProcessRoleRegisters {
		var codes []string
		for _, k := range g.view {
			codes = append(codes, models.PlatformTypePermissionCode(k, models.PlatformTypePermissionView))
		}
		for _, k := range g.update {
			codes = append(codes, models.PlatformTypePermissionCode(k, models.PlatformTypePermissionUpdate))
		}
		var perms []models.Permission
		if err := tx.Where("code IN ?", codes).Find(&perms).Error; err != nil {
			return false, fmt.Errorf("read the per-type permissions for %q: %w", g.roleCode, err)
		}
		if len(perms) != len(codes) {
			have := map[string]bool{}
			for _, p := range perms {
				have[p.Code] = true
			}
			for _, c := range codes {
				if !have[c] {
					log.Printf("EO pilot: per-type permission %q has no live row; not granted to %q", c, g.roleCode)
				}
			}
		}
		if len(perms) == 0 {
			continue
		}
		role := roles[g.roleCode]
		if err := tx.Model(&role).Association("Permissions").Append(perms); err != nil {
			return false, fmt.Errorf("grant the registers to %q: %w", g.roleCode, err)
		}
	}
	return true, nil
}

// platformHeadOfOfficeRoleCode is the oversight role.
const platformHeadOfOfficeRoleCode = "head_of_office"

// platformGrantHeadOfOfficeOversight grants Head of Office the oversight permission
// (models.PlatformPermissionViewAllBodies) together with eo:platform_referral:view, so
// that the role holds all eleven registers AND can read the one whose records
// are body-scoped. The two go together: the view code alone shows nothing, the
// permission alone grants no register.
//
// ONE-SHOT and ALL-OR-NOTHING, like platformGrantProcessRoleRegisters: a missing
// role or permission grants nothing and returns done=false so it is asked
// again. Append is idempotent, so on a fresh database, where the step above
// has already granted the referral view, it adds only the oversight code.
func platformGrantHeadOfOfficeOversight(tx *gorm.DB) (bool, error) {
	var role models.Role
	if err := tx.Where("code = ?", platformHeadOfOfficeRoleCode).First(&role).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			log.Printf("EO pilot: role %q not found; the oversight grant was NOT applied and will be retried on the next boot", platformHeadOfOfficeRoleCode)
			return false, nil
		}
		return false, fmt.Errorf("read role %q: %w", platformHeadOfOfficeRoleCode, err)
	}
	codes := []string{
		models.PlatformPermissionViewAllBodies,
		models.PlatformTypePermissionCode(platformReferralTypeKey, models.PlatformTypePermissionView),
	}
	var perms []models.Permission
	if err := tx.Where("code IN ?", codes).Find(&perms).Error; err != nil {
		return false, fmt.Errorf("read the oversight permissions: %w", err)
	}
	if len(perms) != len(codes) {
		have := map[string]bool{}
		for _, p := range perms {
			have[p.Code] = true
		}
		for _, c := range codes {
			if !have[c] {
				log.Printf("EO pilot: permission %q has no live row; the oversight grant to %q was NOT applied and will be retried on the next boot", c, platformHeadOfOfficeRoleCode)
			}
		}
		return false, nil
	}
	if err := tx.Model(&role).Association("Permissions").Append(perms); err != nil {
		return false, fmt.Errorf("grant the oversight permissions to %q: %w", platformHeadOfOfficeRoleCode, err)
	}
	return true, nil
}
