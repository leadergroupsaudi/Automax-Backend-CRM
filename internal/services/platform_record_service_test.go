package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/automax/backend/internal/config"
	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/automax/backend/internal/services/platformformula"
	"github.com/automax/backend/internal/storage"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// ── fakes ───────────────────────────────────────────────────────────────────
// Each embeds the repository interface and overrides only what the pipeline
// calls, so a method the service starts using shows up as a nil-pointer panic
// in the test rather than as a silent zero value.

type platformSvcRecordRepo struct {
	repository.PlatformRecordRepository
	stored   map[uuid.UUID]*models.PlatformRecord
	children map[uuid.UUID][]models.PlatformRecord
	entered  map[uuid.UUID]bool

	created      []models.PlatformRecord
	updated      []models.PlatformRecord
	createdLinks []models.PlatformRecordLink
	history      []models.PlatformRecordHistory
	// txTimers is the timer repository Transaction hands its closure; nil
	// unless a test wires SLA clocks.
	txTimers repository.PlatformTimerRepository
	// txTypes is the record-type repository Transaction hands its closure.
	// Update's derived step builds its dependency loader from it, as Execute
	// does, so the fixture wires it to the same type repository the service
	// holds.
	txTypes repository.PlatformRecordTypeRepository
	// txRecords is the record repository Transaction hands its closure. Nil
	// means the fake itself; a test that must tell a transaction-bound read
	// from a pooled one sets a distinct object here.
	txRecords repository.PlatformRecordRepository
	// lockCalls counts LockForUpdate. Update must take the row lock, not
	// merely open a transaction: a transaction alone does not serialise two
	// concurrent edits under READ COMMITTED.
	lockCalls int
	// onLock runs just after LockForUpdate finds the row and just before it
	// is handed back, standing in for another transaction's committed edit
	// landing between the service's pre-read and the lock.
	onLock func(stored *models.PlatformRecord)
	// historyErr fails CreateHistory, to test what a failed create leaves.
	historyErr error
	// historyErrFrom limits historyErr to that call onwards (1-based; 0 means
	// every call), so a test can fail the SECOND history row a create writes
	// while letting the first through.
	historyErrFrom int
	historyCalls   int
	// inTx is true for as long as Transaction's closure is running, so a test
	// can tell whether something the pipeline did happened while a database
	// connection was held.
	inTx bool
}

func platformNewSvcRecordRepo() *platformSvcRecordRepo {
	return &platformSvcRecordRepo{stored: map[uuid.UUID]*models.PlatformRecord{}}
}

func (f *platformSvcRecordRepo) Create(_ context.Context, rec *models.PlatformRecord) error {
	f.created = append(f.created, *rec)
	f.stored[rec.ID] = rec
	return nil
}

func (f *platformSvcRecordRepo) Update(_ context.Context, rec *models.PlatformRecord) error {
	f.updated = append(f.updated, *rec)
	f.stored[rec.ID] = rec
	return nil
}

func (f *platformSvcRecordRepo) GetByID(_ context.Context, id, recordTypeID uuid.UUID) (*models.PlatformRecord, error) {
	rec, ok := f.stored[id]
	if !ok || rec.RecordTypeID != recordTypeID {
		return nil, nil
	}
	return rec, nil
}

func (f *platformSvcRecordRepo) GetAnyByID(_ context.Context, id uuid.UUID) (*models.PlatformRecord, error) {
	return f.stored[id], nil
}

// LockForUpdate stands in for SELECT … FOR UPDATE. It answers like GetByID and
// counts the call: the fake cannot simulate a lock, but it CAN prove the
// pipeline asks for one.
func (f *platformSvcRecordRepo) LockForUpdate(_ context.Context, id, recordTypeID uuid.UUID) (*models.PlatformRecord, error) {
	f.lockCalls++
	if f.onLock != nil {
		if rec, ok := f.stored[id]; ok {
			f.onLock(rec)
		} else {
			f.onLock(nil)
		}
	}
	rec, ok := f.stored[id]
	if !ok || rec.RecordTypeID != recordTypeID {
		return nil, nil
	}
	return rec, nil
}

func (f *platformSvcRecordRepo) Children(_ context.Context, parentID uuid.UUID, recordTypeID *uuid.UUID) ([]models.PlatformRecord, error) {
	var out []models.PlatformRecord
	for _, c := range f.children[parentID] {
		if recordTypeID == nil || c.RecordTypeID == *recordTypeID {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *platformSvcRecordRepo) RecordsOfType(_ context.Context, recordTypeID uuid.UUID) ([]models.PlatformRecord, error) {
	var out []models.PlatformRecord
	for _, rec := range f.stored {
		if rec.RecordTypeID == recordTypeID {
			out = append(out, *rec)
		}
	}
	return out, nil
}

func (f *platformSvcRecordRepo) CreateLink(_ context.Context, link *models.PlatformRecordLink) error {
	f.createdLinks = append(f.createdLinks, *link)
	return nil
}

// LinksFrom answers for the record being created, which has none yet; the
// pipeline asks so that the cardinality rule holds wherever it is reused.
func (f *platformSvcRecordRepo) LinksFrom(_ context.Context, _ uuid.UUID) ([]models.PlatformRecordLink, error) {
	return nil, nil
}

func (f *platformSvcRecordRepo) CreateHistory(_ context.Context, entry *models.PlatformRecordHistory) error {
	f.historyCalls++
	if f.historyErr != nil && f.historyCalls >= f.historyErrFrom {
		return f.historyErr
	}
	f.history = append(f.history, *entry)
	return nil
}

func (f *platformSvcRecordRepo) EnteredStateIDs(_ context.Context, _, _ uuid.UUID) (map[uuid.UUID]bool, error) {
	return f.entered, nil
}

func (f *platformSvcRecordRepo) Transaction(_ context.Context, fn func(repository.PlatformRecordRepository, repository.PlatformRecordTypeRepository, repository.PlatformTimerRepository) error) error {
	records := repository.PlatformRecordRepository(f)
	if f.txRecords != nil {
		records = f.txRecords
	}
	f.inTx = true
	defer func() { f.inTx = false }()
	return fn(records, f.txTypes, f.txTimers)
}

type platformSvcTypeRepo struct {
	repository.PlatformRecordTypeRepository
	types     map[uuid.UUID]*models.PlatformRecordType
	defs      []models.PlatformFieldDef
	linkTypes map[string]*models.PlatformLinkType
}

func (f *platformSvcTypeRepo) add(t *models.PlatformRecordType) *models.PlatformRecordType {
	if f.types == nil {
		f.types = map[uuid.UUID]*models.PlatformRecordType{}
	}
	if t.ID == uuid.Nil {
		t.ID = uuid.New()
	}
	f.types[t.ID] = t
	return t
}

func (f *platformSvcTypeRepo) GetByID(_ context.Context, id uuid.UUID) (*models.PlatformRecordType, error) {
	return f.types[id], nil
}

func (f *platformSvcTypeRepo) GetByKey(_ context.Context, key string) (*models.PlatformRecordType, error) {
	for _, t := range f.types {
		if t.Key == key {
			return t, nil
		}
	}
	return nil, nil
}

func (f *platformSvcTypeRepo) Ancestors(_ context.Context, t *models.PlatformRecordType) ([]models.PlatformRecordType, error) {
	var out []models.PlatformRecordType
	for cur := t; cur.ParentTypeID != nil; {
		parent := f.types[*cur.ParentTypeID]
		if parent == nil {
			return nil, errors.New("ancestor not found")
		}
		out = append(out, *parent)
		cur = parent
	}
	return out, nil
}

func (f *platformSvcTypeRepo) FieldDefs(_ context.Context, recordTypeIDs []uuid.UUID) ([]models.PlatformFieldDef, error) {
	want := map[uuid.UUID]bool{}
	for _, id := range recordTypeIDs {
		want[id] = true
	}
	var out []models.PlatformFieldDef
	for _, d := range f.defs {
		if want[d.RecordTypeID] {
			out = append(out, d)
		}
	}
	return out, nil
}

func (f *platformSvcTypeRepo) GetLinkTypeByKey(_ context.Context, key string) (*models.PlatformLinkType, error) {
	return f.linkTypes[key], nil
}

type platformSvcSequenceRepo struct {
	repository.PlatformSequenceRepository
	counters map[string]int
	scopes   []string
}

func (f *platformSvcSequenceRepo) NextInScope(_ context.Context, scope string) (int, error) {
	if f.counters == nil {
		f.counters = map[string]int{}
	}
	f.counters[scope]++
	f.scopes = append(f.scopes, scope)
	return f.counters[scope], nil
}

// ── fixtures ────────────────────────────────────────────────────────────────

// platformSvcFixture is one configured record type: its workflow, its fields and the
// repositories the service reads them through.
type platformSvcFixture struct {
	records   *platformSvcRecordRepo
	types     *platformSvcTypeRepo
	sequences *platformSvcSequenceRepo
	workflows *platformWorkflowFakeRepo
	svc       PlatformRecordService

	recordType *models.PlatformRecordType
	initial    models.WorkflowState
	actor      *models.User
}

func platformNewSvcFixture(t *testing.T, defs ...models.PlatformFieldDef) *platformSvcFixture {
	t.Helper()
	f := &platformSvcFixture{
		records:   platformNewSvcRecordRepo(),
		types:     &platformSvcTypeRepo{linkTypes: map[string]*models.PlatformLinkType{}},
		sequences: &platformSvcSequenceRepo{},
		actor:     &models.User{ID: uuid.New(), Username: "eo.officer"},
	}
	f.recordType = f.types.add(&models.PlatformRecordType{
		Key: "platform_directive", Name: "Directive", IsActive: true,
		ReferencePrefix: "EO-DIR", ReferenceMode: models.PlatformReferenceModeOwn,
		ReferencePattern: "EO-DIR-YYYY-NNN",
	})
	f.initial = models.WorkflowState{ID: uuid.New(), Code: "draft", StateType: "initial"}
	wf := platformWfBound("eo-directive", &f.recordType.ID, "incident")
	wf.States = []models.WorkflowState{f.initial, {ID: uuid.New(), Code: "closed", StateType: "terminal"}}
	f.workflows = &platformWorkflowFakeRepo{workflows: []models.Workflow{wf}}

	defs = append(platformSvcInheritedFields(), defs...)
	for i := range defs {
		if defs[i].RecordTypeID == uuid.Nil {
			defs[i].RecordTypeID = f.recordType.ID
		}
	}
	f.types.defs = defs
	f.records.txTypes = f.types
	f.svc = NewPlatformRecordService(f.records, f.types, f.sequences, f.workflows)
	return f
}

// platformSvcInheritedFields stands in for the inherited, column-backed definitions
// the base type carries (Task 20 seeds the full 17). Every key a request may
// submit needs one: a key no effective field defines is rejected.
func platformSvcInheritedFields() []models.PlatformFieldDef {
	out := []models.PlatformFieldDef{platformSvcField("subject_ar", models.PlatformRequiredAlways)}
	for _, key := range []string{"subject_en", "priority", "sensitivity", "source", "change_reason"} {
		out = append(out, platformSvcField(key, models.PlatformRequiredNever))
	}
	due := platformSvcField("due_date", models.PlatformRequiredNever)
	due.Kind = models.PlatformKindDate
	return append(out, due)
}

// platformSvcField is a plain user-entered field definition.
func platformSvcField(key string, requiredMode string) models.PlatformFieldDef {
	return models.PlatformFieldDef{
		ID: uuid.New(), Key: key, Label: key, Kind: models.PlatformKindText,
		Provenance: models.PlatformProvenanceUser, RequiredMode: requiredMode,
	}
}

func platformSvcValues(t *testing.T, raw datatypes.JSON) map[string]any {
	t.Helper()
	out := map[string]any{}
	if len(raw) == 0 {
		return out
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode values %s: %v", raw, err)
	}
	return out
}

func platformSvcFieldErrors(t *testing.T, err error) map[string]string {
	t.Helper()
	var ve *PlatformValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("error = %v (%T), want an *PlatformValidationError", err, err)
	}
	return ve.Fields
}

// ── create ──────────────────────────────────────────────────────────────────

func TestCreateAssignsReferenceAndInitialState(t *testing.T) {
	f := platformNewSvcFixture(t)
	year := time.Now().Year()

	rec, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
		RecordTypeID: f.recordType.ID,
		Values:       map[string]any{"subject_ar": "توجيه", "priority": "high"},
	}, f.actor)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	wantRef := "EO-DIR-" + strconv.Itoa(year) + "-001"
	if rec.Reference != wantRef {
		t.Errorf("reference = %q, want %q", rec.Reference, wantRef)
	}
	if rec.StateID == nil || *rec.StateID != f.initial.ID {
		t.Errorf("state_id = %v, want the workflow's initial state %s", rec.StateID, f.initial.ID)
	}
	if rec.CreatedByID != f.actor.ID {
		t.Errorf("created_by_id = %s, want the actor %s", rec.CreatedByID, f.actor.ID)
	}
	// The inherited fields are columns, not values keys.
	if rec.SubjectAr != "توجيه" || rec.Priority != "high" {
		t.Errorf("subject_ar = %q, priority = %q, want them written to their columns", rec.SubjectAr, rec.Priority)
	}
	if v := platformSvcValues(t, rec.Values); len(v) != 0 {
		t.Errorf("values jsonb = %v, want the column-backed fields to stay out of it", v)
	}

	if len(f.records.created) != 1 {
		t.Fatalf("records created = %d, want 1", len(f.records.created))
	}
	saved := f.records.created[0]
	if saved.Reference != wantRef || saved.StateID == nil {
		t.Errorf("persisted record = %+v, want the reference and state assigned before the insert", saved)
	}
	// The sequence is drawn from the pattern's own-sequence scope, keyed by year.
	wantScope, err := PlatformSequenceScope("EO-DIR-YYYY-NNN", "", year)
	if err != nil {
		t.Fatalf("scope: %v", err)
	}
	if len(f.sequences.scopes) != 1 || f.sequences.scopes[0] != wantScope {
		t.Errorf("sequence scopes = %v, want [%s]", f.sequences.scopes, wantScope)
	}
	// Entering the initial state is a transition like any other: without the
	// history row, "has this record ever been in state X" can never answer
	// yes for the state every record starts in.
	if len(f.records.history) != 1 {
		t.Fatalf("history rows = %d, want 1 for the creation", len(f.records.history))
	}
	h := f.records.history[0]
	if h.RecordID != rec.ID || h.RecordTypeID != rec.RecordTypeID {
		t.Errorf("history row points at %s/%s, want %s/%s", h.RecordID, h.RecordTypeID, rec.ID, rec.RecordTypeID)
	}
	if h.ToStateID == nil || *h.ToStateID != f.initial.ID || h.FromStateID != nil {
		t.Errorf("history transition = %v -> %v, want nil -> %s", h.FromStateID, h.ToStateID, f.initial.ID)
	}
	if h.PerformedByID == nil || *h.PerformedByID != f.actor.ID {
		t.Errorf("history performed_by = %v, want the actor %s", h.PerformedByID, f.actor.ID)
	}
}

