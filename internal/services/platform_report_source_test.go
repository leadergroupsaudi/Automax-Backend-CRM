package services

import (
	"context"
	"errors"
	"testing"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/automax/backend/pkg/constants"
	cstmContext "github.com/automax/backend/pkg/context"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// Only the four batched name readers are used by row building; embedding the
// interface means anything else panics rather than returning a quiet zero.
type reportNameRepo struct {
	repository.PlatformRecordRepository
	users    map[uuid.UUID]string
	bodies   map[uuid.UUID][2]string
	states   map[uuid.UUID][2]string
	subjects map[uuid.UUID][2]string
}

func (f *reportNameRepo) UserNames(context.Context, []uuid.UUID) (map[uuid.UUID]string, error) {
	return f.users, nil
}
func (f *reportNameRepo) BodyNames(context.Context, []uuid.UUID) (map[uuid.UUID][2]string, error) {
	return f.bodies, nil
}
func (f *reportNameRepo) StateNames(context.Context, []uuid.UUID) (map[uuid.UUID][2]string, error) {
	return f.states, nil
}
func (f *reportNameRepo) SubjectsByID(context.Context, *models.PlatformRecordFilter, []uuid.UUID) (map[uuid.UUID][2]string, error) {
	return f.subjects, nil
}

// A CRM type declares assigned_user_id and subject_en as its own fields -
// that is how a type maps a field onto an engine column - but the engine
// stores them in the COLUMN, not in values. Reading them out of values
// returned nothing, so every reference, name and owner in the first export of
// a record type came back empty.
func TestRecordColumnsBeatFieldDefsOfTheSameKey(t *testing.T) {
	owner, state := uuid.New(), uuid.New()
	repo := &reportNameRepo{
		users:  map[uuid.UUID]string{owner: "Layla Al Otaibi"},
		states: map[uuid.UUID][2]string{state: {"Qualifying", "تأهيل"}},
		bodies: map[uuid.UUID][2]string{}, subjects: map[uuid.UUID][2]string{},
	}
	s := &reportService{platformRecords: repo}

	rec := models.PlatformRecord{
		ID: uuid.New(), Reference: "LEAD-2026-00003", SubjectEn: "Faisal Nasser Al Harbi",
		AssignedUserID: &owner, StateID: &state, CreatedByID: owner,
		Values: datatypes.JSON(`{"lead_score":100}`),
	}
	fields := []models.PlatformFieldDef{
		{Key: "subject_en", Kind: models.PlatformKindText},
		{Key: "assigned_user_id", Kind: models.PlatformKindUser},
		{Key: "lead_score", Kind: models.PlatformKindNumber},
	}

	rows, err := s.platformReportRows(context.Background(), &models.PlatformRecordFilter{}, []models.PlatformRecord{rec}, fields)
	if err != nil {
		t.Fatalf("build rows: %v", err)
	}
	row := rows[0]
	if row["reference"] != "LEAD-2026-00003" {
		t.Errorf("reference is %v, want the record's own column", row["reference"])
	}
	if row["subject_en"] != "Faisal Nasser Al Harbi" {
		t.Errorf("subject_en is %v; a field def of the same key emptied the column", row["subject_en"])
	}
	if row["assigned_user_id"] != "Layla Al Otaibi" {
		t.Errorf("assigned_user_id is %v, want the owner's name", row["assigned_user_id"])
	}
	if row["state_id"] != "Qualifying" {
		t.Errorf("state_id is %v, want the state's name", row["state_id"])
	}
	if row["lead_score"] != float64(100) {
		t.Errorf("lead_score is %v, want the stored value", row["lead_score"])
	}
}

// A link column has to read as the record it points at. A UUID in a
// spreadsheet cell is not a report.
func TestLinkAndListValuesRenderAsTextSomeoneCanRead(t *testing.T) {
	account := uuid.New()
	subjects := map[uuid.UUID][2]string{account: {"ACC-00003", "Rawabi Holding"}}

	got := platformReportValue(
		models.PlatformFieldDef{Key: "account", Kind: models.PlatformKindLink},
		account.String(), nil, nil, nil, subjects)
	if got != "ACC-00003 - Rawabi Holding" {
		t.Errorf("a link rendered as %v, want its reference and subject", got)
	}

	// A link the caller cannot resolve says so; printing the id would leak
	// that the record exists.
	hidden := uuid.New()
	if got := platformReportValue(
		models.PlatformFieldDef{Key: "account", Kind: models.PlatformKindLink},
		hidden.String(), nil, nil, nil, subjects); got != platformReportUnresolved {
		t.Errorf("an unreadable link rendered as %v, want a placeholder", got)
	}

	got = platformReportValue(
		models.PlatformFieldDef{Key: "competitors", Kind: models.PlatformKindMultiSelect},
		[]any{"acme", "globex"}, nil, nil, nil, nil)
	if got != "acme, globex" {
		t.Errorf("a list rendered as %v, want a readable list", got)
	}
}

// Every reader of a report row - the preview table, the spreadsheet, the PDF -
// looks a value up by its column's LABEL. Rows keyed by field name are rows of
// empty cells.
func TestRowsAreKeyedByTheColumnLabel(t *testing.T) {
	rows := []map[string]interface{}{{"reference": "OPP-2026-00003", "weighted_value": 1080000}}
	ctx := context.WithValue(context.Background(), constants.ContextKeys.REPORT_COLUMNS,
		[]models.ColumnField{
			{Field: "reference", Label: "Reference"},
			{Field: "weighted_value", Label: "Weighted"},
			{Field: "not_a_field", Label: "Missing"},
		})

	got := platformReportLabelled(ctx, rows)[0]
	if got["Reference"] != "OPP-2026-00003" || got["Weighted"] != 1080000 {
		t.Errorf("rows are not keyed by label: %v", got)
	}
	if _, present := got["Missing"]; !present {
		t.Error("a column the type does not have vanished; it should appear empty")
	}
	if _, leaked := got["reference"]; leaked {
		t.Errorf("the field key is still a key, so the row has two of everything: %v", got)
	}
}

// A caller that named no columns gets the rows as they are, rather than
// nothing at all.
func TestRowsWithoutRequestedColumnsStayKeyedByField(t *testing.T) {
	rows := []map[string]interface{}{{"reference": "OPP-2026-00003"}}
	got := platformReportLabelled(context.Background(), rows)
	if got[0]["reference"] != "OPP-2026-00003" {
		t.Errorf("rows were emptied when no columns were requested: %v", got)
	}
}

// With no platform source wired the engine is off, and a record type is simply
// not a data source - reported as the caller's mistake, not a crash.
func TestRecordTypesAreNotDataSourcesWhenTheEngineIsOff(t *testing.T) {
	s := &reportService{}
	_, _, err := s.platformQuery(context.Background(), "crm_lead", nil, nil, 1, 10)
	if err == nil {
		t.Fatal("a record type resolved with no platform source wired")
	}
	if !errors.Is(err, ErrUnsupportedDataSource) {
		t.Errorf("got %v, want ErrUnsupportedDataSource", err)
	}
}

// The catalogue tells the builder which columns exist; the row builder decides
// which ones arrive. If they disagree, someone picks a column and gets an empty
// one with nothing to say why - which is how change_reason and
// parent_record_id were offered and never delivered.
func TestEveryOfferedColumnIsAColumnTheRowsCarry(t *testing.T) {
	repo := &reportNameRepo{
		users: map[uuid.UUID]string{}, bodies: map[uuid.UUID][2]string{},
		states: map[uuid.UUID][2]string{}, subjects: map[uuid.UUID][2]string{},
	}
	s := &reportService{platformRecords: repo}

	// A type declaring one of each interesting shape, including keys that are
	// also record columns - which is how a type maps a field onto one.
	fields := []models.PlatformFieldDef{
		{Key: "subject_en", Label: "Name", Kind: models.PlatformKindText},
		{Key: "assigned_user_id", Label: "Owner", Kind: models.PlatformKindUser},
		{Key: "change_reason", Label: "Change reason", Kind: models.PlatformKindLongText},
		{Key: "parent_record_id", Label: "Parent", Kind: models.PlatformKindLink},
		{Key: "lead_score", Label: "Score", Kind: models.PlatformKindNumber},
		{Key: "account", Label: "Account", Kind: models.PlatformKindLink},
		{Key: "documenta_folder_id", Label: "Folder", Kind: models.PlatformKindText},
	}

	rows, err := s.platformReportRows(context.Background(), &models.PlatformRecordFilter{},
		[]models.PlatformRecord{{ID: uuid.New(), Reference: "LEAD-2026-00001"}}, fields)
	if err != nil {
		t.Fatalf("build rows: %v", err)
	}
	row := rows[0]

	for _, offered := range platformDataSourceFields(fields) {
		if _, present := row[offered.Field]; !present {
			t.Errorf("the builder offers %q (%s) but no row carries it", offered.Field, offered.Label)
		}
	}

	// And the other way: the two internal ids are not worth offering.
	for _, hidden := range []string{"id", "record_type_id", "documenta_folder_id"} {
		for _, offered := range platformDataSourceFields(fields) {
			if offered.Field == hidden {
				t.Errorf("%q is storage, not information; it should not be offered as a column", hidden)
			}
		}
	}
}

// A record column and a field def of the same key must appear once, or the
// column picker shows two of everything the type maps onto the engine.
func TestOfferedColumnsHaveNoDuplicates(t *testing.T) {
	fields := []models.PlatformFieldDef{
		{Key: "subject_en", Label: "Name", Kind: models.PlatformKindText},
		{Key: "reference", Label: "Ref", Kind: models.PlatformKindAutoNumber},
		{Key: "lead_score", Label: "Score", Kind: models.PlatformKindNumber},
	}
	seen := map[string]bool{}
	for _, f := range platformDataSourceFields(fields) {
		if seen[f.Field] {
			t.Errorf("%q is offered twice", f.Field)
		}
		seen[f.Field] = true
	}
}

// A caller the server could not resolve may report on nothing. Listing every
// type instead would hand an unidentified caller the shape of the whole
// metamodel - every type key, every field label - which is the map, if not the
// territory.
func TestTheCatalogueOffersNoTypesWithoutAScope(t *testing.T) {
	s := &reportService{platformTypes: &catalogueTypeRepo{}}
	if got := s.platformDataSources(context.Background()); len(got) != 0 {
		t.Fatalf("an unscoped caller was offered %d record type(s), want none", len(got))
	}
}

// A non-admin is offered only the types their permission codes name.
func TestTheCatalogueOffersOnlyTypesTheCallerCanView(t *testing.T) {
	repo := &catalogueTypeRepo{types: []models.PlatformRecordType{
		{ID: uuid.New(), Key: "crm_lead", Name: "Lead"},
		{ID: uuid.New(), Key: "crm_account", Name: "Account"},
		{ID: uuid.New(), Key: "crm_base", Name: "Base", IsAbstract: true},
	}}
	s := &reportService{platformTypes: repo}

	ctx := cstmContext.WithPlatformReportScope(context.Background(), &models.PlatformRecordFilter{
		PermissionCodes: []string{"platform:crm_lead:view"},
	})
	got := s.platformDataSources(ctx)
	if len(got) != 1 || got[0].Name != "crm_lead" {
		t.Fatalf("offered %v, want only crm_lead", platformSourceNames(got))
	}

	// An admin sees every concrete type, and never the abstract one.
	ctx = cstmContext.WithPlatformReportScope(context.Background(), &models.PlatformRecordFilter{IsAdmin: true})
	got = s.platformDataSources(ctx)
	if len(got) != 2 {
		t.Fatalf("an admin was offered %v, want both concrete types and no abstract one", platformSourceNames(got))
	}
}

func platformSourceNames(sources []models.DataSourceInfo) []string {
	out := make([]string, 0, len(sources))
	for _, s := range sources {
		out = append(out, s.Name)
	}
	return out
}

type catalogueTypeRepo struct {
	repository.PlatformRecordTypeRepository
	types []models.PlatformRecordType
}

func (f *catalogueTypeRepo) List(context.Context) ([]models.PlatformRecordType, error) {
	return f.types, nil
}
func (f *catalogueTypeRepo) Ancestors(context.Context, *models.PlatformRecordType) ([]models.PlatformRecordType, error) {
	return nil, nil
}
func (f *catalogueTypeRepo) FieldDefs(context.Context, []uuid.UUID) ([]models.PlatformFieldDef, error) {
	return nil, nil
}

// A pipeline board grouped by stage must say "Qualifying", not a UUID - and
// it keeps the id so a tile can link back to the records behind it.
func TestAggregateGroupsAreNamed(t *testing.T) {
	stage, missing := uuid.New(), uuid.New()
	repo := &reportNameRepo{
		states: map[uuid.UUID][2]string{stage: {"Qualifying", "تأهيل"}},
		users:  map[uuid.UUID]string{}, bodies: map[uuid.UUID][2]string{},
		subjects: map[uuid.UUID][2]string{},
	}
	s := &reportService{platformRecords: repo}
	total := 1412500.0

	got := s.platformNameGroups(context.Background(), &models.PlatformRecordFilter{}, "state_id", nil,
		[]repository.PlatformAggregateRow{
			{Group: stage.String(), Count: 2, Value: &total},
			{Group: missing.String(), Count: 1},
		})

	if got[0].Group != "Qualifying" || got[0].GroupID != stage.String() {
		t.Errorf("group is %q (id %q), want the stage's name and its id", got[0].Group, got[0].GroupID)
	}
	if got[0].Value == nil || *got[0].Value != total {
		t.Errorf("the metric did not survive naming: %v", got[0].Value)
	}
	// A stage the caller cannot read is a placeholder, not a bare UUID.
	if got[1].Group != platformReportUnresolved {
		t.Errorf("an unreadable group is %q, want a placeholder", got[1].Group)
	}
}

// A group key that is not an id is already its own label: a dropdown's stored
// code is what the record holds, and naming would have nothing to look up.
func TestAggregateGroupsThatAreNotIdsAreLeftAlone(t *testing.T) {
	s := &reportService{platformRecords: &reportNameRepo{}}
	got := s.platformNameGroups(context.Background(), &models.PlatformRecordFilter{}, "lead_source", nil,
		[]repository.PlatformAggregateRow{{Group: "website", Count: 3}})
	if got[0].Group != "website" || got[0].GroupID != "" {
		t.Errorf("group is %q (id %q), want it untouched", got[0].Group, got[0].GroupID)
	}
}

// A group that is a LINK is labelled by the record's subject. The pair the
// repository returns for a linked record is {reference, subject} rather than
// {name, name_ar}, so the general flattening — first of a bilingual pair —
// produced a chart of references: TERR-0004 where "Central Region" was meant.
func TestLinkGroupsAreNamedByTheirSubject(t *testing.T) {
	named, unnamed := uuid.New(), uuid.New()
	repo := &reportNameRepo{
		states: map[uuid.UUID][2]string{}, users: map[uuid.UUID]string{},
		bodies: map[uuid.UUID][2]string{},
		subjects: map[uuid.UUID][2]string{
			named: {"TERR-0004", "Central Region"},
			// A record saved without a subject still has to be called
			// something, and its reference is the only thing left.
			unnamed: {"TERR-0009", "   "},
		},
	}
	s := &reportService{platformRecords: repo}

	got := s.platformNameGroups(context.Background(), &models.PlatformRecordFilter{}, "territory",
		map[string]models.PlatformFieldDef{
			"territory": {Key: "territory", Kind: models.PlatformKindLink},
		},
		[]repository.PlatformAggregateRow{
			{Group: named.String(), Count: 3},
			{Group: unnamed.String(), Count: 1},
		})

	if got[0].Group != "Central Region" {
		t.Errorf("group is %q, want the subject %q", got[0].Group, "Central Region")
	}
	if got[0].GroupID != named.String() {
		t.Errorf("group id is %q, want the record's id", got[0].GroupID)
	}
	if got[1].Group != "TERR-0009" {
		t.Errorf("a subjectless record is %q, want its reference", got[1].Group)
	}
}
