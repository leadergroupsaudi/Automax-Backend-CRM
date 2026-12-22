package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/automax/backend/pkg/constants"
	cstmContext "github.com/automax/backend/pkg/context"
	"github.com/google/uuid"
)

// This file makes a record type reportable. Everything the report builder can
// already do to a table - filter, sort, page, export - it can now do to a
// record type, without a hand-written repository method per type, which is how
// the twenty legacy data sources were built and is why there are twenty of
// them.
//
// The split is deliberate: the SQL lives in the repository, next to the
// visibility rules it must obey, and the knowledge of what a field MEANS lives
// here, where the record type's field definitions are. A report column holding
// a user id is a user's name; a column holding a record id is that record's
// subject. Neither is something the repository should have to know.

// platformReportMaxColumns bounds how wide one report row can be. A record
// type with hundreds of fields would otherwise resolve hundreds of columns per
// row; nobody reads a report that wide, and the cost is real.
const platformReportMaxColumns = 200

// platformReportUnresolved stands in for an id that resolved to nothing: a
// record or person the caller cannot see, or one that no longer exists.
// Printing the id instead would put a value in the report that means nothing
// to its reader and, for a link the caller cannot see, says more than they are
// allowed to know.
const platformReportUnresolved = "—"

// SetPlatformSource makes record types reportable. It is a setter rather than
// a constructor argument because the platform repositories are wired long
// after the report service is built, and because the engine can be switched
// off - with no source set, a record type is simply not a data source.
func (s *reportService) SetPlatformSource(
	records repository.PlatformRecordRepository,
	types repository.PlatformRecordTypeRepository,
) {
	s.platformRecords = records
	s.platformTypes = types
}

// platformReportKindTypes says how each field kind compares in SQL. A kind
// that is absent compares as text, which is what the jsonb column stores.
var platformReportKindTypes = map[string]string{
	models.PlatformKindNumber:   repository.PlatformReportNumber,
	models.PlatformKindPercent:  repository.PlatformReportNumber,
	models.PlatformKindYesNo:    repository.PlatformReportBool,
	models.PlatformKindDate:     repository.PlatformReportDate,
	models.PlatformKindDateTime: repository.PlatformReportDate,
}

// platformReportRecordFields are the record's own columns, offered on every
// record type. They are listed here rather than derived because their display
// treatment differs: three of them are ids that have to be resolved to names.
var platformReportRecordFields = []string{
	"reference", "subject_en", "subject_ar", "priority", "sensitivity", "source",
	"state_id", "assigned_user_id", "owning_body_id", "created_by_id",
	"due_date", "closed_at", "created_at", "updated_at",
}

// platformQuery answers a report about one record type. It matches
// queryHandlerFn so dispatchQuery can treat it like any other data source.
func (s *reportService) platformQuery(
	ctx context.Context,
	typeKey string,
	filters []models.ReportFilterConfig,
	sorting *models.ReportSortConfig,
	page, limit int,
) ([]map[string]interface{}, int64, error) {
	if s.platformRecords == nil || s.platformTypes == nil {
		return nil, 0, fmt.Errorf("%w: %q", ErrUnsupportedDataSource, typeKey)
	}
	recordType, err := s.platformTypes.GetByKey(ctx, typeKey)
	if err != nil {
		return nil, 0, err
	}
	if recordType == nil {
		return nil, 0, fmt.Errorf("%w: %q", ErrUnsupportedDataSource, typeKey)
	}

	scope := cstmContext.PlatformReportScope(ctx)
	if scope == nil {
		return nil, 0, repository.ErrPlatformReportUnscoped
	}
	// The scope is the caller's, and the type is this report's. Copying keeps
	// the caller's struct untouched for whatever asks next.
	narrowed := *scope
	narrowed.RecordTypeID = []string{recordType.ID.String()}
	narrowed.RecordID = nil

	fields, err := PlatformEffectiveFieldsOf(ctx, s.platformTypes, recordType)
	if err != nil {
		return nil, 0, err
	}
	if len(fields) > platformReportMaxColumns {
		fields = fields[:platformReportMaxColumns]
	}

	columns := make(map[string]repository.PlatformReportColumn, len(fields))
	for _, f := range fields {
		kind := platformReportKindTypes[f.Kind]
		if kind == "" {
			kind = repository.PlatformReportText
		}
		columns[f.Key] = repository.PlatformReportColumn{Key: f.Key, Type: kind}
	}

	records, total, err := s.platformRecords.ReportRecords(ctx, repository.PlatformReportQuery{
		Scope:   &narrowed,
		Columns: columns,
		Filters: filters,
		Sort:    sorting,
		Page:    page,
		Limit:   limit,
	})
	if err != nil {
		return nil, 0, err
	}

	rows, err := s.platformReportRows(ctx, &narrowed, records, fields)
	if err != nil {
		return nil, 0, err
	}
	return platformReportLabelled(ctx, rows), total, nil
}