func TestCreateRejectsMissingRequiredField(t *testing.T) {
	f := platformNewSvcFixture(t,
		platformSvcField("justification", models.PlatformRequiredAlways),
		platformSvcField("note", models.PlatformRequiredNever),
	)

	_, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
		RecordTypeID: f.recordType.ID,
		Values:       map[string]any{"subject_ar": "توجيه", "note": "fyi"},
	}, f.actor)
	if err == nil {
		t.Fatalf("create with a missing required field succeeded, want a validation error")
	}
	fields := platformSvcFieldErrors(t, err)
	if _, ok := fields["justification"]; !ok {
		t.Errorf("error fields = %v, want the map keyed by the field key %q", fields, "justification")
	}
	if _, ok := fields["subject_ar"]; ok {
		t.Errorf("error fields = %v, want nothing for the field that was supplied", fields)
	}
	// Nothing is written and no number is burned on an invalid payload.
	if len(f.records.created) != 0 || len(f.records.history) != 0 {
		t.Errorf("records = %d, history = %d, want nothing persisted", len(f.records.created), len(f.records.history))
	}
	if len(f.sequences.scopes) != 0 {
		t.Errorf("sequence drawn %v, want none before the payload is known to be valid", f.sequences.scopes)
	}
}

func TestCreateRunsDerivedFieldsBeforePersisting(t *testing.T) {
	f := platformNewSvcFixture(t,
		models.PlatformFieldDef{
			ID: uuid.New(), Key: "weeks", Label: "Weeks", Kind: models.PlatformKindNumber,
			Provenance: models.PlatformProvenanceUser,
		},
		platformDerivedField("total_days", "weeks * 7", platformOwn("weeks")),
	)

	rec, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
		RecordTypeID: f.recordType.ID,
		Values:       map[string]any{"subject_ar": "توجيه", "weeks": 3},
	}, f.actor)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := platformSvcValues(t, rec.Values)["total_days"]; got != 21.0 {
		t.Errorf("total_days = %v, want 21", got)
	}
	// The value the DB received is what matters: recomputing after the insert
	// would leave the stored row stale until the next edit.
	if len(f.records.created) != 1 {
		t.Fatalf("records created = %d, want 1", len(f.records.created))
	}
	if got := platformSvcValues(t, f.records.created[0].Values)["total_days"]; got != 21.0 {
		t.Errorf("persisted total_days = %v, want 21 — derived fields run before the insert", got)
	}
}

func TestCreateWritesADerivedFieldIntoItsColumn(t *testing.T) {
	f := platformNewSvcFixture(t,
		models.PlatformFieldDef{
			ID: uuid.New(), Key: "visit_date", Label: "Visit date", Kind: models.PlatformKindDate,
			Provenance: models.PlatformProvenanceUser,
		},
		platformDerivedField("due_date", "visit_date - days(2)", platformOwn("visit_date")),
	)

	rec, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
		RecordTypeID: f.recordType.ID,
		Values:       map[string]any{"subject_ar": "زيارة", "visit_date": "2026-03-10"},
	}, f.actor)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// due_date is an inherited field, so it is a column: a derived value for
	// it has to land there, not in the jsonb bag the formula read from.
	want := time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC)
	if rec.DueDate == nil || !rec.DueDate.Equal(want) {
		t.Errorf("due_date = %v, want %v in the column", rec.DueDate, want)
	}
	if v := platformSvcValues(t, rec.Values)["due_date"]; v != nil {
		t.Errorf("values[due_date] = %v, want the derived value in the column only", v)
	}
}

// platformSvcParent configures a parent record and a link type tying children to it.
func platformSvcParent(t *testing.T, f *platformSvcFixture, lt *models.PlatformLinkType, due *time.Time, sensitivity string) *models.PlatformRecord {
	t.Helper()
	parentType := f.types.add(&models.PlatformRecordType{
		Key: "platform_programme", Name: "Programme", IsActive: true,
		ReferencePrefix: "EO-PRG", ReferencePattern: "EO-PRG-YYYY-NNN",
	})
	parent := &models.PlatformRecord{
		ID: uuid.New(), RecordTypeID: parentType.ID, Reference: "EO-PRG-2026-007",
		SubjectAr: "برنامج", DueDate: due, Sensitivity: sensitivity,
	}
	f.records.stored[parent.ID] = parent
	lt.SourceTypeIDs = platformLinkTypeIDs(t, []string{f.recordType.ID.String()})
	lt.TargetTypeIDs = platformLinkTypeIDs(t, []string{parentType.ID.String()})
	f.types.linkTypes[lt.Key] = lt
	return parent
}

func TestCreateAppliesParentDerivedDeadline(t *testing.T) {
	f := platformNewSvcFixture(t)
	parentDue := time.Now().Add(30 * 24 * time.Hour).UTC()
	submitted := time.Now().Add(90 * 24 * time.Hour).UTC().Format(time.RFC3339)
	lt := &models.PlatformLinkType{
		ID: uuid.New(), Key: "covers_item", Label: "Covers",
		DeriveDeadlineFromParent: true, DeadlineOffsetDays: 7,
		Cardinality: models.PlatformCardinalityOne,
	}
	parent := platformSvcParent(t, f, lt, &parentDue, "")

	rec, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
		RecordTypeID:      f.recordType.ID,
		ParentRecordID:    &parent.ID,
		ParentLinkTypeKey: "covers_item",
		Values:            map[string]any{"subject_ar": "بند", "due_date": submitted},
	}, f.actor)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	want := parentDue.AddDate(0, 0, -7)
	if rec.DueDate == nil || !rec.DueDate.Equal(want) {
		t.Errorf("due_date = %v, want the parent's %v less the 7 day offset (%v)", rec.DueDate, parentDue, want)
	}
	if rec.ParentRecordID == nil || *rec.ParentRecordID != parent.ID {
		t.Errorf("parent_record_id = %v, want %s", rec.ParentRecordID, parent.ID)
	}
	if len(f.records.createdLinks) != 1 {
		t.Fatalf("links created = %d, want 1", len(f.records.createdLinks))
	}
	link := f.records.createdLinks[0]
	if link.FromRecordID != rec.ID || link.ToRecordID != parent.ID || link.LinkTypeKey != "covers_item" {
		t.Errorf("link = %+v, want the child linked to the parent by covers_item", link)
	}
	if link.FromRecordTypeID != rec.RecordTypeID || link.ToRecordTypeID != parent.RecordTypeID {
		t.Errorf("link types = %s -> %s, want %s -> %s: a link row carries both endpoints' record types",
			link.FromRecordTypeID, link.ToRecordTypeID, rec.RecordTypeID, parent.RecordTypeID)
	}
}

func TestCreateKeepsADerivedDeadlineThatIsAlreadyPast(t *testing.T) {
	f := platformNewSvcFixture(t)
	parentDue := time.Now().Add(3 * 24 * time.Hour).UTC()
	lt := &models.PlatformLinkType{
		ID: uuid.New(), Key: "covers_item", Label: "Covers",
		DeriveDeadlineFromParent: true, DeadlineOffsetDays: 7,
	}
	parent := platformSvcParent(t, f, lt, &parentDue, "")

	rec, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
		RecordTypeID:      f.recordType.ID,
		ParentRecordID:    &parent.ID,
		ParentLinkTypeKey: "covers_item",
		Values:            map[string]any{"subject_ar": "بند"},
	}, f.actor)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// A parent due in 3 days with a 7 day offset yields a deadline 4 days
	// ago. It is kept: the record really is late the moment it exists, and
	// clamping to today would invent a deadline the configuration does not
	// describe and hide an overdue child from the SLA sweep.
	want := parentDue.AddDate(0, 0, -7)
	if rec.DueDate == nil || !rec.DueDate.Equal(want) {
		t.Fatalf("due_date = %v, want %v — a past derived deadline is kept, not clamped", rec.DueDate, want)
	}
	if !rec.DueDate.Before(time.Now()) {
		t.Errorf("due_date = %v, want it in the past for this fixture", rec.DueDate)
	}
}

func TestCreateCascadesSensitivityFromParent(t *testing.T) {
	cases := []struct {
		name    string
		cascade bool
		want    string
	}{
		{"a confidential parent's child inherits its label", true, "confidential"},
		{"without the rule the child keeps what was submitted", false, "normal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := platformNewSvcFixture(t)
			lt := &models.PlatformLinkType{
				ID: uuid.New(), Key: "covers_item", Label: "Covers",
				CascadeSensitivity: tc.cascade,
			}
			parent := platformSvcParent(t, f, lt, nil, "confidential")

			rec, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
				RecordTypeID:      f.recordType.ID,
				ParentRecordID:    &parent.ID,
				ParentLinkTypeKey: "covers_item",
				Values:            map[string]any{"subject_ar": "بند", "sensitivity": "normal"},
			}, f.actor)
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			if rec.Sensitivity != tc.want {
				t.Errorf("sensitivity = %q, want %q", rec.Sensitivity, tc.want)
			}
		})
	}
}

