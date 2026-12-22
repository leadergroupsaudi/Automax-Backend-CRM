package repository

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// No database: GORM builds the statement without running it, so what a report's
// filters and sort become is asserted on the SQL.
func platformReportSQL(t *testing.T, rq PlatformReportQuery) string {
	t.Helper()
	db := platformDryRunDB(t)
	if rq.Scope == nil {
		rq.Scope = &models.PlatformRecordFilter{UserID: uuid.New(), IsAdmin: true}
	}
	order, err := platformReportOrder(&rq)
	if err != nil {
		t.Fatalf("order: %v", err)
	}
	sql := db.ToSQL(func(tx *gorm.DB) *gorm.DB {
		q, err := applyPlatformRecordFilters(tx.Model(&models.PlatformRecord{}), rq.Scope)
		if err != nil {
			t.Fatalf("scope: %v", err)
		}
		q, err = applyPlatformReportFilters(q, &rq)
		if err != nil {
			t.Fatalf("filters: %v", err)
		}
		return q.Order(order).Find(&[]models.PlatformRecord{})
	})
	if sql == "" {
		t.Fatal("no SQL was generated")
	}
	return sql
}

// A report reads a type's own fields out of values, and the record's own
// columns off the table. Both have to work in one report: a lead report shows
// the reference next to the lead score.
func TestReportReadsValuesFieldsAndRecordColumns(t *testing.T) {
	sql := platformReportSQL(t, PlatformReportQuery{
		Columns: map[string]PlatformReportColumn{"lead_score": {Key: "lead_score", Type: PlatformReportNumber}},
		Filters: []models.ReportFilterConfig{
			{Field: "lead_score", Operator: "gte", Value: 50},
			{Field: "priority", Operator: "equals", Value: "high"},
		},
	})
	if !strings.Contains(sql, `"values"->>'lead_score'`) {
		t.Errorf("the report did not read lead_score out of values:\n%s", sql)
	}
	if !strings.Contains(sql, "::numeric") {
		t.Errorf("a number field was compared as text, so 9 sorts after 10:\n%s", sql)
	}
	if !strings.Contains(sql, "platform_records.priority") {
		t.Errorf("the report did not read priority off the record:\n%s", sql)
	}
}

// Visibility is not optional on an export surface.
func TestReportWithoutAScopeIsRefused(t *testing.T) {
	repo := &platformRecordRepository{db: platformDryRunDB(t)}
	_, _, err := repo.ReportRecords(context.Background(), PlatformReportQuery{})
	if !errors.Is(err, ErrPlatformReportUnscoped) {
		t.Fatalf("an unscoped report query returned %v, want ErrPlatformReportUnscoped", err)
	}
}

// The report query carries the register's own visibility predicate rather than
// a lookalike, so a caller cannot export what they cannot list.
func TestReportCarriesTheRegistersVisibility(t *testing.T) {
	sql := platformReportSQL(t, PlatformReportQuery{
		Scope: &models.PlatformRecordFilter{
			UserID:          uuid.New(),
			PermissionCodes: []string{"platform:crm_lead:view"},
		},
	})
	if !strings.Contains(sql, "visible_to") {
		t.Errorf("a non-admin report query is not restricted by visible_to:\n%s", sql)
	}
}

// A field key is interpolated into the jsonb path, so anything that is not an
// identifier is refused before a statement is built.
func TestReportRefusesAFieldKeyThatIsNotAnIdentifier(t *testing.T) {
	for _, key := range []string{`a'); DROP TABLE platform_records; --`, "Lead_Score", "", "lead score", "1lead"} {
		rq := PlatformReportQuery{Filters: []models.ReportFilterConfig{{Field: key, Operator: "equals", Value: "x"}}}
		if _, err := applyPlatformReportFilters(platformDryRunDB(t), &rq); !errors.Is(err, ErrPlatformReportBadField) {
			t.Errorf("field key %q returned %v, want ErrPlatformReportBadField", key, err)
		}
	}
}

// An operator nobody implemented must not pass as a filter that ran: a report
// that silently drops a filter hands someone the rows they excluded.
func TestReportRefusesAnUnsupportedOperator(t *testing.T) {
	rq := PlatformReportQuery{Filters: []models.ReportFilterConfig{{Field: "reference", Operator: "sounds_like", Value: "x"}}}
	if _, err := applyPlatformReportFilters(platformDryRunDB(t), &rq); !errors.Is(err, ErrPlatformReportBadField) {
		t.Errorf("an unsupported operator returned %v, want ErrPlatformReportBadField", err)
	}
}

// "Is empty" has to cover both ways a field can be empty, and it must not
// swallow the conditions ANDed before it.
func TestReportEmptyFilterIsParenthesisedAndCoversBothEmpties(t *testing.T) {
	sql := platformReportSQL(t, PlatformReportQuery{
		Filters: []models.ReportFilterConfig{
			{Field: "priority", Operator: "equals", Value: "high"},
			{Field: "territory_manager", Operator: "is_empty"},
		},
	})
	if !strings.Contains(sql, "IS NULL OR") || !strings.Contains(sql, "= '')") {
		t.Errorf("is_empty does not cover an absent key and a cleared one:\n%s", sql)
	}
	if !strings.Contains(sql, "((") && !strings.Contains(sql, " AND (") {
		t.Errorf("the OR is not parenthesised, so it swallows the filters before it:\n%s", sql)
	}
}

