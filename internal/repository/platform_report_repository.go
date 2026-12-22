package repository

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ErrPlatformReportUnscoped is returned when a report query arrives without the
// caller's visibility scope. It is a refusal, not a default: the register's
// row-level rules live entirely in that scope, so running the query without one
// would serve every record of the type to anyone who can reach the reports
// screen. Reports are an export surface, which is the worst place to be
// generous by accident.
var ErrPlatformReportUnscoped = errors.New("platform report query has no visibility scope")

// ErrPlatformReportBadField marks a column or sort key the report cannot read:
// a field key that is not an identifier, or a record column that does not
// exist. It is the caller's mistake, raised before any query runs.
var ErrPlatformReportBadField = errors.New("unknown report field")

// platformReportRecordColumns are the record's own columns, by the key a report
// names them with. Everything else a report asks for is looked up inside the
// values jsonb, which is where a record type's own fields live.
var platformReportRecordColumns = map[string]string{
	"id":                  "platform_records.id",
	"record_type_id":      "platform_records.record_type_id",
	"reference":           "platform_records.reference",
	"subject_ar":          `platform_records.subject_ar`,
	"subject_en":          `platform_records.subject_en`,
	"parent_record_id":    "platform_records.parent_record_id",
	"state_id":            "platform_records.state_id",
	"priority":            "platform_records.priority",
	"sensitivity":         "platform_records.sensitivity",
	"source":              "platform_records.source",
	"owning_body_id":      "platform_records.owning_body_id",
	"assigned_user_id":    "platform_records.assigned_user_id",
	"due_date":            "platform_records.due_date",
	"closed_at":           "platform_records.closed_at",
	"created_by_id":       "platform_records.created_by_id",
	"change_reason":       "platform_records.change_reason",
	"delay_reason":        "platform_records.delay_reason",
	"documenta_folder_id": "platform_records.documenta_folder_id",
	"created_at":          "platform_records.created_at",
	"updated_at":          "platform_records.updated_at",
}

// PlatformReportIsRecordColumn says whether a field key is one of the record's
// own columns rather than an entry inside values. A type may declare a field
// def for such a key - that is how a type maps one of its fields onto an
// engine column - but the value is stored in the column, so reading it out of
// values would return nothing.
func PlatformReportIsRecordColumn(key string) bool {
	_, ok := platformReportRecordColumns[key]
	return ok
}

// platformReportFieldKey is what a key inside values may look like. The key is
// interpolated into SQL — it cannot be a bind parameter, because it names a
// jsonb path rather than a value — so it is checked against this before it gets
// anywhere near a statement. The seeds generate keys in exactly this shape.
var platformReportFieldKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// Comparison types a report column can be read as. A value inside jsonb is
// text until something says otherwise, and comparing "9" to "10" as text puts
// them in the wrong order — so the caller, which knows the field's kind, says
// how each column should be compared.
const (
	PlatformReportText   = "text"
	PlatformReportNumber = "number"
	PlatformReportDate   = "date"
	PlatformReportBool   = "bool"
)

// PlatformReportColumn is one field a report reads, and how to compare it.
type PlatformReportColumn struct {
	Key  string
	Type string
}

// PlatformReportQuery is a report's question about one record type.
type PlatformReportQuery struct {
	// Scope carries the caller's identity, permission codes and bodies. It is
	// required; see ErrPlatformReportUnscoped. RecordTypeID on it selects the
	// type(s) the report covers.
	Scope *models.PlatformRecordFilter
	// Columns describes every field the report may filter or sort on, by key.
	// A key absent from here is still readable if it is a record column.
	Columns map[string]PlatformReportColumn
	Filters []models.ReportFilterConfig
	Sort    *models.ReportSortConfig
	Page    int
	Limit   int
}

// platformReportExpr resolves one field key to the SQL that reads it, cast for
// the comparison the column's type asks for.
func platformReportExpr(q *PlatformReportQuery, key string) (string, error) {
	if col, ok := platformReportRecordColumns[key]; ok {
		return col, nil
	}
	if !platformReportFieldKey.MatchString(key) {
		return "", fmt.Errorf("%w: %q", ErrPlatformReportBadField, key)
	}
	expr := fmt.Sprintf(`platform_records."values"->>'%s'`, key)
	switch q.Columns[key].Type {
	case PlatformReportNumber:
		// NULLIF keeps an empty string from raising a cast error on rows that
		// never had the field set, which is most of them on a young type.
		return "NULLIF(" + expr + ", '')::numeric", nil
	case PlatformReportDate:
		return "NULLIF(" + expr + ", '')::timestamptz", nil
	case PlatformReportBool:
		return "NULLIF(" + expr + ", '')::boolean", nil
	default:
		return expr, nil
	}
}