func TestCreateNumbersAChildFromItsParentsReference(t *testing.T) {
	f := platformNewSvcFixture(t)
	f.recordType.ReferenceMode = models.PlatformReferenceModeParent
	f.recordType.ReferencePattern = "EO-PRG-YYYY-NNN-A#"
	lt := &models.PlatformLinkType{ID: uuid.New(), Key: "covers_item", Label: "Covers"}
	parent := platformSvcParent(t, f, lt, nil, "")

	rec, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
		RecordTypeID:      f.recordType.ID,
		ParentRecordID:    &parent.ID,
		ParentLinkTypeKey: "covers_item",
		Values:            map[string]any{"subject_ar": "بند"},
	}, f.actor)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if want := parent.Reference + "-A1"; rec.Reference != want {
		t.Errorf("reference = %q, want %q", rec.Reference, want)
	}
	// Each parent counts its own children, so the scope carries the parent's
	// reference rather than the year.
	wantScope, err := PlatformSequenceScope("EO-PRG-YYYY-NNN-A#", parent.Reference, time.Now().Year())
	if err != nil {
		t.Fatalf("scope: %v", err)
	}
	if len(f.sequences.scopes) != 1 || f.sequences.scopes[0] != wantScope {
		t.Errorf("sequence scopes = %v, want [%s]", f.sequences.scopes, wantScope)
	}
}

func TestCreateRequiresALinkTypeForAParent(t *testing.T) {
	f := platformNewSvcFixture(t)
	parentDue := time.Now().Add(30 * 24 * time.Hour).UTC()
	lt := &models.PlatformLinkType{
		ID: uuid.New(), Key: "covers_item", Label: "Covers",
		DeriveDeadlineFromParent: true, DeadlineOffsetDays: 7, CascadeSensitivity: true,
	}
	parent := platformSvcParent(t, f, lt, &parentDue, "confidential")
	submitted := time.Now().Add(90 * 24 * time.Hour).UTC().Format(time.RFC3339)

	// Omitting the link type would otherwise buy the full parent hierarchy —
	// the record counts as a child for Children, BlockingChildren and
	// ancestor derivation — with none of the link rules: the client would set
	// its own deadline and its own sensitivity label.
	_, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
		RecordTypeID:   f.recordType.ID,
		ParentRecordID: &parent.ID,
		Values:         map[string]any{"subject_ar": "بند", "due_date": submitted, "sensitivity": "normal"},
	}, f.actor)
	if err == nil {
		t.Fatalf("create under a parent with no link type succeeded, want it rejected")
	}
	if len(f.records.created) != 0 || len(f.sequences.scopes) != 0 {
		t.Errorf("records = %d, sequences = %v, want nothing written and no number burned",
			len(f.records.created), f.sequences.scopes)
	}
}

func TestCreateRejectsValuesNoFieldDefines(t *testing.T) {
	f := platformNewSvcFixture(t, platformSvcField("note", models.PlatformRequiredNever))

	// A client must not be able to pre-seed a key a capability will later
	// read as its own (an approval stamp, a quorum flag) before any
	// definition exists to guard it, nor to grow the GIN-indexed bag at will.
	_, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
		RecordTypeID: f.recordType.ID,
		Values:       map[string]any{"subject_ar": "توجيه", "note": "fine", "approval_stamp": "forged"},
	}, f.actor)
	if err == nil {
		t.Fatalf("create with an undefined key succeeded, want it rejected")
	}
	fields := platformSvcFieldErrors(t, err)
	if _, ok := fields["approval_stamp"]; !ok {
		t.Errorf("error fields = %v, want approval_stamp", fields)
	}
	if _, ok := fields["note"]; ok {
		t.Errorf("error fields = %v, want nothing for the defined key", fields)
	}
	if len(f.records.created) != 0 {
		t.Errorf("records created = %d, want 0", len(f.records.created))
	}

	// The same key is rejected on the update path.
	rec := platformSvcExisting(f, nil)
	if _, err := f.svc.Update(context.Background(), rec.ID, &models.PlatformRecordUpdateRequest{
		RecordTypeID: rec.RecordTypeID,
		Values:       map[string]any{"approval_stamp": "forged"},
	}, f.actor); err == nil {
		t.Errorf("update with an undefined key succeeded, want it rejected")
	}
}

func TestCreateRejectsUnusableRecordTypes(t *testing.T) {
	t.Run("abstract type", func(t *testing.T) {
		f := platformNewSvcFixture(t)
		f.recordType.IsAbstract = true
		_, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
			RecordTypeID: f.recordType.ID,
		}, f.actor)
		if err == nil {
			t.Fatalf("create of an abstract type succeeded, want an error")
		}
		if len(f.records.created) != 0 {
			t.Errorf("records created = %d, want 0", len(f.records.created))
		}
	})
	t.Run("unknown type", func(t *testing.T) {
		f := platformNewSvcFixture(t)
		_, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
			RecordTypeID: uuid.New(),
		}, f.actor)
		if err == nil {
			t.Fatalf("create of an unconfigured type succeeded, want an error")
		}
	})
	t.Run("no actor", func(t *testing.T) {
		f := platformNewSvcFixture(t)
		_, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
			RecordTypeID: f.recordType.ID,
		}, nil)
		if err == nil {
			t.Fatalf("create without an actor succeeded, want an error: created_by is NOT NULL")
		}
	})
}

// ── update ──────────────────────────────────────────────────────────────────

// platformSvcExisting puts a saved record in the fixture's repository.
func platformSvcExisting(f *platformSvcFixture, apply func(*models.PlatformRecord)) *models.PlatformRecord {
	state := uuid.New()
	rec := &models.PlatformRecord{
		ID: uuid.New(), RecordTypeID: f.recordType.ID, Reference: "EO-DIR-2026-001",
		SubjectAr: "توجيه", Priority: "high", StateID: &state,
		CreatedByID: f.actor.ID, Values: datatypes.JSON([]byte(`{"note":"original"}`)),
	}
	if apply != nil {
		apply(rec)
	}
	f.records.stored[rec.ID] = rec
	return rec
}

func TestUpdateValidatesAgainstColumnsAndJSONBTogether(t *testing.T) {
	t.Run("a stored column satisfies a required field a partial edit does not mention", func(t *testing.T) {
		f := platformNewSvcFixture(t,
			platformSvcField("note", models.PlatformRequiredNever),
			platformSvcField("remark", models.PlatformRequiredNever),
		)
		rec := platformSvcExisting(f, nil)

		got, err := f.svc.Update(context.Background(), rec.ID, &models.PlatformRecordUpdateRequest{
			RecordTypeID: rec.RecordTypeID,
			Values:       map[string]any{"remark": "added"},
		}, f.actor)
		if err != nil {
			t.Fatalf("update: %v — subject_ar is a column, and reading only the values jsonb makes it look empty", err)
		}
		if got.SubjectAr != "توجيه" {
			t.Errorf("subject_ar = %q, want it untouched", got.SubjectAr)
		}
		values := platformSvcValues(t, got.Values)
		if values["note"] != "original" || values["remark"] != "added" {
			t.Errorf("values = %v, want the untouched key kept and the new one merged", values)
		}
		if len(f.records.updated) != 1 {
			t.Fatalf("updates persisted = %d, want 1", len(f.records.updated))
		}
	})

	t.Run("an empty stored column still fails the required check", func(t *testing.T) {
		f := platformNewSvcFixture(t,
			platformSvcField("remark", models.PlatformRequiredNever),
		)
		rec := platformSvcExisting(f, func(r *models.PlatformRecord) { r.SubjectAr = "" })

		_, err := f.svc.Update(context.Background(), rec.ID, &models.PlatformRecordUpdateRequest{
			RecordTypeID: rec.RecordTypeID,
			Values:       map[string]any{"remark": "added"},
		}, f.actor)
		if err == nil {
			t.Fatalf("update of a record missing a required column succeeded, want a validation error")
		}
		if _, ok := platformSvcFieldErrors(t, err)["subject_ar"]; !ok {
			t.Errorf("error fields = %v, want subject_ar", platformSvcFieldErrors(t, err))
		}
		if len(f.records.updated) != 0 {
			t.Errorf("updates persisted = %d, want 0", len(f.records.updated))
		}
	})

	t.Run("a column value is written to its column, not into the values bag", func(t *testing.T) {
		f := platformNewSvcFixture(t)
		rec := platformSvcExisting(f, nil)
		due := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)

		got, err := f.svc.Update(context.Background(), rec.ID, &models.PlatformRecordUpdateRequest{
			RecordTypeID: rec.RecordTypeID,
			Values: map[string]any{
				"subject_ar": "توجيه معدل",
				"due_date":   due.Format(time.RFC3339),
			},
		}, f.actor)
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		if got.SubjectAr != "توجيه معدل" {
			t.Errorf("subject_ar = %q, want the edit", got.SubjectAr)
		}
		if got.DueDate == nil || !got.DueDate.Equal(due) {
			t.Errorf("due_date = %v, want %v parsed into the column", got.DueDate, due)
		}
		if v := platformSvcValues(t, got.Values); v["subject_ar"] != nil || v["due_date"] != nil {
			t.Errorf("values = %v, want the column-backed keys to stay out of the jsonb bag", v)
		}
	})

	t.Run("an unparseable column value is a field error, not a panic", func(t *testing.T) {
		f := platformNewSvcFixture(t)
		rec := platformSvcExisting(f, nil)

		_, err := f.svc.Update(context.Background(), rec.ID, &models.PlatformRecordUpdateRequest{
			RecordTypeID: rec.RecordTypeID,
			Values:       map[string]any{"due_date": "next tuesday"},
		}, f.actor)
		if err == nil {
			t.Fatalf("update with an unparseable date succeeded, want a validation error")
		}
		if _, ok := platformSvcFieldErrors(t, err)["due_date"]; !ok {
			t.Errorf("error fields = %v, want due_date", platformSvcFieldErrors(t, err))
		}
	})
}

func TestUpdateLocksAFieldTheRecordHasEverEntered(t *testing.T) {
	locked := uuid.New()
	newField := func(lockAfter uuid.UUID) models.PlatformFieldDef {
		d := platformSvcField("budget", models.PlatformRequiredNever)
		d.IsLockedAfterStateID = &lockAfter
		return d
	}
	f := platformNewSvcFixture(t, newField(locked))
	// The record is NOT in the locking state now — it returned to an earlier
	// one — but its history says it has been there. Asking rec.StateID would
	// answer no and let the edit through.
	rec := platformSvcExisting(f, func(r *models.PlatformRecord) {
		r.Values = datatypes.JSON([]byte(`{"note":"original","budget":"1000"}`))
	})
	f.records.entered = map[uuid.UUID]bool{locked: true}

	_, err := f.svc.Update(context.Background(), rec.ID, &models.PlatformRecordUpdateRequest{
		RecordTypeID: rec.RecordTypeID,
		Values:       map[string]any{"budget": "2000"},
	}, f.actor)
	if err == nil {
		t.Fatalf("edit of a locked field succeeded, want it rejected")
	}
	if _, ok := platformSvcFieldErrors(t, err)["budget"]; !ok {
		t.Errorf("error fields = %v, want budget", platformSvcFieldErrors(t, err))
	}

	// Re-submitting the stored value unchanged is allowed, so a client can
	// echo the whole form.
	if _, err := f.svc.Update(context.Background(), rec.ID, &models.PlatformRecordUpdateRequest{
		RecordTypeID: rec.RecordTypeID,
		Values:       map[string]any{"budget": "1000"},
	}, f.actor); err != nil {
		t.Errorf("re-submitting the locked field unchanged: %v, want it accepted", err)
	}
}