// Sorting by a type's own field is most of why a report exists; the register's
// four-key allow-list would make every CRM report sort by created_at.
func TestReportSortsByAValuesField(t *testing.T) {
	sql := platformReportSQL(t, PlatformReportQuery{
		Columns: map[string]PlatformReportColumn{"weighted_value": {Key: "weighted_value", Type: PlatformReportNumber}},
		Sort:    &models.ReportSortConfig{Field: "weighted_value", Direction: "desc"},
	})
	if !strings.Contains(sql, `"values"->>'weighted_value'`) || !strings.Contains(sql, "DESC") {
		t.Errorf("the report did not sort by weighted_value descending:\n%s", sql)
	}
	if !strings.Contains(sql, "platform_records.id DESC") {
		t.Errorf("no tiebreak, so paging can repeat or skip a row:\n%s", sql)
	}
}

func TestReportRefusesASortKeyThatIsNotAnIdentifier(t *testing.T) {
	rq := PlatformReportQuery{Sort: &models.ReportSortConfig{Field: "created_at; DROP TABLE x"}}
	if _, err := platformReportOrder(&rq); !errors.Is(err, ErrPlatformReportBadField) {
		t.Errorf("sort key returned %v, want ErrPlatformReportBadField", err)
	}
}

// A link points at a record its holder may not be allowed to read: an
// opportunity a salesperson owns can name an account owned by another body.
// Resolving those ids unscoped would print that account's reference and name
// into their report.
func TestSubjectResolutionIsRestrictedToWhatTheCallerCanSee(t *testing.T) {
	repo := &platformRecordRepository{db: platformDryRunDB(t)}
	if _, err := repo.SubjectsByID(context.Background(), nil, []uuid.UUID{uuid.New()}); !errors.Is(err, ErrPlatformReportUnscoped) {
		t.Fatalf("unscoped subject resolution returned %v, want ErrPlatformReportUnscoped", err)
	}

	sql := platformDryRunDB(t).ToSQL(func(tx *gorm.DB) *gorm.DB {
		scope := &models.PlatformRecordFilter{
			UserID:          uuid.New(),
			PermissionCodes: []string{"platform:crm_opportunity:view"},
		}
		q, err := applyPlatformRecordFilters(tx.Model(&models.PlatformRecord{}), scope)
		if err != nil {
			t.Fatalf("scope: %v", err)
		}
		return q.Where("platform_records.id IN ?", []uuid.UUID{uuid.New()}).Find(&[]models.PlatformRecord{})
	})
	if !strings.Contains(sql, "visible_to") {
		t.Errorf("the predicate subject resolution runs under does not restrict by visible_to:\n%s", sql)
	}
}

// A record type's report speaks the same operator dialect as every other data
// source: a filter means the same thing wherever it is pointed.
func TestReportOperatorsOnARecordTypeMatchTheBuilder(t *testing.T) {
	cols := map[string]PlatformReportColumn{
		"lead_score":     {Key: "lead_score", Type: PlatformReportNumber},
		"last_contacted": {Key: "last_contacted", Type: PlatformReportDate},
	}
	for _, c := range []struct{ operator, value, want string }{
		{"greater_than", "50", "::numeric >"},
		{"less_than_or_equal", "50", "::numeric <="},
		{"after", "2026-01-01", "::timestamptz >"},
		{"on_date", "2026-01-01", "::timestamptz >="},
	} {
		field := "lead_score"
		if strings.Contains(c.want, "timestamptz") {
			field = "last_contacted"
		}
		sql := platformReportSQL(t, PlatformReportQuery{
			Columns: cols,
			Filters: []models.ReportFilterConfig{{Field: field, Operator: c.operator, Value: c.value}},
		})
		if !strings.Contains(sql, c.want) {
			t.Errorf("operator %q did not reach the query (want %q):\n%s", c.operator, c.want, sql)
		}
	}

	sql := platformReportSQL(t, PlatformReportQuery{
		Filters: []models.ReportFilterConfig{{Field: "lead_source", Operator: "not_contains", Value: "web"}},
	})
	if !strings.Contains(sql, "IS NULL OR") || !strings.Contains(sql, "NOT ILIKE") {
		t.Errorf("not_contains dropped the records with no value:\n%s", sql)
	}
}

// A dashboard tile asked through the row endpoint adds up a PAGE of rows,
// which is the wrong number and looks like the right one. The aggregate
// answers it in the database - under the same visibility predicate the
// register uses, which is the whole reason it lives here and not at the
// HTTP boundary.
func TestAggregateRefusesWhatItCannotAnswer(t *testing.T) {
	repo := &platformRecordRepository{db: platformDryRunDB(t)}
	scope := &models.PlatformRecordFilter{UserID: uuid.New(), IsAdmin: true}

	if _, err := repo.ReportAggregate(context.Background(), PlatformAggregateQuery{}); !errors.Is(err, ErrPlatformReportUnscoped) {
		t.Errorf("an unscoped aggregate returned %v, want ErrPlatformReportUnscoped", err)
	}

	cases := []struct {
		name string
		q    PlatformAggregateQuery
		want error
	}{
		{"a metric nobody implemented",
			PlatformAggregateQuery{Scope: scope, Metric: "median", MetricField: "lead_score"},
			ErrPlatformAggregateBadMetric},
		{"a sum with nothing to sum",
			PlatformAggregateQuery{Scope: scope, Metric: PlatformAggregateSum},
			ErrPlatformAggregateBadMetric},
		{"a sum over text",
			PlatformAggregateQuery{Scope: scope, Metric: PlatformAggregateSum, MetricField: "reference"},
			ErrPlatformAggregateBadMetric},
		{"a group key that is not an identifier",
			PlatformAggregateQuery{Scope: scope, GroupBy: "state_id; DROP TABLE x"},
			ErrPlatformReportBadField},
	}
	for _, c := range cases {
		if _, err := repo.ReportAggregate(context.Background(), c.q); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, err, c.want)
		}
	}
}
