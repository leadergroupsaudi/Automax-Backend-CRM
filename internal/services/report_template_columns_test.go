package services

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/google/uuid"
)

// tableWith builds a one-table layout carrying the given columns.
func tableWith(columns ...models.TableColumn) *models.TemplateConfig {
	return &models.TemplateConfig{
		Elements: []models.TemplateElement{
			{ID: "main_table", Type: "table", Content: models.TableContent{Columns: columns}},
		},
	}
}

// firstTableColumns reads back the columns of a layout's first table.
func firstTableColumns(t *testing.T, template *models.TemplateConfig) []models.TableColumn {
	t.Helper()
	for _, element := range template.Elements {
		if element.Type != "table" {
			continue
		}
		contentJSON, err := json.Marshal(element.Content)
		if err != nil {
			t.Fatalf("marshal table content: %v", err)
		}
		var content models.TableContent
		if err := json.Unmarshal(contentJSON, &content); err != nil {
			t.Fatalf("unmarshal table content: %v", err)
		}
		return content.Columns
	}
	return nil
}

// fakeRowSource answers the catalogue question and nothing else.
type fakeRowSource struct {
	sources []models.DataSourceInfo
}

func (f *fakeRowSource) FetchRows(
	context.Context, string, []models.ReportFilterConfig, *models.ReportSortConfig, int, int,
) ([]map[string]interface{}, int64, error) {
	return nil, 0, nil
}

func (f *fakeRowSource) GetDataSources(context.Context) []models.DataSourceInfo {
	return f.sources
}

// fakeReportRepo answers FindByID; every other method of the repository is
// embedded and panics if this package ever starts calling it.
type fakeReportRepo struct {
	repository.ReportRepository
	report *models.Report
}

func (f *fakeReportRepo) FindByID(context.Context, uuid.UUID) (*models.Report, error) {
	return f.report, nil
}

func opportunitySource() []models.DataSourceInfo {
	return []models.DataSourceInfo{{
		Name:  "crm_opportunity",
		Label: "Opportunity",
		Fields: []models.DataSourceField{
			{Field: "reference", Label: "Reference"},
			{Field: "subject_en", Label: "Subject"},
			{Field: "subject_ar", Label: "Subject (Arabic)"},
			{Field: "state_id", Label: "Stage"},
			{Field: "assigned_user_id", Label: "Owner"},
			{Field: "owning_body_id", Label: "Team"},
			{Field: "priority", Label: "Priority"},
			{Field: "due_date", Label: "Due Date"},
			{Field: "closed_at", Label: "Closed At"},
			{Field: "created_at", Label: "Created At"},
		},
	}}
}

// reportOwner is the caller every test below is, unless it is testing what
// happens to someone who is not.
var reportOwner = uuid.New()

func savedReport(dataSource string, columns []models.ReportColumnConfig) *models.Report {
	raw, _ := json.Marshal(columns)
	return &models.Report{
		ID:          uuid.New(),
		DataSource:  dataSource,
		Columns:     string(raw),
		CreatedByID: reportOwner,
	}
}

// A layout whose table names no columns is the whole reason this exists: the
// seeded print layouts serve every record type, so they cannot name any.
func TestAnEmptyTableIsTheOneThatGetsFilled(t *testing.T) {
	if !templateTableNeedsColumns(tableWith()) {
		t.Error("a table with no columns should want columns")
	}
	if templateTableNeedsColumns(tableWith(models.TableColumn{Field: "reference"})) {
		t.Error("a table that names its columns should be left alone")
	}
	if templateTableNeedsColumns(&models.TemplateConfig{}) {
		t.Error("a layout with no table at all has no gap to fill")
	}
}