func TestUpdateRecomputesDerivedAcrossChildrenAndAncestors(t *testing.T) {
	f := platformNewSvcFixture(t,
		platformSvcField("note", models.PlatformRequiredNever),
		platformDerivedField("total_weeks", "children_platform_stage_sum_weeks", []map[string]any{
			{"scope": "child", "type": "platform_stage", "field": "weeks", "aggregates": []string{"sum"}},
		}),
		platformDerivedField("programme_subject", "ancestor_platform_programme_headline", []map[string]any{
			{"scope": "ancestor", "type": "platform_programme", "field": "headline"},
		}),
	)
	stageType := f.types.add(&models.PlatformRecordType{Key: "platform_stage", Name: "Stage", IsActive: true})
	programmeType := f.types.add(&models.PlatformRecordType{Key: "platform_programme", Name: "Programme", IsActive: true})

	programme := &models.PlatformRecord{
		ID: uuid.New(), RecordTypeID: programmeType.ID, Reference: "EO-PRG-2026-007",
		Values: datatypes.JSON([]byte(`{"headline":"national programme"}`)),
	}
	f.records.stored[programme.ID] = programme
	rec := platformSvcExisting(f, func(r *models.PlatformRecord) { r.ParentRecordID = &programme.ID })
	f.records.children = map[uuid.UUID][]models.PlatformRecord{
		rec.ID: {
			{ID: uuid.New(), RecordTypeID: stageType.ID, Values: datatypes.JSON([]byte(`{"weeks":2}`))},
			{ID: uuid.New(), RecordTypeID: stageType.ID, Values: datatypes.JSON([]byte(`{"weeks":5}`))},
			// A child of another type must not be aggregated.
			{ID: uuid.New(), RecordTypeID: programmeType.ID, Values: datatypes.JSON([]byte(`{"weeks":100}`))},
		},
	}

	got, err := f.svc.Update(context.Background(), rec.ID, &models.PlatformRecordUpdateRequest{
		RecordTypeID: rec.RecordTypeID,
		Values:       map[string]any{"note": "touched"},
	}, f.actor)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	values := platformSvcValues(t, got.Values)
	if values["total_weeks"] != 7.0 {
		t.Errorf("total_weeks = %v, want 7: the dependency loader maps the record type KEY to its id before asking the repository", values["total_weeks"])
	}
	if values["programme_subject"] != "national programme" {
		t.Errorf("programme_subject = %v, want the nearest ancestor of type platform_programme", values["programme_subject"])
	}
}

func TestUpdateDerivesFromInheritedColumns(t *testing.T) {
	f := platformNewSvcFixture(t,
		platformSvcField("note", models.PlatformRequiredNever),
		platformDerivedField("reminder_date", "due_date - days(1)", platformOwn("due_date")),
		platformDerivedField("letter_deadline", "ancestor_platform_programme_due_date - days(3)", []map[string]any{
			{"scope": "ancestor", "type": "platform_programme", "field": "due_date"},
		}),
	)
	programmeType := f.types.add(&models.PlatformRecordType{Key: "platform_programme", Name: "Programme", IsActive: true})
	programmeDue := time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC)
	programme := &models.PlatformRecord{
		ID: uuid.New(), RecordTypeID: programmeType.ID, Reference: "EO-PRG-2026-007",
		DueDate: &programmeDue,
	}
	f.records.stored[programme.ID] = programme

	ownDue := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	rec := platformSvcExisting(f, func(r *models.PlatformRecord) {
		r.ParentRecordID = &programme.ID
		r.DueDate = &ownDue
	})

	got, err := f.svc.Update(context.Background(), rec.ID, &models.PlatformRecordUpdateRequest{
		RecordTypeID: rec.RecordTypeID,
		Values:       map[string]any{"note": "touched"},
	}, f.actor)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	values := platformSvcValues(t, got.Values)
	// due_date is a column, not a values key. A formula that cannot see the
	// columns resolves neither of these and the save succeeds with both
	// fields simply never computed.
	if values["reminder_date"] != "2026-04-09T00:00:00Z" {
		t.Errorf("reminder_date = %v, want 2026-04-09T00:00:00Z derived from the record's own due_date column", values["reminder_date"])
	}
	// Spec §7.5: a Referral deadline is counted back from the parent letter's
	// external deadline — an ancestor's due_date, also a column.
	if values["letter_deadline"] != "2026-05-17T00:00:00Z" {
		t.Errorf("letter_deadline = %v, want 2026-05-17T00:00:00Z derived from the ancestor's due_date column", values["letter_deadline"])
	}
}

func TestPlatformClassifyDeriveErrorSeparatesMissingDataFromBrokenConfiguration(t *testing.T) {
	pendingErr := fmt.Errorf("derived field %q: %w", "total_weeks", platformformula.ErrUnresolvedReference)
	cycleErr := fmt.Errorf("derived field %q: %w", "a", ErrPlatformDeriveCycle)
	configErr := errors.New(`derived field "b": unknown recompute_on scope "cousin"`)

	cases := []struct {
		name        string
		err         error
		wantPending int
		wantBroken  int
	}{
		{"nothing at all", nil, 0, 0},
		{"a roll-up with no data yet", pendingErr, 1, 0},
		{"a cycle is a configuration fault", cycleErr, 0, 1},
		{"an unknown scope is a configuration fault", configErr, 0, 1},
		{"a mixture is split", errors.Join(pendingErr, cycleErr, configErr), 1, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pending, broken := platformClassifyDeriveError(tc.err)
			if len(pending) != tc.wantPending || len(broken) != tc.wantBroken {
				t.Errorf("pending = %v, broken = %v, want %d pending and %d broken",
					pending, broken, tc.wantPending, tc.wantBroken)
			}
		})
	}
}

func TestUpdateJournalsTheFieldChange(t *testing.T) {
	f := platformNewSvcFixture(t, platformSvcField("note", models.PlatformRequiredNever))
	rec := platformSvcExisting(f, nil)

	if _, err := f.svc.Update(context.Background(), rec.ID, &models.PlatformRecordUpdateRequest{
		RecordTypeID: rec.RecordTypeID,
		Values: map[string]any{
			"note":          "edited",
			"priority":      "low",
			"change_reason": "the owning body asked for it",
		},
	}, f.actor); err != nil {
		t.Fatalf("update: %v", err)
	}

	if len(f.records.history) != 1 {
		t.Fatalf("history rows = %d, want 1: a field edit is not a transition, but it is still a change to a government record", len(f.records.history))
	}
	h := f.records.history[0]
	if h.RecordID != rec.ID || h.RecordTypeID != rec.RecordTypeID {
		t.Errorf("history row points at %s/%s, want %s/%s", h.RecordID, h.RecordTypeID, rec.ID, rec.RecordTypeID)
	}
	if h.TransitionID != nil || h.ToStateID != nil || h.FromStateID != nil {
		t.Errorf("history row = transition %v, %v -> %v, want all nil: no transition took place", h.TransitionID, h.FromStateID, h.ToStateID)
	}
	if h.PerformedByID == nil || *h.PerformedByID != f.actor.ID {
		t.Errorf("performed_by = %v, want the actor %s", h.PerformedByID, f.actor.ID)
	}
	if h.Comment != "the owning body asked for it" {
		t.Errorf("comment = %q, want the submitted change_reason", h.Comment)
	}
	before, after := platformSvcValues(t, h.OldValues), platformSvcValues(t, h.NewValues)
	if before["note"] != "original" || after["note"] != "edited" {
		t.Errorf("note journalled %v -> %v, want original -> edited", before["note"], after["note"])
	}
	if before["priority"] != "high" || after["priority"] != "low" {
		t.Errorf("priority journalled %v -> %v, want high -> low", before["priority"], after["priority"])
	}
	if _, ok := after["subject_ar"]; ok {
		t.Errorf("new values = %v, want only the keys that changed", after)
	}

	t.Run("an edit that changes nothing is not journalled", func(t *testing.T) {
		f := platformNewSvcFixture(t, platformSvcField("note", models.PlatformRequiredNever))
		rec := platformSvcExisting(f, nil)
		if _, err := f.svc.Update(context.Background(), rec.ID, &models.PlatformRecordUpdateRequest{
			RecordTypeID: rec.RecordTypeID,
			Values:       map[string]any{"note": "original"},
		}, f.actor); err != nil {
			t.Fatalf("update: %v", err)
		}
		if len(f.records.history) != 0 {
			t.Errorf("history rows = %d, want 0 for an edit that changed nothing", len(f.records.history))
		}
	})
}

func TestUpdateRejectsAnUnknownRecord(t *testing.T) {
	f := platformNewSvcFixture(t)
	_, err := f.svc.Update(context.Background(), uuid.New(), &models.PlatformRecordUpdateRequest{
		RecordTypeID: f.recordType.ID,
	}, f.actor)
	if !errors.Is(err, ErrPlatformRecordNotFound) {
		t.Errorf("error = %v, want %v", err, ErrPlatformRecordNotFound)
	}
}

// ── capability timers at creation ───────────────────────────────────────────

func platformCreateBridgeFixture(t *testing.T, c Capability) (*platformSvcFixture, *platformBridgeTimers) {
	t.Helper()
	f := platformNewSvcFixture(t)
	timers := &platformBridgeTimers{}
	f.records.txTimers = timers
	f.svc.(*platformRecordService).caps = func(*models.PlatformRecordType) ([]PlatformEnabledCapability, error) {
		return []PlatformEnabledCapability{{Capability: c, Config: datatypes.JSON(platformBridgeCfg)}}, nil
	}
	return f, timers
}

func platformCreateBridgeRecord(f *platformSvcFixture) (*models.PlatformRecord, error) {
	return f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
		RecordTypeID: f.recordType.ID, Values: map[string]any{"subject_ar": "x"},
	}, f.actor)
}

func TestEoCreateSchedulesCapabilityTimers(t *testing.T) {
	c := &platformBridgeCap{key: "eo.bridge", timers: []models.PlatformTimer{{FireAt: time.Now(), Payload: datatypes.JSON(`{}`)}}}
	f, timers := platformCreateBridgeFixture(t, c)
	rec, err := platformCreateBridgeRecord(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(timers.scheduled) != 1 {
		t.Fatalf("scheduled %d timers, want 1", len(timers.scheduled))
	}
	got := timers.scheduled[0]
	if got.RecordID != rec.ID || got.RecordTypeID != rec.RecordTypeID || got.CapabilityKey != "eo.bridge" {
		t.Errorf("timer not stamped: %+v", got)
	}
	if c.seenState == nil || *c.seenState != f.initial.ID {
		t.Errorf("Timers saw state %v, want the initial state %v", c.seenState, f.initial.ID)
	}
	if string(c.seenCfg) != platformBridgeCfg {
		t.Errorf("Timers saw config %s, want %s", c.seenCfg, platformBridgeCfg)
	}
	for _, op := range timers.ops {
		if strings.HasPrefix(op, "cancel:") {
			t.Errorf("create issued %q; a new record has nothing to cancel", op)
		}
	}
}

func TestEoCreateRejectsForeignCapabilityKey(t *testing.T) {
	c := &platformBridgeCap{key: "eo.mine", timers: []models.PlatformTimer{{FireAt: time.Now(), CapabilityKey: "eo.other"}}}
	f, timers := platformCreateBridgeFixture(t, c)
	if _, err := platformCreateBridgeRecord(f); err == nil {
		t.Fatal("a timer keyed to another capability was accepted")
	}
	if len(timers.scheduled) != 0 {
		t.Errorf("scheduled %d timers, want none", len(timers.scheduled))
	}
}

// ── the Documenta folder every record owns (Task C2) ────────────────────────

// platformFolderCall is one folder call the create pipeline made, as the fake saw it.
type platformFolderCall struct {
	workspace string
	parent    string
	name      string
}

// platformFakeDocumenta is a DocumentaClient that records the folder calls the
// create pipeline makes. It embeds the interface and overrides ONLY
// CreateFolder and ListFiles: every other method is a nil interface call, so
// a pipeline that reached for EnsureFolder — the client whose swallowed
// ListFiles error makes a duplicate folder on every transient failure — would
// panic here rather than quietly pass.
//
// Its ids are stable ("folder-1", "folder-2", …) ON PURPOSE. The shipped stub
// (storage.NewStubDocumentaClient) returns a fresh random uuid per call, so a
// test asserting a particular id against the stub proves nothing; these ids
// are the fake's, and asserting them is an assertion about which call's id
// landed on the record.
type platformFakeDocumenta struct {
	storage.DocumentaClient

	// mu guards everything below: the concurrency test calls this fake from
	// several goroutines at once, and the race detector runs over it.
	mu sync.Mutex

	// root is what ListFiles answers for the workspace root.
	root []storage.DmsFile
	// listErr fails ListFiles, standing in for a transient Documenta outage
	// in the middle of anchor resolution.
	listErr error
	// createErr fails CreateFolder from createErrFrom onwards (1-based; 0
	// means every call). The anchor is created first, so failing only the
	// second call is the only way to reach the record folder's own error.
	createErr     error
	createErrFrom int
	// emptyIDFrom makes CreateFolder succeed with a blank id from that call
	// onwards (1-based; 0 never), which is what Documenta returns when its
	// response envelope carries no uuid. "" is the no-folder sentinel on the
	// record, so it must never be stored as one — and the anchor and the
	// record folder each need their own guard, hence the call number.
	emptyIDFrom int
	// onCall runs on entry to every call, so a test can observe what was true
	// of the service at the moment it reached out. It runs under the fake's
	// lock.
	onCall func()
	// onList runs on entry to ListFiles, OUTSIDE the lock, so a test can keep
	// callers parked inside the listing and observe how many got there.
	onList func()

	lists   []platformFolderCall
	creates []platformFolderCall
	n       int
}

func (c *platformFakeDocumenta) ListFiles(_ context.Context, workspace, parent string) (*storage.DmsListResult, error) {
	c.mu.Lock()
	if c.onCall != nil {
		c.onCall()
	}
	c.lists = append(c.lists, platformFolderCall{workspace: workspace, parent: parent})
	onList, listErr, root := c.onList, c.listErr, c.root
	c.mu.Unlock()
	// onList runs OUTSIDE the lock: it is how a test holds callers inside the
	// listing, and holding the fake's lock there would serialise them and
	// hide the very interleaving under test.
	if onList != nil {
		onList()
	}
	if listErr != nil {
		return nil, listErr
	}
	return &storage.DmsListResult{Files: root}, nil
}

func (c *platformFakeDocumenta) CreateFolder(_ context.Context, workspace, parent, name string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.onCall != nil {
		c.onCall()
	}
	c.creates = append(c.creates, platformFolderCall{workspace: workspace, parent: parent, name: name})
	if c.createErr != nil && len(c.creates) >= c.createErrFrom {
		return "", c.createErr
	}
	c.n++
	if c.emptyIDFrom > 0 && c.n >= c.emptyIDFrom {
		return "", nil
	}
	return "folder-" + strconv.Itoa(c.n), nil
}

// platformFoldersFixture is platformNewSvcFixture with the record service rebuilt around a
// Documenta client, and an actor who has an email to be acted on behalf of.
func platformFoldersFixture(t *testing.T, client storage.DocumentaClient) *platformSvcFixture {
	t.Helper()
	f := platformNewSvcFixture(t)
	f.actor.Email = "eo.officer@example.gov"
	f.svc = NewPlatformRecordService(f.records, f.types, f.sequences, f.workflows,
		PlatformWithDocumentaFolders(client, "eo-workspace"))
	return f
}

// platformCreateForFolder creates one record through the fixture's service.
func platformCreateForFolder(t *testing.T, f *platformSvcFixture, subjectEn string) (*models.PlatformRecord, error) {
	t.Helper()
	return f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
		RecordTypeID: f.recordType.ID,
		Values:       map[string]any{"subject_ar": "توجيه", "subject_en": subjectEn},
	}, f.actor)
}