// applyPlatformReportFilters adds the report builder's filters to the query.
// The operators are the builder's own, and they mean here what they mean on
// every other data source — a report that filters the same way must filter the
// same way on a record type.
func applyPlatformReportFilters(q *gorm.DB, rq *PlatformReportQuery) (*gorm.DB, error) {
	for _, f := range rq.Filters {
		// The builder's dialect, translated once. See ReportOperator.
		op := ReportOperator(f.Operator)
		expr, err := platformReportExpr(rq, f.Field)
		if err != nil {
			return nil, err
		}
		if f.Value == nil && op != "is_null" && op != "is_not_null" {
			continue
		}
		switch op {
		case "equals":
			if isSlice(f.Value) {
				q = q.Where(expr+" IN ?", f.Value)
			} else {
				q = q.Where(expr+" = ?", f.Value)
			}
		case "not_equals":
			q = q.Where(expr+" <> ?", f.Value)
		case "contains":
			q = q.Where(expr+" ILIKE ?", "%"+platformReportString(f.Value)+"%")
		case "not_contains":
			// A field a record never set contains nothing, so it satisfies
			// "does not contain". NOT ILIKE alone would drop every such row.
			q = q.Where("("+expr+" IS NULL OR "+expr+" NOT ILIKE ?)", "%"+platformReportString(f.Value)+"%")
		case "not_in":
			q = q.Where("("+expr+" IS NULL OR "+expr+" NOT IN ?)", f.Value)
		case "on_date":
			// A day is a range; equality against a timestamp matches midnight
			// and nothing else.
			day, err := time.Parse(time.DateOnly, platformReportString(f.Value))
			if err != nil {
				if day, err = time.Parse(time.RFC3339, platformReportString(f.Value)); err != nil {
					continue
				}
			}
			start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, day.Location())
			q = q.Where(expr+" >= ? AND "+expr+" < ?", start, start.AddDate(0, 0, 1))
		case "starts_with":
			q = q.Where(expr+" ILIKE ?", platformReportString(f.Value)+"%")
		case "ends_with":
			q = q.Where(expr+" ILIKE ?", "%"+platformReportString(f.Value))
		case "gt":
			q = q.Where(expr+" > ?", f.Value)
		case "gte":
			q = q.Where(expr+" >= ?", f.Value)
		case "lt":
			q = q.Where(expr+" < ?", f.Value)
		case "lte":
			q = q.Where(expr+" <= ?", f.Value)
		case "in":
			q = q.Where(expr+" IN ?", f.Value)
		case "is_null":
			// A field a record never set is absent from values, so ->> gives
			// NULL; one that was cleared holds "". Both are empty to a reader,
			// and a report that distinguished them would be reporting on
			// storage rather than on the business.
			q = q.Where(expr + " IS NULL OR " + expr + " = ''")
		case "is_not_null":
			q = q.Where("(" + expr + " IS NOT NULL AND " + expr + " <> '')")
		case "between":
			from, to, ok := platformReportRange(f.Value)
			if !ok {
				continue
			}
			q = q.Where(expr+" BETWEEN ? AND ?", from, to)
		default:
			return nil, fmt.Errorf("%w: operator %q on %q", ErrPlatformReportBadField, f.Operator, f.Field)
		}
	}
	return q, nil
}

func platformReportString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// platformReportRange reads a {"from":…,"to":…} range as the builder sends it.
func platformReportRange(v any) (any, any, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, nil, false
	}
	from, to := m["from"], m["to"]
	if from == nil || to == nil {
		return nil, nil, false
	}
	return from, to, true
}

// platformReportOrder builds ORDER BY. Unlike the register's four-key
// allow-list, a report may sort by any field of the type it reports on —
// that is most of why someone builds a report. The key is still validated as
// an identifier, and id breaks ties so paging never repeats or skips a row.
func platformReportOrder(rq *PlatformReportQuery) (string, error) {
	if rq.Sort == nil || rq.Sort.Field == "" {
		return "platform_records.created_at DESC, platform_records.id DESC", nil
	}
	expr, err := platformReportExpr(rq, rq.Sort.Field)
	if err != nil {
		return "", err
	}
	dir := "ASC"
	if strings.EqualFold(rq.Sort.Direction, "desc") {
		dir = "DESC"
	}
	return expr + " " + dir + ", platform_records.id DESC", nil
}

