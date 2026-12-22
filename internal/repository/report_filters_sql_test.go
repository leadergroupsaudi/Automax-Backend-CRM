package repository

import (
	"context"
	"strings"
	"testing"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/pkg/constants"
	"gorm.io/gorm"
)

// No database needed: GORM builds the statement without running it, so what
// applyFilters turns a set of report filters into is asserted on the SQL.
func reportSQLFor(t *testing.T, ctx context.Context, filters []models.ReportFilterConfig) string {
	t.Helper()
	db := platformDryRunDB(t)
	repo := &reportRepository{db: db}
	sql := db.ToSQL(func(tx *gorm.DB) *gorm.DB {
		return repo.applyFilters(ctx, tx.Table("users"), filters).Find(&[]map[string]interface{}{})
	})
	if sql == "" {
		t.Fatal("no SQL was generated")
	}
	return sql
}

func withDataSource(name string) context.Context {
	return context.WithValue(context.Background(), constants.ContextKeys.REPORT_DATA_SOURCE, name)
}

// A report on a non-incident source must filter on that source's own columns.
// applyFilters falls back to the incident map when the context does not name
// the data source, and an incident map has no "email" — so the filter was
// dropped with a log line and the report returned every row.
func TestFiltersUseTheRequestedDataSourcesFields(t *testing.T) {
	filters := []models.ReportFilterConfig{{Field: "email", Operator: "contains", Value: "@leader"}}

	sql := reportSQLFor(t, withDataSource("users"), filters)
	if !strings.Contains(sql, "users.email") {
		t.Errorf("a users report did not filter on users.email:\n%s", sql)
	}

	// The fallback this guards against, pinned so a change to it is deliberate.
	bare := reportSQLFor(t, context.Background(), filters)
	if strings.Contains(bare, "users.email") {
		t.Errorf("expected the incident fallback to drop an unknown field, got:\n%s", bare)
	}
}

// The builder labels these "Is empty" / "Is not empty". The query speaks SQL,
// and an operator it does not know is dropped — a filter that silently does
// nothing returns rows the person asked to exclude.
func TestBuilderEmptyOperatorsBecomeNullChecks(t *testing.T) {
	ctx := withDataSource("users")

	sql := reportSQLFor(t, ctx, []models.ReportFilterConfig{{Field: "phone", Operator: "is_empty"}})
	if !strings.Contains(sql, "users.phone IS NULL") {
		t.Errorf("is_empty did not become IS NULL:\n%s", sql)
	}

	sql = reportSQLFor(t, ctx, []models.ReportFilterConfig{{Field: "phone", Operator: "is_not_empty"}})
	if !strings.Contains(sql, "users.phone IS NOT NULL") {
		t.Errorf("is_not_empty did not become IS NOT NULL:\n%s", sql)
	}
}

// An operator nobody implemented must not look like a filter that ran.
func TestUnsupportedOperatorDoesNotNarrowTheQuery(t *testing.T) {
	sql := reportSQLFor(t, withDataSource("users"),
		[]models.ReportFilterConfig{{Field: "email", Operator: "sounds_like", Value: "x"}})
	if strings.Contains(sql, "WHERE") {
		t.Errorf("an unsupported operator produced a predicate:\n%s", sql)
	}
}