// platformFolderNotes returns the history rows that report a missing folder.
//
// The prefix is written out rather than taken from platformFolderFailureNote. The
// constant's whole job is to be a STABLE string an operator greps for —
// THERE IS NO Platform BACKFILL IN THIS REPOSITORY, so an operator with a SQL
// prompt is the only consumer — and a test that matched on the constant
// would follow it anywhere and pin nothing, the same defect as a clip test
// that derives its expectation from the limit it is testing.
const platformFolderNoteLiteral = "documenta folder not created"

func platformFolderNotes(history []models.PlatformRecordHistory) []models.PlatformRecordHistory {
	var out []models.PlatformRecordHistory
	for _, h := range history {
		if strings.Contains(h.Comment, platformFolderNoteLiteral) {
			out = append(out, h)
		}
	}
	return out
}

func TestCreateGivesTheRecordADocumentaFolder(t *testing.T) {
	t.Run("the folder id is stored on the record and on the row that is inserted", func(t *testing.T) {
		client := &platformFakeDocumenta{}
		f := platformFoldersFixture(t, client)

		rec, err := platformCreateForFolder(t, f, "Directive one")
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		// Two creates: the per-type anchor first (nothing in the root), then
		// the record's own folder under it. The record gets the SECOND id.
		if rec.DocumentaFolderID != "folder-2" {
			t.Errorf("rec.DocumentaFolderID = %q, want the record folder's id %q", rec.DocumentaFolderID, "folder-2")
		}
		if len(f.records.created) != 1 {
			t.Fatalf("records created = %d, want 1", len(f.records.created))
		}
		// The INSERTED row, not just the returned struct: the folder id has to
		// be on the record before it is written, or the column stays '' until
		// something updates it and a crash in between loses the folder.
		if saved := f.records.created[0]; saved.DocumentaFolderID != "folder-2" {
			t.Errorf("inserted documenta_folder_id = %q, want %q", saved.DocumentaFolderID, "folder-2")
		}
		if notes := platformFolderNotes(f.records.history); len(notes) != 0 {
			t.Errorf("history carries %d folder-failure notes, want none on a successful create: %+v", len(notes), notes)
		}
	})

	t.Run("the folder is created under a per-type anchor, in the configured workspace", func(t *testing.T) {
		client := &platformFakeDocumenta{}
		f := platformFoldersFixture(t, client)

		rec, err := platformCreateForFolder(t, f, "Directive one")
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if len(client.creates) != 2 {
			t.Fatalf("CreateFolder calls = %+v, want 2 (the anchor, then the record)", client.creates)
		}
		anchor, folder := client.creates[0], client.creates[1]
		if anchor.parent != "" || anchor.name != f.recordType.Name {
			t.Errorf("anchor call = %+v, want it at the workspace root named %q", anchor, f.recordType.Name)
		}
		if folder.parent != "folder-1" {
			t.Errorf("record folder parent = %q, want the anchor %q", folder.parent, "folder-1")
		}
		wantName := rec.Reference + " - Directive one"
		if folder.name != wantName {
			t.Errorf("record folder name = %q, want %q", folder.name, wantName)
		}
		// PLATFORM_DOCUMENTA_WORKSPACE_NAME reaches Documenta only as this per-call
		// argument; the client constructor ignores cfg.WorkspaceName.
		for _, c := range append(append([]platformFolderCall{}, client.creates...), client.lists...) {
			if c.workspace != "eo-workspace" {
				t.Errorf("call %+v used workspace %q, want the configured %q", c, c.workspace, "eo-workspace")
			}
		}
	})

	t.Run("the folder call is made outside the create transaction", func(t *testing.T) {
		client := &platformFakeDocumenta{}
		f := platformFoldersFixture(t, client)
		var sawTx []bool
		client.onCall = func() { sawTx = append(sawTx, f.records.inTx) }

		if _, err := platformCreateForFolder(t, f, "Directive one"); err != nil {
			t.Fatalf("create: %v", err)
		}
		if len(sawTx) == 0 {
			t.Fatalf("the pipeline made no Documenta call")
		}
		for i, in := range sawTx {
			if in {
				t.Errorf("Documenta call %d ran inside the create transaction; a remote call must not hold a pooled connection", i)
			}
		}
	})

	t.Run("no Documenta client wired leaves the record folderless and says nothing", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			svc  func(f *platformSvcFixture) PlatformRecordService
		}{
			{
				name: "the option is not passed at all",
				svc: func(f *platformSvcFixture) PlatformRecordService {
					return NewPlatformRecordService(f.records, f.types, f.sequences, f.workflows)
				},
			},
			{
				// A caller that has a client variable but no client. Not what
				// main.go does — see the next case — but it must not turn
				// every create into a nil-pointer panic either.
				name: "the option is passed a nil client",
				svc: func(f *platformSvcFixture) PlatformRecordService {
					return NewPlatformRecordService(f.records, f.types, f.sequences, f.workflows,
						PlatformWithDocumentaFolders(nil, "eo-workspace"))
				},
			},
			{
				// THIS is what main.go does when PLATFORM_DOCUMENTA_ENABLED=false,
				// which is the default and what the pilot runs: it declares
				// platformFolderOption, never assigns it, and passes it in. A nil
				// func value is not a nil variadic slice — the constructor's
				// `if opt != nil` is the only thing between this and a nil
				// func call that panics the server at boot. That guard was
				// dead code until main.go started relying on it.
				name: "a nil option, exactly as main.go passes when EO Documenta is disabled",
				svc: func(f *platformSvcFixture) PlatformRecordService {
					var opt PlatformRecordOption
					return NewPlatformRecordService(f.records, f.types, f.sequences, f.workflows, opt)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := platformNewSvcFixture(t)
				f.svc = tc.svc(f)
				rec, err := platformCreateForFolder(t, f, "Directive one")
				if err != nil {
					t.Fatalf("create: %v", err)
				}
				if rec.DocumentaFolderID != "" {
					t.Errorf("documenta_folder_id = %q, want empty when no client is wired", rec.DocumentaFolderID)
				}
				if notes := platformFolderNotes(f.records.history); len(notes) != 0 {
					t.Errorf("history carries %d folder notes, want none when folders are not configured", len(notes))
				}
			})
		}
	})
}

// TestPlatformAFolderNoteThatCannotBeWrittenFailsTheCreate pins the other half of
// the Review Focus 4 decision: the record survives a Documenta outage only
// BECAUSE the reason is recorded with it. If that row cannot be written, the
// create fails and the real repository's transaction rolls the record back,
// rather than committing a folderless record that explains nothing.
func TestPlatformAFolderNoteThatCannotBeWrittenFailsTheCreate(t *testing.T) {
	client := &platformFakeDocumenta{listErr: errors.New("documenta: connection refused")}
	f := platformFoldersFixture(t, client)
	// The creation row goes through; the folder note, the second row, does not.
	f.records.historyErr = errors.New("write eo record history: deadlock detected")
	f.records.historyErrFrom = 2

	if _, err := platformCreateForFolder(t, f, "Directive one"); err == nil {
		t.Fatal("create succeeded although the folder note could not be written")
	} else if !strings.Contains(err.Error(), "deadlock detected") {
		t.Errorf("create error = %v, want it to carry the history failure", err)
	}
}