// ReportRecords answers a report's question about a record type: the caller's
// visible rows, filtered and sorted as the report asks, one page at a time,
// with the total across all pages.
//
// It reuses applyPlatformRecordFilters rather than writing its own WHERE, so
// the §7.11 visibility rules reports are subject to are the same ones the
// register is subject to, by construction and not by resemblance.
func (r *platformRecordRepository) ReportRecords(ctx context.Context, rq PlatformReportQuery) ([]models.PlatformRecord, int64, error) {
	if rq.Scope == nil {
		return nil, 0, ErrPlatformReportUnscoped
	}
	order, err := platformReportOrder(&rq)
	if err != nil {
		return nil, 0, err
	}
	page, limit := platformReportPaging(rq.Page, rq.Limit)

	build := func() (*gorm.DB, error) {
		q, err := applyPlatformRecordFilters(r.db.WithContext(ctx).Model(&models.PlatformRecord{}), rq.Scope)
		if err != nil {
			return nil, err
		}
		return applyPlatformReportFilters(q, &rq)
	}

	countQ, err := build()
	if err != nil {
		return nil, 0, err
	}
	var total int64
	if err := countQ.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("count platform report rows: %w", err)
	}

	listQ, err := build()
	if err != nil {
		return nil, 0, err
	}
	var out []models.PlatformRecord
	if err := listQ.Order(order).Offset((page - 1) * limit).Limit(limit).Find(&out).Error; err != nil {
		return nil, 0, fmt.Errorf("list platform report rows: %w", err)
	}
	return out, total, nil
}

// platformReportMaxLimit is higher than the register's: a register is a screen
// someone scrolls, and a report is a file someone opens in a spreadsheet.
const platformReportMaxLimit = 1000

func platformReportPaging(page, limit int) (int, int) {
	if page < 1 {
		page = 1
	}
	if limit < 1 {
		limit = platformDefaultLimit
	}
	if limit > platformReportMaxLimit {
		limit = platformReportMaxLimit
	}
	return page, limit
}

// SubjectsByID resolves record ids to [reference, subject] in ONE query, for
// the records the CALLER can see.
//
// It runs through applyPlatformRecordFilters like every other read, and it
// must: the ids come from link fields on records the caller can see, but the
// records they POINT AT are not necessarily visible to them. An opportunity
// readable by a salesperson can name an account owned by another body, and
// resolving that id unscoped would print the account's reference and name into
// their report. An id this returns nothing for is rendered as a placeholder by
// the caller rather than as the id.
//
// Soft-deleted targets resolve to nothing for the same reason they do
// everywhere else; the column then reads as unavailable rather than as a name
// that no longer exists.
func (r *platformRecordRepository) SubjectsByID(ctx context.Context, scope *models.PlatformRecordFilter, ids []uuid.UUID) (map[uuid.UUID][2]string, error) {
	out := map[uuid.UUID][2]string{}
	if len(ids) == 0 {
		return out, nil
	}
	if scope == nil {
		return nil, ErrPlatformReportUnscoped
	}
	// The scope's own type and record narrowing belong to the page that was
	// read, not to the records it links to; everything else about the caller
	// - identity, bodies, permission codes - still applies.
	visible := *scope
	visible.RecordTypeID = nil
	visible.RecordID = nil

	q, err := applyPlatformRecordFilters(r.db.WithContext(ctx).Model(&models.PlatformRecord{}), &visible)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID        uuid.UUID
		Reference string
		SubjectAr string
		SubjectEn string
	}
	if err := q.
		Select("platform_records.id, platform_records.reference, platform_records.subject_ar, platform_records.subject_en").
		Where("platform_records.id IN ?", ids).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("resolve platform record subjects: %w", err)
	}
	for _, row := range rows {
		subject := row.SubjectEn
		if subject == "" {
			subject = row.SubjectAr
		}
		out[row.ID] = [2]string{row.Reference, subject}
	}
	return out, nil
}

// ── Aggregation ──────────────────────────────────────────────────────────
//
// A register answers "which records"; a dashboard answers "how many" and "how
// much". Until now nothing answered the second, and the comment on the record
// routes said why: a count invented at the HTTP boundary would not respect the
// §7.11 row-level rules the way List does.
//
// That objection is about WHERE the query is built, not about counting. This
// one is built here, from applyPlatformRecordFilters - the same predicate List
// uses - so a total can never include a record its reader could not open.

// Metrics an aggregate can ask for.
const (
	PlatformAggregateCount = "count"
	PlatformAggregateSum   = "sum"
	PlatformAggregateAvg   = "avg"
	PlatformAggregateMin   = "min"
	PlatformAggregateMax   = "max"
)