func TestTheDataSourceSuppliesColumnsWhenNoReportIsNamed(t *testing.T) {
	service := &reportTemplateService{rows: &fakeRowSource{sources: opportunitySource()}}
	template := tableWith()

	service.fillEmptyTableColumns(context.Background(), template, "crm_opportunity", "", reportOwner)

	columns := firstTableColumns(t, template)
	if len(columns) != templateFallbackColumnLimit {
		t.Fatalf("want %d columns, got %d", templateFallbackColumnLimit, len(columns))
	}
	if columns[0].Field != "reference" || columns[0].Label != "Reference" {
		t.Errorf("first column is %+v, want the data source's first field", columns[0])
	}
	// Two subject columns saying the same thing would spend a slot of eight,
	// and the core PDF fonts cannot draw the Arabic one at all.
	for _, col := range columns {
		if col.Field == "subject_ar" {
			t.Error("the default print chose the Arabic subject beside the English one")
		}
	}
	if columns[len(columns)-1].Field != "closed_at" {
		t.Errorf("last column is %q; skipping a field should promote the next one", columns[len(columns)-1].Field)
	}
	// Ten fields, eight columns: the cap holds and the renderer shares the
	// page evenly because nothing claimed a width.
	for _, col := range columns {
		if col.Width != 0 {
			t.Errorf("column %q claimed width %v; the fallback sizes nothing", col.Field, col.Width)
		}
	}
}

func TestTheNamedReportsColumnsWinOverTheDataSources(t *testing.T) {
	report := savedReport("crm_opportunity", []models.ReportColumnConfig{
		{Field: "reference", Label: "Reference", Visible: true, Width: 120},
		{Field: "estimated_value", Label: "Value", Visible: true, Width: 130},
		{Field: "probability", Label: "Probability", Visible: false, Width: 100},
	})
	service := &reportTemplateService{
		rows:       &fakeRowSource{sources: opportunitySource()},
		reportRepo: &fakeReportRepo{report: report},
	}
	template := tableWith()

	service.fillEmptyTableColumns(context.Background(), template, "crm_opportunity", report.ID.String(), reportOwner)

	columns := firstTableColumns(t, template)
	if len(columns) != 2 {
		t.Fatalf("want the report's 2 visible columns, got %d", len(columns))
	}
	if columns[0].Field != "reference" || columns[1].Field != "estimated_value" {
		t.Errorf("got %q and %q, want the report's own fields", columns[0].Field, columns[1].Field)
	}
	for _, col := range columns {
		if col.Field == "probability" {
			t.Error("a column the report hides was printed")
		}
	}
}

// Printing report X's columns against data source Y gives a page of empty
// columns, which reads as broken data rather than as the wrong report.
func TestAReportOnAnotherDataSourceIsRefused(t *testing.T) {
	report := savedReport("crm_lead", []models.ReportColumnConfig{
		{Field: "lead_source", Label: "Source", Visible: true, Width: 120},
	})
	service := &reportTemplateService{
		rows:       &fakeRowSource{sources: opportunitySource()},
		reportRepo: &fakeReportRepo{report: report},
	}
	template := tableWith()

	service.fillEmptyTableColumns(context.Background(), template, "crm_opportunity", report.ID.String(), reportOwner)

	columns := firstTableColumns(t, template)
	for _, col := range columns {
		if col.Field == "lead_source" {
			t.Fatal("a lead column was printed on an opportunity report")
		}
	}
	if len(columns) == 0 {
		t.Fatal("the data source should still have supplied columns")
	}
}

// A saved report sizes its columns in screen pixels. Stamped on as percentages
// they made every column wider than the page it had to fit.
func TestPixelWidthsBecomePercentagesOfThePage(t *testing.T) {
	report := savedReport("crm_opportunity", []models.ReportColumnConfig{
		{Field: "reference", Label: "Reference", Visible: true, Width: 120},
		{Field: "subject_en", Label: "Subject", Visible: true, Width: 220},
		{Field: "state_id", Label: "Stage", Visible: true, Width: 160},
	})
	service := &reportTemplateService{reportRepo: &fakeReportRepo{report: report}}
	template := tableWith()

	service.fillEmptyTableColumns(context.Background(), template, "crm_opportunity", report.ID.String(), reportOwner)

	columns := firstTableColumns(t, template)
	total := 0.0
	for _, col := range columns {
		if col.WidthUnit != "percent" {
			t.Errorf("column %q is sized in %q, which the renderer does not read", col.Field, col.WidthUnit)
		}
		if col.Width <= 0 || col.Width > 100 {
			t.Errorf("column %q is %v percent of the page", col.Field, col.Width)
		}
		total += col.Width
	}
	if total < 99 || total > 101 {
		t.Errorf("the columns cover %v percent of the page, want 100", total)
	}
	// 220 of 500 is the widest column, and stays the widest.
	if columns[1].Width <= columns[0].Width || columns[1].Width <= columns[2].Width {
		t.Error("normalising lost the report's own proportions")
	}
}