func TestFolderCreationFailureDoesNotLoseTheRecord(t *testing.T) {
	// The decision this task had to make (Review Focus 4): a Documenta outage
	// during a create does NOT block the record. The record is written with an
	// empty documenta_folder_id — which C1 made a legible value rather than a
	// null. NOTHING IN THIS REPOSITORY REPAIRS IT: the column and the history
	// note are the two handles a manual repair selects on, and
	// POST /platform-records/:id/files refuses the record until one is applied by
	// hand. What makes that honest rather than silent is
	// the history row: it is written in the SAME transaction as the record, on
	// the record it happened to, so it cannot be lost and cannot be filed
	// against the wrong record the way A5's close_parent note was.
	cases := []struct {
		name    string
		client  *platformFakeDocumenta
		wantErr string
		// creates is how many CreateFolder calls the failure should leave.
		creates int
	}{
		{
			name:    "the anchor folder cannot be created",
			client:  &platformFakeDocumenta{createErr: errors.New("documenta: request failed (503)"), createErrFrom: 1},
			wantErr: "503",
			creates: 1,
		},
		{
			// The anchor is made first, so only failing the SECOND call
			// reaches the record folder's own failure.
			name:    "the record folder cannot be created",
			client:  &platformFakeDocumenta{createErr: errors.New("documenta: request failed (507)"), createErrFrom: 2},
			wantErr: "507",
			creates: 2,
		},
		{
			name:    "the workspace cannot be listed, so the anchor cannot be resolved",
			client:  &platformFakeDocumenta{listErr: errors.New("documenta: dial tcp: connection refused")},
			wantErr: "connection refused",
			creates: 0, // nothing is created on a listing failure — see the retry test
		},
		{
			name:    "documenta answers with a blank id for the anchor",
			client:  &platformFakeDocumenta{emptyIDFrom: 1},
			wantErr: `empty folder id for "Directive"`,
			creates: 1,
		},
		{
			name:    "documenta answers with a blank id for the record folder",
			client:  &platformFakeDocumenta{emptyIDFrom: 2},
			wantErr: "empty folder id for EO-DIR-",
			creates: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := platformFoldersFixture(t, tc.client)

			rec, err := platformCreateForFolder(t, f, "Directive one")
			if err != nil {
				t.Fatalf("create failed on a Documenta failure: %v; the decision is that the record survives", err)
			}
			if rec.DocumentaFolderID != "" {
				t.Errorf("documenta_folder_id = %q, want empty: there is no folder", rec.DocumentaFolderID)
			}
			if len(f.records.created) != 1 {
				t.Fatalf("records created = %d, want the record to be written anyway", len(f.records.created))
			}
			if saved := f.records.created[0]; saved.Reference == "" || saved.DocumentaFolderID != "" {
				t.Errorf("inserted row = {reference:%q folder:%q}, want a referenced record with no folder", saved.Reference, saved.DocumentaFolderID)
			}
			if len(tc.client.creates) != tc.creates {
				t.Errorf("CreateFolder calls = %d (%+v), want %d", len(tc.client.creates), tc.client.creates, tc.creates)
			}

			notes := platformFolderNotes(f.records.history)
			if len(notes) != 1 {
				t.Fatalf("folder-failure history rows = %d, want exactly 1: %+v", len(notes), f.records.history)
			}
			note := notes[0]
			// On the record it happened to — the A5 lesson.
			if note.RecordID != rec.ID || note.RecordTypeID != rec.RecordTypeID {
				t.Errorf("note is on %s/%s, want the record it happened to, %s/%s", note.RecordID, note.RecordTypeID, rec.ID, rec.RecordTypeID)
			}
			// Operators find the affected record by its reference, so the note
			// has to name it, and it has to carry the reason.
			if !strings.Contains(note.Comment, rec.Reference) {
				t.Errorf("note %q does not name the record %q", note.Comment, rec.Reference)
			}
			if !strings.Contains(note.Comment, tc.wantErr) {
				t.Errorf("note %q does not carry the failure %q", note.Comment, tc.wantErr)
			}
			if !note.IsSystemAction {
				t.Errorf("note is not marked a system action; nobody performed it")
			}
			// It must not read as a state entry, or "has this record been in
			// state X" starts counting a folder failure as a transition.
			if note.ToStateID != nil || note.FromStateID != nil {
				t.Errorf("note carries states %v -> %v, want none", note.FromStateID, note.ToStateID)
			}
			// And the creation row is still there, unchanged.
			if len(f.records.history) != 2 {
				t.Errorf("history rows = %d, want the creation row and the note", len(f.records.history))
			}
		})
	}
}

func TestNoDuplicateFolderOnRetry(t *testing.T) {
	t.Run("a second record reuses the anchor instead of making another", func(t *testing.T) {
		client := &platformFakeDocumenta{}
		f := platformFoldersFixture(t, client)

		first, err := platformCreateForFolder(t, f, "Directive one")
		if err != nil {
			t.Fatalf("create 1: %v", err)
		}
		second, err := platformCreateForFolder(t, f, "Directive two")
		if err != nil {
			t.Fatalf("create 2: %v", err)
		}
		if len(client.creates) != 3 {
			t.Fatalf("CreateFolder calls = %+v, want 3 (one anchor, two records)", client.creates)
		}
		anchors := 0
		for _, c := range client.creates {
			if c.parent == "" {
				anchors++
			}
		}
		if anchors != 1 {
			t.Errorf("root-level folders created = %d, want exactly 1 anchor", anchors)
		}
		if first.DocumentaFolderID == second.DocumentaFolderID {
			t.Errorf("both records got folder %q; each record owns its own", first.DocumentaFolderID)
		}
		// The anchor is resolved once per type and remembered, so the second
		// create does not list the workspace root again.
		if len(client.lists) != 1 {
			t.Errorf("ListFiles calls = %d, want 1: the anchor is resolved once per type", len(client.lists))
		}
	})

	t.Run("a restarted process adopts the anchor that is already there", func(t *testing.T) {
		// The decoy FILE is listed first, and shares the anchor's name: an
		// anchor lookup that matched on name alone would adopt it and file
		// every record of this type under a file id.
		client := &platformFakeDocumenta{root: []storage.DmsFile{
			{UUID: "a-file", Name: "Directive", Type: "file"},
			{UUID: "existing-anchor", Name: "Directive", Type: "folder"},
		}}
		f := platformFoldersFixture(t, client)

		rec, err := platformCreateForFolder(t, f, "Directive one")
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if len(client.creates) != 1 {
			t.Fatalf("CreateFolder calls = %+v, want 1: the anchor already exists", client.creates)
		}
		if client.creates[0].parent != "existing-anchor" {
			t.Errorf("record folder parent = %q, want the anchor already in the workspace", client.creates[0].parent)
		}
		if rec.DocumentaFolderID != "folder-1" {
			t.Errorf("documenta_folder_id = %q, want the id of the one folder that was created", rec.DocumentaFolderID)
		}
	})

	t.Run("a transient listing failure creates nothing at all", func(t *testing.T) {
		// This is the trap EnsureFolder walks into: it swallows its ListFiles
		// error and falls through to create, and the Platform client has no Redis
		// tier to short-circuit it, so a flapping Documenta would leave one
		// orphan anchor per failed create and split the tree. Here the error
		// is returned, and the NEXT create — once Documenta answers again —
		// adopts the anchor that was there all along.
		client := &platformFakeDocumenta{listErr: errors.New("documenta: connection refused")}
		f := platformFoldersFixture(t, client)

		if _, err := platformCreateForFolder(t, f, "Directive one"); err != nil {
			t.Fatalf("create: %v", err)
		}
		if len(client.creates) != 0 {
			t.Fatalf("CreateFolder calls = %+v, want none: a failed listing says nothing about what exists", client.creates)
		}

		client.listErr = nil
		client.root = []storage.DmsFile{{UUID: "existing-anchor", Name: "Directive", Type: "folder"}}
		rec, err := platformCreateForFolder(t, f, "Directive two")
		if err != nil {
			t.Fatalf("create after recovery: %v", err)
		}
		if len(client.creates) != 1 || client.creates[0].parent != "existing-anchor" {
			t.Errorf("after recovery CreateFolder calls = %+v, want one record folder under the existing anchor", client.creates)
		}
		if rec.DocumentaFolderID == "" {
			t.Errorf("the recovered create got no folder")
		}
	})
}

func TestPlatformFolderNamesAreLegibleAndBounded(t *testing.T) {
	// 120 is written out rather than taken from platformFolderNameMax: a test that
	// derives its expectation from the constant moves with it and would hold
	// any new limit, however wrong, in place.
	long := strings.Repeat("ت", 400)
	cases := []struct {
		name string
		rec  models.PlatformRecord
		want string
	}{
		{
			name: "reference and english subject",
			rec:  models.PlatformRecord{Reference: "EO-DIR-2026-001", SubjectAr: "توجيه", SubjectEn: "Safety directive"},
			want: "EO-DIR-2026-001 - Safety directive",
		},
		{
			name: "arabic subject when there is no english one",
			rec:  models.PlatformRecord{Reference: "EO-DIR-2026-002", SubjectAr: "توجيه"},
			want: "EO-DIR-2026-002 - توجيه",
		},
		{
			name: "the reference alone when there is no subject",
			rec:  models.PlatformRecord{Reference: "EO-DIR-2026-003"},
			want: "EO-DIR-2026-003",
		},
		{
			name: "a long subject is clipped on a rune boundary",
			rec:  models.PlatformRecord{Reference: "EO-DIR-2026-004", SubjectEn: long},
			want: "EO-DIR-2026-004 - " + strings.Repeat("ت", 120) + "…",
		},
		{
			// The cut lands inside a run of spaces. Without the trim the name
			// reads "…word   …", which is the clip showing through.
			name: "the clip does not leave the whitespace it cut to",
			rec: models.PlatformRecord{
				Reference: "EO-DIR-2026-005",
				SubjectEn: strings.Repeat("a", 118) + "    " + strings.Repeat("b", 60),
			},
			want: "EO-DIR-2026-005 - " + strings.Repeat("a", 118) + "…",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := platformRecordFolderName(&tc.rec); got != tc.want {
				t.Errorf("platformRecordFolderName() = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("the anchor falls back to the type key when the name is blank", func(t *testing.T) {
		if got := platformAnchorFolderName(&models.PlatformRecordType{Key: "platform_directive", Name: "  "}); got != "platform_directive" {
			t.Errorf("platformAnchorFolderName() = %q, want the key", got)
		}
		if got := platformAnchorFolderName(&models.PlatformRecordType{Key: "platform_directive", Name: "Directive"}); got != "Directive" {
			t.Errorf("platformAnchorFolderName() = %q, want the name", got)
		}
	})

	t.Run("the anchor name is bounded too", func(t *testing.T) {
		// A record type's name column holds 255 characters and its key 100,
		// so both can outrun the limit. An unclipped anchor is worse than an
		// unclipped record folder: every record of the type is filed under it.
		for _, tc := range []struct {
			name string
			typ  models.PlatformRecordType
			want string
		}{
			{"from the name", models.PlatformRecordType{Key: "k", Name: strings.Repeat("n", 300)}, strings.Repeat("n", 120) + "…"},
			{"from the key", models.PlatformRecordType{Key: strings.Repeat("k", 300)}, strings.Repeat("k", 120) + "…"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if got := platformAnchorFolderName(&tc.typ); got != tc.want {
					t.Errorf("platformAnchorFolderName() = %q (%d runes), want it clipped to %d", got, len([]rune(got)), len([]rune(tc.want)))
				}
			})
		}
	})
}

// TestPlatformFolderCallCarriesTheActingUserAndWorkspace drives the REAL HTTP client
// against an httptest server, because the two things it checks are only
// observable on the wire: X-On-Behalf-Of is set from a context value whose key
// is unexported, and the workspace reaches Documenta inside the request body.
// Without the first, every Platform folder is owned by system@automax.local and the
// Documenta audit trail cannot say who filed what.
func TestPlatformFolderCallCarriesTheActingUserAndWorkspace(t *testing.T) {
	type seen struct {
		onBehalf  string
		workspace string
	}
	var got []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/oauth/token"):
			// Not a JWT, so the client resolves no workspace_uuid claim and
			// falls back to the per-call workspace name — which is the only
			// way PLATFORM_DOCUMENTA_WORKSPACE_NAME can reach Documenta at all.
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"access_token":"opaque-token","expires_in":3600}`)
		case strings.HasSuffix(r.URL.Path, "/files/folder"):
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			got = append(got, seen{onBehalf: r.Header.Get("X-On-Behalf-Of"), workspace: body["workspaceUuid"]})
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"success":true,"data":{"uuid":"real-folder"}}`)
		case strings.HasSuffix(r.URL.Path, "/files"):
			got = append(got, seen{onBehalf: r.Header.Get("X-On-Behalf-Of"), workspace: r.URL.Query().Get("workspace")})
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"success":true,"data":{"files":[]}}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := storage.NewHTTPDocumentaClient(config.DocumentaConfig{
		BaseURL: srv.URL, ClientID: "platform", ClientSecret: "secret", WorkspaceName: "ignored-by-the-constructor",
	}, nil)

	f := platformNewSvcFixture(t)
	f.actor.Email = "eo.officer@example.gov"
	f.svc = NewPlatformRecordService(f.records, f.types, f.sequences, f.workflows,
		PlatformWithDocumentaFolders(client, "eo-workspace"))

	rec, err := platformCreateForFolder(t, f, "Directive one")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if rec.DocumentaFolderID != "real-folder" {
		t.Errorf("documenta_folder_id = %q, want the id the server returned", rec.DocumentaFolderID)
	}
	if len(got) == 0 {
		t.Fatalf("the server saw no folder requests")
	}
	for i, g := range got {
		if g.onBehalf != f.actor.Email {
			t.Errorf("request %d X-On-Behalf-Of = %q, want the acting user %q", i, g.onBehalf, f.actor.Email)
		}
		if g.workspace != "eo-workspace" {
			t.Errorf("request %d workspace = %q, want the per-call workspace name %q", i, g.workspace, "eo-workspace")
		}
	}
}