var platformAggregateFuncs = map[string]string{
	PlatformAggregateSum: "SUM",
	PlatformAggregateAvg: "AVG",
	PlatformAggregateMin: "MIN",
	PlatformAggregateMax: "MAX",
}

// ErrPlatformAggregateBadMetric marks a metric the aggregate cannot compute,
// or one asked for without the field to compute it over.
var ErrPlatformAggregateBadMetric = errors.New("unknown report metric")

// PlatformAggregateQuery asks one question of one record type: grouped by
// GroupBy, how many records are there and what is Metric of MetricField?
type PlatformAggregateQuery struct {
	Scope   *models.PlatformRecordFilter
	Columns map[string]PlatformReportColumn
	Filters []models.ReportFilterConfig
	// GroupBy is the field the rows are grouped by. Empty groups everything
	// into one row, which is how a single total is asked for.
	GroupBy     string
	Metric      string
	MetricField string
	// Limit bounds the number of groups. A group-by on a free-text field
	// would otherwise return a row per distinct value, which is a report
	// nobody asked for and a response nobody can render.
	Limit int
}

// PlatformAggregateRow is one group: its key, how many records it holds, and
// the metric over them. Value is nil when no metric was asked for, or when
// every record in the group has the field empty - which is not zero, and a
// chart that drew it as zero would be lying.
type PlatformAggregateRow struct {
	Group string   `json:"group"`
	Count int64    `json:"count"`
	Value *float64 `json:"value"`
}

const platformAggregateMaxGroups = 200

// ReportAggregate counts and totals the caller's visible records, grouped.
func (r *platformRecordRepository) ReportAggregate(ctx context.Context, aq PlatformAggregateQuery) ([]PlatformAggregateRow, error) {
	if aq.Scope == nil {
		return nil, ErrPlatformReportUnscoped
	}
	rq := PlatformReportQuery{Scope: aq.Scope, Columns: aq.Columns, Filters: aq.Filters}

	groupExpr := "''"
	if aq.GroupBy != "" {
		expr, err := platformReportExpr(&rq, aq.GroupBy)
		if err != nil {
			return nil, err
		}
		groupExpr = expr
	}

	// COALESCE so a group with no value is one group rather than one row per
	// NULL - Postgres groups NULLs together, but the empty string and NULL
	// would otherwise be two groups that mean the same thing to a reader.
	selects := []string{"COALESCE(" + groupExpr + "::text, '') AS group_key", "COUNT(*) AS count"}
	if aq.Metric != "" && aq.Metric != PlatformAggregateCount {
		fn, ok := platformAggregateFuncs[aq.Metric]
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrPlatformAggregateBadMetric, aq.Metric)
		}
		if aq.MetricField == "" {
			return nil, fmt.Errorf("%w: %q needs a field to compute over", ErrPlatformAggregateBadMetric, aq.Metric)
		}
		// The metric is always numeric, whatever the column's declared type:
		// summing text is not a question with an answer.
		metricRq := rq
		metricRq.Columns = map[string]PlatformReportColumn{
			aq.MetricField: {Key: aq.MetricField, Type: PlatformReportNumber},
		}
		if _, isColumn := platformReportRecordColumns[aq.MetricField]; isColumn {
			return nil, fmt.Errorf("%w: %q is not a number", ErrPlatformAggregateBadMetric, aq.MetricField)
		}
		metricExpr, err := platformReportExpr(&metricRq, aq.MetricField)
		if err != nil {
			return nil, err
		}
		selects = append(selects, fn+"("+metricExpr+") AS value")
	}

	q, err := applyPlatformRecordFilters(r.db.WithContext(ctx).Model(&models.PlatformRecord{}), aq.Scope)
	if err != nil {
		return nil, err
	}
	q, err = applyPlatformReportFilters(q, &rq)
	if err != nil {
		return nil, err
	}

	limit := aq.Limit
	if limit < 1 || limit > platformAggregateMaxGroups {
		limit = platformAggregateMaxGroups
	}

	var rows []struct {
		GroupKey string
		Count    int64
		Value    *float64
	}
	// GROUP BY and ORDER BY take the expressions themselves, not the select
	// ordinals: GORM quotes "1" as a column name, and there is no column
	// called 1. The biggest group first, because that is the order a reader
	// wants and the one a truncated list should keep.
	if err := q.
		Select(strings.Join(selects, ", ")).
		Group(groupExpr).
		Order("COUNT(*) DESC").
		Limit(limit).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("aggregate platform records: %w", err)
	}

	out := make([]PlatformAggregateRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, PlatformAggregateRow{Group: row.GroupKey, Count: row.Count, Value: row.Value})
	}
	return out, nil
}