// Zero means "share what is left". Normalising it against weights would make
// it a column of no width - invisible rather than automatic.
func TestAnyUnsizedColumnMakesThemAllAutomatic(t *testing.T) {
	got := normalizeColumnWidths([]models.ColumnOverride{
		{Field: "a", Width: 120},
		{Field: "b", Width: 0},
		{Field: "c", Width: 160},
	})
	for _, col := range got {
		if col.Width != 0 {
			t.Errorf("column %q kept width %d; one unsized column makes the set automatic", col.Field, col.Width)
		}
	}
}

// The header loop used to guard the whole of applyTemplateOverrides, so a
// layout with no header threw its column overrides away.
func TestColumnsAreAppliedToALayoutWithNoHeader(t *testing.T) {
	template := tableWith()
	applyTemplateOverrides(template, &models.TemplateOverrides{
		Columns: []models.ColumnOverride{{Field: "reference", Label: "Reference", Width: 100}},
	})

	columns := firstTableColumns(t, template)
	if len(columns) != 1 || columns[0].Field != "reference" {
		t.Fatalf("got %+v, want the one override column", columns)
	}
}

// Overrides are the caller's own answer, so the fallback must not touch them.
func TestTheFallbackLeavesAFilledTableAlone(t *testing.T) {
	service := &reportTemplateService{rows: &fakeRowSource{sources: opportunitySource()}}
	template := tableWith(models.TableColumn{Field: "win_reason", Label: "Why won", Width: 100, WidthUnit: "percent"})

	service.fillEmptyTableColumns(context.Background(), template, "crm_opportunity", "", reportOwner)

	columns := firstTableColumns(t, template)
	if len(columns) != 1 || columns[0].Field != "win_reason" {
		t.Fatalf("got %+v, want the table's own column untouched", columns)
	}
}

// Naming someone else's private report and reading its columns off the printed
// page is still reading it.
func TestAPrivateReportIsNotReadableByNamingItOnAPrint(t *testing.T) {
	report := savedReport("crm_opportunity", []models.ReportColumnConfig{
		{Field: "margin_percent", Label: "Margin", Visible: true, Width: 120},
	})
	service := &reportTemplateService{
		rows:       &fakeRowSource{sources: opportunitySource()},
		reportRepo: &fakeReportRepo{report: report},
	}
	template := tableWith()

	service.fillEmptyTableColumns(context.Background(), template, "crm_opportunity", report.ID.String(), uuid.New())

	for _, col := range firstTableColumns(t, template) {
		if col.Field == "margin_percent" {
			t.Fatal("a stranger's private report supplied the columns")
		}
	}
}

// A report its owner marked public is readable by anyone, the same rule the
// saved-report endpoint applies.
func TestAPublicReportIsReadableByAnyone(t *testing.T) {
	report := savedReport("crm_opportunity", []models.ReportColumnConfig{
		{Field: "margin_percent", Label: "Margin", Visible: true, Width: 120},
	})
	report.IsPublic = true
	service := &reportTemplateService{
		rows:       &fakeRowSource{sources: opportunitySource()},
		reportRepo: &fakeReportRepo{report: report},
	}
	template := tableWith()

	service.fillEmptyTableColumns(context.Background(), template, "crm_opportunity", report.ID.String(), uuid.New())

	columns := firstTableColumns(t, template)
	if len(columns) != 1 || columns[0].Field != "margin_percent" {
		t.Fatalf("got %+v, want the public report's own column", columns)
	}
}