// TestPlatformConcurrentCreatesOfATypeMakeOneAnchor is the four-anchor case: before
// the in-flight guard, anchorFor released the memo lock before listing and
// relocked only to store, so concurrent creates of the same type ALL missed
// the cache, ALL listed, ALL saw no anchor and ALL created one. The realistic
// trigger is not an exotic interleaving — it is the first burst of creates
// after a deploy, when every listing is in flight at once.
//
// It drives anchorFor directly rather than Create, because the repository
// fakes are not safe for concurrent use and the defect is entirely here. The
// collaborator is taken from a service built by the real constructor, so the
// test cannot drift from how production initialises it.
func TestPlatformConcurrentCreatesOfATypeMakeOneAnchor(t *testing.T) {
	const callers = 4

	client := &platformFakeDocumenta{}
	// Park every caller that reaches the listing until either all of them are
	// there (which is the bug) or a short grace period passes (which is the
	// fix: only one ever arrives). Both outcomes are deterministic — the
	// barrier guarantees that nobody completes a resolution while others are
	// still ahead of the cache check — and neither can hang.
	entered := make(chan struct{}, callers)
	release := make(chan struct{})
	client.onList = func() {
		entered <- struct{}{}
		<-release
	}
	go func() {
		grace := time.After(250 * time.Millisecond)
		for i := 0; i < callers; i++ {
			select {
			case <-entered:
			case <-grace:
				close(release)
				return
			}
		}
		close(release)
	}()

	svc, ok := NewPlatformRecordService(
		platformNewSvcRecordRepo(), &platformSvcTypeRepo{}, &platformSvcSequenceRepo{}, &platformWorkflowFakeRepo{},
		PlatformWithDocumentaFolders(client, "eo-workspace"),
	).(*platformRecordService)
	if !ok {
		t.Fatalf("NewPlatformRecordService did not return *platformRecordService")
	}
	if svc.folders == nil {
		t.Fatalf("the option wired no folders")
	}
	recordType := &models.PlatformRecordType{ID: uuid.New(), Key: "platform_directive", Name: "Directive"}

	ids := make([]string, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ids[i], errs[i] = svc.folders.anchorFor(context.Background(), recordType)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}
	roots := 0
	for _, c := range client.creates {
		if c.parent == "" {
			roots++
		}
	}
	if roots != 1 {
		t.Errorf("root-level folders created = %d (%+v), want exactly 1: concurrent creates of a type must share one anchor", roots, client.creates)
	}
	if len(client.lists) != 1 {
		t.Errorf("ListFiles calls = %d, want 1: a caller that finds a resolution in flight takes its result rather than starting another", len(client.lists))
	}
	for i, id := range ids {
		if id != ids[0] {
			t.Errorf("caller %d got anchor %q, caller 0 got %q; every record of a type is filed under one anchor", i, id, ids[0])
		}
	}
}

// TestPlatformAFailedAnchorResolutionIsNotRemembered pins the other half of the
// in-flight guard: a resolution that failed must not be memoised, or a single
// outage would leave the type anchorless for the process's lifetime, and the
// waiters must see the failure rather than an empty id that looks like one.
func TestPlatformAFailedAnchorResolutionIsNotRemembered(t *testing.T) {
	client := &platformFakeDocumenta{listErr: errors.New("documenta: connection refused")}
	svc := NewPlatformRecordService(
		platformNewSvcRecordRepo(), &platformSvcTypeRepo{}, &platformSvcSequenceRepo{}, &platformWorkflowFakeRepo{},
		PlatformWithDocumentaFolders(client, "eo-workspace"),
	).(*platformRecordService)
	recordType := &models.PlatformRecordType{ID: uuid.New(), Key: "platform_directive", Name: "Directive"}

	if _, err := svc.folders.anchorFor(context.Background(), recordType); err == nil {
		t.Fatal("a failed listing resolved an anchor")
	}
	// Documenta comes back, and the next caller must try again rather than be
	// served a remembered failure or a remembered empty id.
	client.listErr = nil
	client.root = []storage.DmsFile{{UUID: "existing-anchor", Name: "Directive", Type: "folder"}}
	got, err := svc.folders.anchorFor(context.Background(), recordType)
	if err != nil {
		t.Fatalf("anchorFor after recovery: %v", err)
	}
	if got != "existing-anchor" {
		t.Errorf("anchor = %q, want the one in the workspace", got)
	}
	if len(client.lists) != 2 {
		t.Errorf("ListFiles calls = %d, want 2: the failure must not have been cached", len(client.lists))
	}
}

func TestPlatformCheckDocumentaBaseURL(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{name: "an https url", raw: "https://mydocs.example.gov"},
		{name: "an http url with a port and path", raw: "http://10.0.0.4:8090/docs"},
		{name: "surrounding whitespace is tolerated", raw: "  https://mydocs.example.gov  "},
		{name: "empty", raw: "", wantErr: "is empty"},
		{name: "whitespace only", raw: "   ", wantErr: "is empty"},
		// The one the empty check alone let through: it parses, and
		// NewHTTPDocumentaClient builds "mydocs.internal/api/v1", which fails
		// on every request instead of at boot.
		{name: "no scheme", raw: "mydocs.internal", wantErr: "no http(s) scheme"},
		{name: "a bare host and port", raw: "mydocs.internal:8090", wantErr: "no http(s) scheme"},
		{name: "the wrong scheme", raw: "ftp://mydocs.internal", wantErr: "no http(s) scheme"},
		{name: "a scheme with no host", raw: "https://", wantErr: "no host"},
		{name: "not a url at all", raw: "http://[::1", wantErr: "is not a URL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := PlatformCheckDocumentaBaseURL(tc.raw)
			if tc.wantErr == "" {
				if err != nil {
					t.Errorf("PlatformCheckDocumentaBaseURL(%q) = %v, want it accepted", tc.raw, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("PlatformCheckDocumentaBaseURL(%q) accepted it, want %q", tc.raw, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("PlatformCheckDocumentaBaseURL(%q) = %v, want it to mention %q", tc.raw, err, tc.wantErr)
			}
		})
	}
}

// TestPlatformACancelledCallerDoesNotWaitOutAnothersResolution covers the other arm
// of the in-flight wait. Sharing one resolution between concurrent callers is
// only safe if a waiter can still give up: without the ctx arm, a request
// whose client has gone away would sit through another request's 30-second
// Documenta timeout, holding its own goroutine and its own HTTP handler.
func TestPlatformACancelledCallerDoesNotWaitOutAnothersResolution(t *testing.T) {
	client := &platformFakeDocumenta{}
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	client.onList = func() {
		once.Do(func() { close(entered) })
		<-release
	}

	svc := NewPlatformRecordService(
		platformNewSvcRecordRepo(), &platformSvcTypeRepo{}, &platformSvcSequenceRepo{}, &platformWorkflowFakeRepo{},
		PlatformWithDocumentaFolders(client, "eo-workspace"),
	).(*platformRecordService)
	recordType := &models.PlatformRecordType{ID: uuid.New(), Key: "platform_directive", Name: "Directive"}

	// The first caller parks inside the listing, so its resolution is
	// registered as in flight before the second caller arrives.
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.folders.anchorFor(context.Background(), recordType)
	}()
	<-entered

	// The waiter runs on its own goroutine with a deadline on the RESULT, not
	// on anchorFor's context. Called inline it would block the test goroutine,
	// and a regression that removed the ctx arm would be caught only by the
	// package's 10-minute go-test timeout — a real catch, but an illegible
	// one that says nothing about which assertion failed.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	waited := make(chan error, 1)
	go func() {
		_, err := svc.folders.anchorFor(ctx, recordType)
		waited <- err
	}()
	select {
	case err := <-waited:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("anchorFor on a cancelled context = %v, want it to carry context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("anchorFor did not return on a cancelled context: it is waiting out another request's resolution")
	}
	// The cancelled caller must not have started a listing of its own.
	close(release)
	<-done
	if len(client.lists) != 1 {
		t.Errorf("ListFiles calls = %d, want 1: a cancelled waiter starts nothing", len(client.lists))
	}
}

// platformAnchorFolders builds a record service by the REAL constructor and returns
// its folder collaborator, so a test of the collaborator cannot drift from how
// production initialises it.
func platformAnchorFolders(t *testing.T, client storage.DocumentaClient) *platformDocumentaFolders {
	t.Helper()
	svc, ok := NewPlatformRecordService(
		platformNewSvcRecordRepo(), &platformSvcTypeRepo{}, &platformSvcSequenceRepo{}, &platformWorkflowFakeRepo{},
		PlatformWithDocumentaFolders(client, "eo-workspace"),
	).(*platformRecordService)
	if !ok || svc.folders == nil {
		t.Fatalf("the option wired no folders")
	}
	return svc.folders
}

// TestPlatformAPanicWhileResolvingDoesNotWedgeTheType covers the deferred cleanup.
// The HTTP layer recovers panics, so a panic in the Documenta client does not
// stop the process — it would simply leave an in-flight entry behind whose
// done channel never closes, and every later create of that record type would
// then block until its own context expired. One request's panic would become
// that record type's outage.
func TestPlatformAPanicWhileResolvingDoesNotWedgeTheType(t *testing.T) {
	client := &platformFakeDocumenta{}
	panicOnce := true
	client.onList = func() {
		if panicOnce {
			panicOnce = false
			panic("documenta client blew up")
		}
	}
	folders := platformAnchorFolders(t, client)
	recordType := &models.PlatformRecordType{ID: uuid.New(), Key: "platform_directive", Name: "Directive"}

	// The leader panics, and is recovered the way fiber's middleware recovers
	// it: the process carries on.
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatalf("the fake did not panic")
			}
		}()
		folders.anchorFor(context.Background(), recordType)
	}()

	// A later create of the same type must resolve normally rather than block.
	done := make(chan error, 1)
	go func() {
		_, err := folders.anchorFor(context.Background(), recordType)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("anchorFor after a panic: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("anchorFor blocked after a panic: the in-flight entry was never cleaned up, so this record type is wedged for the life of the process")
	}
	if len(client.creates) != 1 {
		t.Errorf("CreateFolder calls = %+v, want 1", client.creates)
	}
}