// platformReportLabelled keys each row by the LABEL of the column that asked
// for it. Every reader of a report row - the preview table, the spreadsheet
// writer, the PDF writer - looks a value up by its column's label, because
// that is the shape the twenty hand-written data sources return. A row keyed
// by field name is a row of empty cells, which is exactly what the first
// export of a record type produced.
//
// With no columns on the context the rows are returned keyed by field, which
// is what a caller that did not ask for specific columns can use.
func platformReportLabelled(ctx context.Context, rows []map[string]interface{}) []map[string]interface{} {
	wanted, _ := ctx.Value(constants.ContextKeys.REPORT_COLUMNS).([]models.ColumnField)
	if len(wanted) == 0 {
		return rows
	}
	out := make([]map[string]interface{}, 0, len(rows))
	for _, row := range rows {
		labelled := make(map[string]interface{}, len(wanted))
		for _, col := range wanted {
			key := col.Label
			if key == "" {
				key = col.Field
			}
			// A column the type does not have still appears, empty: a report
			// that silently drops a column looks like the data is missing
			// rather than the column being wrong.
			labelled[key] = row[col.Field]
		}
		out = append(out, labelled)
	}
	return out
}

// platformReportRows turns a page of records into report rows, resolving every
// id on the page to the name it stands for in a fixed number of queries -
// four, whatever the page size. Resolving per row would make a 1000-row export
// thousands of queries.
func (s *reportService) platformReportRows(
	ctx context.Context,
	scope *models.PlatformRecordFilter,
	records []models.PlatformRecord,
	fields []models.PlatformFieldDef,
) ([]map[string]interface{}, error) {
	values := make([]map[string]any, len(records))
	for i := range records {
		v := map[string]any{}
		if len(records[i].Values) > 0 {
			_ = json.Unmarshal(records[i].Values, &v)
		}
		values[i] = v
	}

	// Collect every id the page needs resolved, by what it is.
	userIDs := map[uuid.UUID]bool{}
	bodyIDs := map[uuid.UUID]bool{}
	stateIDs := map[uuid.UUID]bool{}
	recordIDs := map[uuid.UUID]bool{}
	for i := range records {
		platformReportMark(userIDs, records[i].AssignedUserID)
		platformReportMark(userIDs, &records[i].CreatedByID)
		platformReportMark(bodyIDs, records[i].OwningBodyID)
		platformReportMark(stateIDs, records[i].StateID)
		for _, f := range fields {
			if repository.PlatformReportIsRecordColumn(f.Key) {
				continue
			}
			id, ok := platformReportUUID(values[i][f.Key])
			if !ok {
				continue
			}
			switch f.Kind {
			case models.PlatformKindUser, models.PlatformKindUserDate:
				userIDs[id] = true
			case models.PlatformKindOrgUnit:
				bodyIDs[id] = true
			case models.PlatformKindLink:
				recordIDs[id] = true
			case models.PlatformKindWorkflowState:
				stateIDs[id] = true
			}
		}
	}

	users, err := s.platformRecords.UserNames(ctx, platformReportIDs(userIDs))
	if err != nil {
		return nil, err
	}
	bodies, err := s.platformRecords.BodyNames(ctx, platformReportIDs(bodyIDs))
	if err != nil {
		return nil, err
	}
	states, err := s.platformRecords.StateNames(ctx, platformReportIDs(stateIDs))
	if err != nil {
		return nil, err
	}
	subjects, err := s.platformRecords.SubjectsByID(ctx, scope, platformReportIDs(recordIDs))
	if err != nil {
		return nil, err
	}

	rows := make([]map[string]interface{}, 0, len(records))
	for i := range records {
		rec := &records[i]
		row := map[string]interface{}{
			"id":               rec.ID.String(),
			"reference":        rec.Reference,
			"subject_en":       rec.SubjectEn,
			"subject_ar":       rec.SubjectAr,
			"priority":         rec.Priority,
			"sensitivity":      rec.Sensitivity,
			"source":           rec.Source,
			"due_date":         platformReportTime(rec.DueDate),
			"closed_at":        platformReportTime(rec.ClosedAt),
			"created_at":       rec.CreatedAt,
			"updated_at":       rec.UpdatedAt,
			"state_id":         platformReportPair(states, rec.StateID),
			"owning_body_id":   platformReportPair(bodies, rec.OwningBodyID),
			"assigned_user_id": platformReportName(users, rec.AssignedUserID),
			"created_by_id":    platformReportName(users, &rec.CreatedByID),
		}
		for _, f := range fields {
			// A field def whose key is a record column describes a column the
			// engine fills, not an entry in values. The row already carries it,
			// resolved; overwriting it here with the nothing that values holds
			// for that key is how every reference and owner came back empty.
			if repository.PlatformReportIsRecordColumn(f.Key) {
				continue
			}
			raw, present := values[i][f.Key]
			if !present {
				row[f.Key] = nil
				continue
			}
			row[f.Key] = platformReportValue(f, raw, users, bodies, states, subjects)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// platformReportValue renders one stored value as a report reads it.
func platformReportValue(
	f models.PlatformFieldDef,
	raw any,
	users map[uuid.UUID]string,
	bodies, states, subjects map[uuid.UUID][2]string,
) any {
	id, isID := platformReportUUID(raw)
	switch f.Kind {
	case models.PlatformKindUser, models.PlatformKindUserDate:
		if isID {
			if name, ok := users[id]; ok {
				return name
			}
			return platformReportUnresolved
		}
	case models.PlatformKindOrgUnit:
		if isID {
			if pair, ok := bodies[id]; ok {
				return pair[0]
			}
			return platformReportUnresolved
		}
	case models.PlatformKindWorkflowState:
		if isID {
			if pair, ok := states[id]; ok {
				return pair[0]
			}
			return platformReportUnresolved
		}
	case models.PlatformKindLink:
		if isID {
			pair, ok := subjects[id]
			if !ok {
				// The link points at a record this caller cannot read. The
				// column says so rather than printing the id, which would leak
				// that the record exists.
				return platformReportUnresolved
			}
			if pair[1] == "" {
				return pair[0]
			}
			// Reference and subject together: the reference is what people
			// quote to each other, the subject is what they recognise.
			return pair[0] + " - " + pair[1]
		}
	case models.PlatformKindMultiSelect, models.PlatformKindMultiUser, models.PlatformKindMultiLink,
		models.PlatformKindMultiOrgUnit, models.PlatformKindMultiFile:
		// A list reads as a list; a spreadsheet cell holding JSON does not.
		if list, ok := raw.([]any); ok {
			parts := make([]string, 0, len(list))
			for _, item := range list {
				parts = append(parts, fmt.Sprint(item))
			}
			return strings.Join(parts, ", ")
		}
	}
	return raw
}

func platformReportMark(set map[uuid.UUID]bool, id *uuid.UUID) {
	if id != nil && *id != uuid.Nil {
		set[*id] = true
	}
}

func platformReportIDs(set map[uuid.UUID]bool) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	return out
}

// platformReportUUID reads a stored value as a record/user/body id. Values are
// jsonb, so an id arrives as a string.
func platformReportUUID(v any) (uuid.UUID, bool) {
	s, ok := v.(string)
	if !ok || s == "" {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, false
	}
	return id, true
}

func platformReportName(names map[uuid.UUID]string, id *uuid.UUID) any {
	if id == nil || *id == uuid.Nil {
		return nil
	}
	if name, ok := names[*id]; ok {
		return name
	}
	return platformReportUnresolved
}

func platformReportPair(pairs map[uuid.UUID][2]string, id *uuid.UUID) any {
	if id == nil || *id == uuid.Nil {
		return nil
	}
	if pair, ok := pairs[*id]; ok {
		return pair[0]
	}
	return platformReportUnresolved
}

func platformReportTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return *t
}