// TestPlatformAPanicDoesNotPublishAnEmptyAnchor is the other half of the deferred
// cleanup: while unwinding, the named results are still zero, so a cleanup
// that keyed on `err == nil` alone would memoise "" as the type's anchor and
// hand waiters an empty id with no error — and every record of the type would
// be filed at the workspace root instead of under its folder.
func TestPlatformAPanicDoesNotPublishAnEmptyAnchor(t *testing.T) {
	client := &platformFakeDocumenta{}
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	first := true
	client.onList = func() {
		if first {
			first = false
			once.Do(func() { close(entered) })
			<-release
			panic("documenta client blew up")
		}
	}
	folders := platformAnchorFolders(t, client)
	recordType := &models.PlatformRecordType{ID: uuid.New(), Key: "platform_directive", Name: "Directive"}

	go func() {
		defer func() { _ = recover() }()
		folders.anchorFor(context.Background(), recordType)
	}()
	<-entered

	// This caller is parked on the leader's resolution when the leader panics.
	waited := make(chan struct {
		id  string
		err error
	}, 1)
	go func() {
		id, err := folders.anchorFor(context.Background(), recordType)
		waited <- struct {
			id  string
			err error
		}{id, err}
	}()
	// Give the waiter time to reach the wait, then let the leader panic.
	time.Sleep(50 * time.Millisecond)
	close(release)

	select {
	case got := <-waited:
		// The waiter may inherit the failure or retry and succeed; what it
		// must never do is come back with an empty id and no error.
		if got.err == nil && got.id == "" {
			t.Errorf("a waiter got an empty anchor id with no error; it would file its record at the workspace root")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("the waiter never woke: the panicking leader never closed its done channel")
	}
	if id, ok := folders.anchors[recordType.ID]; ok && id == "" {
		t.Errorf("the panicking resolution memoised %q as this type's anchor", id)
	}
}

// TestPlatformAWaiterDoesNotInheritTheLeadersCancellation covers the retry. Sharing
// one resolution means sharing its error, and a leader whose own HTTP request
// was cancelled fails with a context error that has nothing to do with the
// waiter. Without the retry a perfectly healthy create would be filed
// folderless and its history row would blame a cancellation that happened to
// ANOTHER request — a false reason on the record, which is the failure this
// whole design exists to avoid.
func TestPlatformAWaiterDoesNotInheritTheLeadersCancellation(t *testing.T) {
	client := &platformFakeDocumenta{}
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	first := true
	client.onList = func() {
		if first {
			first = false
			once.Do(func() { close(entered) })
			<-release
		}
	}
	// The leader's listing fails the way a cancelled request's would.
	client.listErr = context.Canceled
	folders := platformAnchorFolders(t, client)
	recordType := &models.PlatformRecordType{ID: uuid.New(), Key: "platform_directive", Name: "Directive"}

	go func() { folders.anchorFor(leaderCtx, recordType) }()
	<-entered

	// A healthy second caller parks on the leader's resolution.
	waited := make(chan struct {
		id  string
		err error
	}, 1)
	go func() {
		id, err := folders.anchorFor(context.Background(), recordType)
		waited <- struct {
			id  string
			err error
		}{id, err}
	}()
	time.Sleep(50 * time.Millisecond)
	// The leader's request goes away; its listing comes back cancelled.
	cancelLeader()
	client.mu.Lock()
	client.listErr = nil // Documenta itself was never unwell
	client.mu.Unlock()
	close(release)

	select {
	case got := <-waited:
		if got.err != nil {
			t.Fatalf("the healthy waiter failed with %v, want it to retry rather than adopt the leader's cancellation", got.err)
		}
		if got.id == "" {
			t.Errorf("the waiter got no anchor")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("the waiter never returned")
	}
	if len(client.lists) != 2 {
		t.Errorf("ListFiles calls = %d, want 2: the leader's cancelled one, then the waiter's own", len(client.lists))
	}
}

// referenceFixture builds a directive -> plan chain for "EO-DIR-YYYY-NNN-A#".
func platformRefChain(t *testing.T, f *platformSvcFixture, planRefs ...string) (dir *models.PlatformRecord, plans []*models.PlatformRecord) {
	t.Helper()
	f.recordType.ReferenceMode = models.PlatformReferenceModeParent
	f.recordType.ReferencePattern = "EO-DIR-YYYY-NNN-A#"
	dir = &models.PlatformRecord{ID: uuid.New(), Reference: "EO-DIR-2026-001"}
	f.records.stored[dir.ID] = dir
	for _, r := range planRefs {
		p := &models.PlatformRecord{ID: uuid.New(), Reference: r, ParentRecordID: &dir.ID}
		f.records.stored[p.ID] = p
		plans = append(plans, p)
	}
	return
}

func TestAllocateReference_AssignmentUnderDirectiveIsUnchanged(t *testing.T) {
	f := platformNewSvcFixture(t)
	dir, _ := platformRefChain(t, f)
	s := f.svc.(*platformRecordService)
	rec := &models.PlatformRecord{}
	if err := s.allocateReference(context.Background(), rec, f.recordType, dir); err != nil {
		t.Fatal(err)
	}
	if rec.Reference != "EO-DIR-2026-001-A1" {
		t.Errorf("reference = %q", rec.Reference)
	}
}

func TestAllocateReference_AssignmentUnderPlanNumbersFromTheDirective(t *testing.T) {
	f := platformNewSvcFixture(t)
	_, plans := platformRefChain(t, f, "EO-DIR-2026-001-P1", "EO-DIR-2026-001-P2")
	s := f.svc.(*platformRecordService)
	// Two assignments under DIFFERENT plans of one directive, plus one directly
	// under the directive, share the directive's counter.
	var got []string
	for _, p := range []*models.PlatformRecord{plans[1], plans[0], plans[1]} {
		rec := &models.PlatformRecord{}
		if err := s.allocateReference(context.Background(), rec, f.recordType, p); err != nil {
			t.Fatal(err)
		}
		got = append(got, rec.Reference)
	}
	want := []string{"EO-DIR-2026-001-A1", "EO-DIR-2026-001-A2", "EO-DIR-2026-001-A3"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %v, want %v", got, want)
			break
		}
	}
	if len(f.sequences.counters) != 1 {
		t.Errorf("counters = %v, want one shared scope", f.sequences.counters)
	}
}

func TestAllocateReference_RefusesWhenNoAncestorFits(t *testing.T) {
	f := platformNewSvcFixture(t)
	f.recordType.ReferenceMode = models.PlatformReferenceModeParent
	f.recordType.ReferencePattern = "EO-DIR-YYYY-NNN-A#"
	root := &models.PlatformRecord{ID: uuid.New(), Reference: "EO-X-1-2-3"}
	mid := &models.PlatformRecord{ID: uuid.New(), Reference: "EO-X-1-2-3-P1", ParentRecordID: &root.ID}
	f.records.stored[root.ID], f.records.stored[mid.ID] = root, mid
	s := f.svc.(*platformRecordService)
	err := s.allocateReference(context.Background(), &models.PlatformRecord{}, f.recordType, mid)
	if err == nil {
		t.Fatal("want refusal")
	}
	for _, w := range []string{"EO-DIR-YYYY-NNN-A#", "4 segments", "EO-X-1-2-3-P1"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q lacks %q", err, w)
		}
	}
	if len(f.sequences.scopes) != 0 {
		t.Errorf("a number was burned: %v", f.sequences.scopes)
	}
}

func TestAllocateReference_ResolvesAgainstTheNearestFittingAncestor(t *testing.T) {
	f := platformNewSvcFixture(t)
	f.recordType.ReferenceMode = models.PlatformReferenceModeParent
	f.recordType.ReferencePattern = "EO-DIR-YYYY-NNN-A#"
	// Two ancestors fit (4 segments), at different depths, with a 5-segment
	// record between and below them. The nearest is ZZ-ZZ-2026-009.
	root := &models.PlatformRecord{ID: uuid.New(), Reference: "EO-DIR-2026-001"}
	mid5 := &models.PlatformRecord{ID: uuid.New(), Reference: "EO-DIR-2026-001-P1", ParentRecordID: &root.ID}
	mid4 := &models.PlatformRecord{ID: uuid.New(), Reference: "ZZ-ZZ-2026-009", ParentRecordID: &mid5.ID}
	leaf := &models.PlatformRecord{ID: uuid.New(), Reference: "ZZ-ZZ-2026-009-Q1", ParentRecordID: &mid4.ID}
	for _, r := range []*models.PlatformRecord{root, mid5, mid4, leaf} {
		f.records.stored[r.ID] = r
	}
	rec := &models.PlatformRecord{}
	if err := f.svc.(*platformRecordService).allocateReference(context.Background(), rec, f.recordType, leaf); err != nil {
		t.Fatal(err)
	}
	if rec.Reference != "ZZ-ZZ-2026-009-A1" {
		t.Errorf("reference = %q, want it numbered from the NEAREST fitting ancestor ZZ-ZZ-2026-009", rec.Reference)
	}
}

// A create the link type refuses must not draw a number: the ancestor walk
// finds a fitting ancestor above a wrong-type parent, so numbering first would
// advance that ancestor's live counter for a record that is never written.
func TestCreateRefusedByTheLinkTypeBurnsNoNumber(t *testing.T) {
	f := platformNewSvcFixture(t)
	f.recordType.ReferenceMode = models.PlatformReferenceModeParent
	f.recordType.ReferencePattern = "EO-PRG-YYYY-NNN-A#"
	lt := &models.PlatformLinkType{ID: uuid.New(), Key: "covers_item", Label: "Covers", Cardinality: models.PlatformCardinalityOne}
	prog := platformSvcParent(t, f, lt, nil, "") // only target type: the programme
	plan := &models.PlatformRecord{
		ID: uuid.New(), RecordTypeID: uuid.New(), Reference: "EO-PRG-2026-007-P1",
		SubjectAr: "خطة", ParentRecordID: &prog.ID,
	}
	f.records.stored[plan.ID] = plan
	create := func(parent *models.PlatformRecord) (*models.PlatformRecord, error) {
		return f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
			RecordTypeID: f.recordType.ID, ParentRecordID: &parent.ID,
			ParentLinkTypeKey: "covers_item", Values: map[string]any{"subject_ar": "بند"},
		}, f.actor)
	}
	for i := 0; i < 2; i++ {
		if _, err := create(plan); err == nil {
			t.Fatal("create under a wrong-type parent succeeded")
		}
	}
	if len(f.sequences.scopes) != 0 {
		t.Fatalf("a refused create drew numbers: %v", f.sequences.scopes)
	}
	rec, err := create(prog)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Reference != "EO-PRG-2026-007-A1" {
		t.Errorf("reference = %q, want A1 (nothing burned)", rec.Reference)
	}
}

// The headline behaviour of the reference work, end to end through Create with
// the fakes: an Assignment may hang from an Execution Plan, and numbers from
// the Directive it descends from, on the Directive's counter.
func TestCreateAssignmentUnderExecutionPlanNumbersFromTheDirective(t *testing.T) {
	f := platformNewSvcFixture(t)
	dirType := f.recordType
	// The plan and assignment types inherit the directive's fields (the
	// fixture's definitions live on it), as the pilot's child types do.
	mk := func(key, pattern string) *models.PlatformRecordType {
		ty := f.types.add(&models.PlatformRecordType{
			Key: key, Name: key, IsActive: true, ParentTypeID: &dirType.ID,
			ReferenceMode: models.PlatformReferenceModeParent, ReferencePattern: pattern,
		})
		wf := platformWfBound("wf-"+key, &ty.ID, "incident")
		wf.States = []models.WorkflowState{f.initial}
		f.workflows.workflows = append(f.workflows.workflows, wf)
		return ty
	}
	planType := mk("platform_execution_plan", "EO-DIR-YYYY-NNN-P#")
	asgType := mk("platform_assignment", "EO-DIR-YYYY-NNN-A#")
	f.types.linkTypes["plan_parent"] = &models.PlatformLinkType{
		ID: uuid.New(), Key: "plan_parent", Label: "Plan of",
		SourceTypeIDs: platformLinkTypeIDs(t, []string{planType.ID.String()}),
		TargetTypeIDs: platformLinkTypeIDs(t, []string{dirType.ID.String()}),
		Cardinality:   models.PlatformCardinalityOne,
	}
	f.types.linkTypes["asg_parent"] = &models.PlatformLinkType{
		ID: uuid.New(), Key: "asg_parent", Label: "Assignment of",
		SourceTypeIDs: platformLinkTypeIDs(t, []string{asgType.ID.String()}),
		TargetTypeIDs: platformLinkTypeIDs(t, []string{dirType.ID.String(), planType.ID.String()}),
		Cardinality:   models.PlatformCardinalityOne,
	}
	ctx := context.Background()
	create := func(ty *models.PlatformRecordType, parent *models.PlatformRecord, link string) *models.PlatformRecord {
		t.Helper()
		req := &models.PlatformRecordCreateRequest{RecordTypeID: ty.ID, Values: map[string]any{"subject_ar": "x"}}
		if parent != nil {
			req.ParentRecordID, req.ParentLinkTypeKey = &parent.ID, link
		}
		rec, err := f.svc.Create(ctx, req, f.actor)
		if err != nil {
			t.Fatalf("create %s: %v", ty.Key, err)
		}
		return rec
	}
	dir := create(dirType, nil, "")
	plan := create(planType, dir, "plan_parent")
	if want := dir.Reference + "-P1"; plan.Reference != want {
		t.Fatalf("plan reference = %q, want %q", plan.Reference, want)
	}
	a1 := create(asgType, plan, "asg_parent")
	a2 := create(asgType, plan, "asg_parent")
	a3 := create(asgType, dir, "asg_parent") // directly under the directive: same counter
	for i, got := range []string{a1.Reference, a2.Reference, a3.Reference} {
		if want := fmt.Sprintf("%s-A%d", dir.Reference, i+1); got != want {
			t.Errorf("assignment %d reference = %q, want %q", i+1, got, want)
		}
	}
}
