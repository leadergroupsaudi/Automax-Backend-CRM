package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// platformReturningStamps reads the DB-stamped created_at and updated_at back into
// the inserted record, so every Platform timestamp comes from the one server clock.
var platformReturningStamps = clause.Returning{Columns: []clause.Column{{Name: "created_at"}, {Name: "updated_at"}}}

// PlatformRecordRepository is the only place SQL touches platform_records (spec §7.7): the
// engine, capabilities, designer and seeds address records through it, so a
// later deployment can sub-partition or promote columns without touching them.
//
// platform_records has the composite primary key (id, record_type_id) — Postgres
// requires the partition key in every unique constraint — so every lookup
// takes the record type beside the id, no GORM association is declared on
// models.PlatformRecord, and every query spells its Where clause out: First(&rec,
// id), Preload and the association machinery assume a single-column key.
//
// A getter returns (nil, nil) when nothing matches. Absence is an ordinary
// answer here (a parent that was deleted, a reference nobody issued); callers
// decide whether it is an error, and none of them has to know gorm's sentinel.
type PlatformRecordRepository interface {
	Create(ctx context.Context, rec *models.PlatformRecord) error
	GetByID(ctx context.Context, id, recordTypeID uuid.UUID) (*models.PlatformRecord, error)
	// GetAnyByID finds a record by id alone, across every partition. It
	// exists for the parent walk: parent_record_id carries no record type, so
	// the type cannot be supplied. Use GetByID wherever the type is known.
	GetAnyByID(ctx context.Context, id uuid.UUID) (*models.PlatformRecord, error)
	GetByReference(ctx context.Context, reference string) (*models.PlatformRecord, error)
	// LockForUpdate re-reads a record inside the CALLER'S TRANSACTION and
	// holds a row lock on it (SELECT … FOR UPDATE) until that transaction
	// ends. It is only meaningful on a repository bound by Transaction.
	//
	// A transaction alone does not serialise two transitions: under
	// Postgres' default READ COMMITTED both would read the same state, both
	// would pass their from-state check, and both would commit with the
	// second write winning silently. That is worse than a lost update here,
	// because the transition engine dispatches its actions after the commit,
	// so a doubly-executed transition spawns two child records from one
	// logical action in a register whose references are an audit trail.
	LockForUpdate(ctx context.Context, id, recordTypeID uuid.UUID) (*models.PlatformRecord, error)
	Update(ctx context.Context, rec *models.PlatformRecord) error
	// UpdateValues merges keys into the values jsonb; keys it does not
	// mention keep their stored value.
	UpdateValues(ctx context.Context, id, recordTypeID uuid.UUID, values map[string]any) error
	// Children returns the DIRECT children of parentID, optionally of one
	// record type. Direct, not descendant: services.BlockingChildren
	// identifies a child by membership in the slice it is given and ignores
	// links whose endpoints are both inside it, so a transitive set would
	// silently stop blocking.
	Children(ctx context.Context, parentID uuid.UUID, recordTypeID *uuid.UUID) ([]models.PlatformRecord, error)
	// StateCodes resolves workflow state ids to their codes ("approved",
	// "drafting", …), in one query. An id that names no state is absent from
	// the map. Retired states are included: a record may still sit in one.
	StateCodes(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error)
	StateNames(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][2]string, error)
	UserNames(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error)
	BodyNames(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][2]string, error)
	StateTypes(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error)
	DirectoryUsers(ctx context.Context) ([]PlatformDirectoryUser, error)
	DirectoryBodies(ctx context.Context) ([]PlatformDirectoryBody, error)
	PlatformWorkflowStates(ctx context.Context, workflowID uuid.UUID) ([]models.WorkflowState, error)
	HeadedBodies(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error)
	UserBodies(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error)
	BodyManagers(ctx context.Context, bodyIDs []uuid.UUID) (map[uuid.UUID]uuid.UUID, error)
	// List is the register query: filtered, row-level-visible, sorted and
	// paged. It returns the page and the total across all pages. filter is
	// not modified. An unknown filter.SortBy is an error.
	List(ctx context.Context, filter *models.PlatformRecordFilter) ([]models.PlatformRecord, int64, error)
	// ReportRecords is the register query asked a report's way: the same
	// row-level visibility, but filtered and sorted by the builder's own
	// operators over any field of the type, including those inside values.
	// The scope is required - an unscoped report query is refused, not
	// widened.
	ReportRecords(ctx context.Context, rq PlatformReportQuery) ([]models.PlatformRecord, int64, error)
	// SubjectsByID resolves record ids to [reference, subject], in one query,
	// so a link column reads as the record it points at. It resolves only what
	// the scope makes visible: a link may point at a record its holder cannot
	// read.
	SubjectsByID(ctx context.Context, scope *models.PlatformRecordFilter, ids []uuid.UUID) (map[uuid.UUID][2]string, error)
	// ReportAggregate counts and totals the caller's visible records,
	// grouped by one field. It is built from the same predicate List is, so
	// a total can never include a record its reader could not open.
	ReportAggregate(ctx context.Context, aq PlatformAggregateQuery) ([]PlatformAggregateRow, error)
	CreateLink(ctx context.Context, link *models.PlatformRecordLink) error
	LinksFrom(ctx context.Context, recordID uuid.UUID) ([]models.PlatformRecordLink, error)
	// DeleteLink removes one link row. Links carry no deleted_at, so this is
	// a hard delete — a link that was re-pointed leaves no tombstone, and the
	// record's own history row is what says the field changed.
	DeleteLink(ctx context.Context, id uuid.UUID) error
	CreateHistory(ctx context.Context, entry *models.PlatformRecordHistory) error
	// History is one record's audit trail, NEWEST FIRST, paged, with each
	// row's three ids resolved to the display names they stand for
	// (models.PlatformRecordHistoryEntry). It returns the page and the total across
	// all pages — the same contract List has — and it clamps page and limit
	// the same way, so a client that can page the register can page this
	// without learning a second convention.
	//
	// IT ISSUES A FIXED NUMBER OF QUERIES, never one per row: the count, the
	// page, then one batch read of that page's distinct actors and one of its
	// distinct states. The page size bounds the work, so the query count does
	// not grow with the number of rows.
	//
	// It applies NO row-level visibility of its own and takes no actor: a
	// trail belongs to its record, so the caller must first have established
	// that it may see THAT RECORD (handlers.platformLoadRecord, which asks List
	// under the caller's scope). Serving this without that check would
	// disclose every state change, actor and timestamp of a record §7.11
	// conceals — and the record's existence with it.
	History(ctx context.Context, recordID, recordTypeID uuid.UUID, page, limit int) ([]models.PlatformRecordHistoryEntry, int64, error)
	Revisions(ctx context.Context, recordID, recordTypeID uuid.UUID, fields []models.PlatformFieldDef, page, limit int) ([]models.PlatformRecordRevision, int64, error)
	Comments(ctx context.Context, recordID, recordTypeID uuid.UUID) ([]models.PlatformRecordCommentEntry, error)
	CreateComment(ctx context.Context, c *models.PlatformRecordComment) error
	HistoryBelongsTo(ctx context.Context, historyID, recordID, recordTypeID uuid.UUID) (bool, error)
	// EnteredStateIDs is every state the record has ever entered, from
	// platform_record_history. It is not the current state: is_locked_after asks
	// whether a record has ever been in a state, and Platform workflows have return
	// and exception paths, so the two answers differ.
	EnteredStateIDs(ctx context.Context, recordID, recordTypeID uuid.UUID) (map[uuid.UUID]bool, error)
	// Transaction runs fn against a record repository, a record-type
	// repository AND a timer repository, all bound to one database
	// transaction, committing when fn returns nil and rolling back otherwise.
	// A record, its parent link, its first history entry and the timers it
	// schedules are one write: a timer must not outlive a rolled-back
	// transition.
	//
	// Inside fn, every read and write must go through these three handles. A read on a
	// pooled repository takes a second connection while the transaction holds
	// its own plus a row lock, and database/sql waits for a free one forever
	// when the pool is capped.
	Transaction(ctx context.Context, fn func(PlatformRecordRepository, PlatformRecordTypeRepository, PlatformTimerRepository) error) error
	// RecordsOfType returns every live record of one record type, oldest
	// first. It is the ENGINE's type-scoped read — services.decisions_base
	// checks a draft against the standing records of another type — and it
	// is deliberately not List: List is the register query, paged and scoped
	// to the requesting user's §7.11 row-level visibility, and an engine
	// caller has no user, so it would return almost nothing while looking
	// like it worked. Confidentiality decisions over what this returns
	// belong to the caller, visibly.
	RecordsOfType(ctx context.Context, recordTypeID uuid.UUID) ([]models.PlatformRecord, error)
}

type platformRecordRepository struct {
	db *gorm.DB
}

func NewPlatformRecordRepository(db *gorm.DB) PlatformRecordRepository {
	return &platformRecordRepository{db: db}
}

// Create inserts the record. created_at and updated_at are left to the column
// defaults so they come from the database clock rather than the application
// host's; RETURNING hands the stored values back into rec.
func (r *platformRecordRepository) Create(ctx context.Context, rec *models.PlatformRecord) error {
	if err := r.db.WithContext(ctx).
		Omit("CreatedAt", "UpdatedAt").
		Clauses(platformReturningStamps).
		Create(rec).Error; err != nil {
		return fmt.Errorf("create eo record %q: %w", rec.Reference, err)
	}
	return nil
}

func (r *platformRecordRepository) GetByID(ctx context.Context, id, recordTypeID uuid.UUID) (*models.PlatformRecord, error) {
	return platformFirstRecord(r.db.WithContext(ctx).
		Where("platform_records.id = ? AND platform_records.record_type_id = ?", id, recordTypeID))
}

func (r *platformRecordRepository) GetAnyByID(ctx context.Context, id uuid.UUID) (*models.PlatformRecord, error) {
	return platformFirstRecord(r.db.WithContext(ctx).Where("platform_records.id = ?", id))
}

func (r *platformRecordRepository) GetByReference(ctx context.Context, reference string) (*models.PlatformRecord, error) {
	return platformFirstRecord(r.db.WithContext(ctx).Where("platform_records.reference = ?", reference))
}

// LockForUpdate takes the row lock. lock_timeout is SET LOCAL, so it lasts
// for the caller's transaction only and a contended row fails fast instead of
// pinning a request handler indefinitely — the same shape as the incident
// path's lock (incident_repository.go:2167), with the composite key
// (id, record_type_id) this table requires. A missing record is (nil, nil),
// as it is for every other getter here.
func (r *platformRecordRepository) LockForUpdate(ctx context.Context, id, recordTypeID uuid.UUID) (*models.PlatformRecord, error) {
	if err := r.db.WithContext(ctx).Exec("SET LOCAL lock_timeout = '10s'").Error; err != nil {
		return nil, fmt.Errorf("lock eo record %s: set lock timeout: %w", id, err)
	}
	return platformFirstRecord(r.db.WithContext(ctx).
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("platform_records.id = ? AND platform_records.record_type_id = ?", id, recordTypeID))
}

// platformFirstRecord reads at most one record. It uses Find rather than First
// because "no such record" is an ordinary answer here: First would return
// gorm.ErrRecordNotFound and log it as an error on every miss.
func platformFirstRecord(q *gorm.DB) (*models.PlatformRecord, error) {
	var out []models.PlatformRecord
	if err := q.Limit(1).Find(&out).Error; err != nil {
		return nil, fmt.Errorf("read eo record: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return &out[0], nil
}

// platformUpdatableColumns are the columns Update writes. They are listed instead of
// handing GORM the struct because a struct update skips every zero value, so
// clearing a due date or blanking a priority would silently keep the old one.
// id, record_type_id, created_by_id and created_at are immutable; updated_at
// is set from the database clock.
func platformUpdatableColumns(rec *models.PlatformRecord) map[string]any {
	return map[string]any{
		"reference":        rec.Reference,
		"subject_ar":       rec.SubjectAr,
		"subject_en":       rec.SubjectEn,
		"parent_record_id": rec.ParentRecordID,
		"state_id":         rec.StateID,
		"priority":         rec.Priority,
		"sensitivity":      rec.Sensitivity,
		"source":           rec.Source,
		"owning_body_id":   rec.OwningBodyID,
		"assigned_user_id": rec.AssignedUserID,
		"due_date":         rec.DueDate,
		"closed_at":        rec.ClosedAt,
		"change_reason":    rec.ChangeReason,
		"delay_reason":     rec.DelayReason,
		"values":           rec.Values,
		"updated_at":       gorm.Expr("NOW()"),
	}
}

func (r *platformRecordRepository) Update(ctx context.Context, rec *models.PlatformRecord) error {
	res := r.db.WithContext(ctx).
		Model(&models.PlatformRecord{}).
		Where("platform_records.id = ? AND platform_records.record_type_id = ?", rec.ID, rec.RecordTypeID).
		Updates(platformUpdatableColumns(rec))
	if res.Error != nil {
		return fmt.Errorf("update eo record %s: %w", rec.ID, res.Error)
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("update eo record %s: no live record of type %s", rec.ID, rec.RecordTypeID)
	}
	return nil
}

// UpdateValues merges values into the jsonb bag with the || operator, so keys
// it does not mention survive. "values" is a Postgres reserved word: GORM
// quotes it when it builds a statement from the column tag, but never inside a
// raw fragment, so it is quoted by hand here.
func (r *platformRecordRepository) SetDocumentaFolder(ctx context.Context, id, recordTypeID uuid.UUID, folderID string) (string, error) {
	res := r.db.WithContext(ctx).
		Model(&models.PlatformRecord{}).
		Where("platform_records.id = ? AND platform_records.record_type_id = ? AND platform_records.documenta_folder_id = ''", id, recordTypeID).
		Update("documenta_folder_id", folderID)
	if res.Error != nil {
		return "", fmt.Errorf("set the documenta folder of eo record %s: %w", id, res.Error)
	}
	if res.RowsAffected == 1 {
		return folderID, nil
	}
	var stored string
	if err := r.db.WithContext(ctx).Model(&models.PlatformRecord{}).
		Where("platform_records.id = ? AND platform_records.record_type_id = ?", id, recordTypeID).
		Limit(1).Pluck("documenta_folder_id", &stored).Error; err != nil {
		return "", fmt.Errorf("read the documenta folder of eo record %s: %w", id, err)
	}
	if stored == "" {
		return "", fmt.Errorf("set the documenta folder of eo record %s: no live record of type %s", id, recordTypeID)
	}
	return stored, nil
}

func (r *platformRecordRepository) UpdateValues(ctx context.Context, id, recordTypeID uuid.UUID, values map[string]any) error {
	patch, err := json.Marshal(values)
	if err != nil {
		return fmt.Errorf("update eo record %s values: encode: %w", id, err)
	}
	res := r.db.WithContext(ctx).Exec(
		`UPDATE platform_records
		 SET "values" = platform_records."values" || ?::jsonb, updated_at = NOW()
		 WHERE platform_records.id = ? AND platform_records.record_type_id = ? AND platform_records.deleted_at IS NULL`,
		string(patch), id, recordTypeID)
	if res.Error != nil {
		return fmt.Errorf("update eo record %s values: %w", id, res.Error)
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("update eo record %s values: no live record of type %s", id, recordTypeID)
	}
	return nil
}

func (r *platformRecordRepository) Children(ctx context.Context, parentID uuid.UUID, recordTypeID *uuid.UUID) ([]models.PlatformRecord, error) {
	q := r.db.WithContext(ctx).
		Model(&models.PlatformRecord{}).
		Where("platform_records.parent_record_id = ?", parentID)
	if recordTypeID != nil {
		q = q.Where("platform_records.record_type_id = ?", *recordTypeID)
	}
	var out []models.PlatformRecord
	if err := q.Order("platform_records.created_at ASC, platform_records.id ASC").Find(&out).Error; err != nil {
		return nil, fmt.Errorf("list children of eo record %s: %w", parentID, err)
	}
	return out, nil
}

func (r *platformRecordRepository) RecordsOfType(ctx context.Context, recordTypeID uuid.UUID) ([]models.PlatformRecord, error) {
	var out []models.PlatformRecord
	if err := r.db.WithContext(ctx).
		Model(&models.PlatformRecord{}).
		Where("platform_records.record_type_id = ?", recordTypeID).
		Order("platform_records.created_at ASC, platform_records.id ASC").
		Find(&out).Error; err != nil {
		return nil, fmt.Errorf("list eo records of type %s: %w", recordTypeID, err)
	}
	return out, nil
}

func (r *platformRecordRepository) CreateLink(ctx context.Context, link *models.PlatformRecordLink) error {
	if err := r.db.WithContext(ctx).Create(link).Error; err != nil {
		return fmt.Errorf("create eo record link %q: %w", link.LinkTypeKey, err)
	}
	return nil
}

func (r *platformRecordRepository) DeleteLink(ctx context.Context, id uuid.UUID) error {
	if err := r.db.WithContext(ctx).
		Where("id = ?", id).
		Delete(&models.PlatformRecordLink{}).Error; err != nil {
		return fmt.Errorf("delete eo record link %s: %w", id, err)
	}
	return nil
}

func (r *platformRecordRepository) LinksFrom(ctx context.Context, recordID uuid.UUID) ([]models.PlatformRecordLink, error) {
	var out []models.PlatformRecordLink
	if err := r.db.WithContext(ctx).
		Model(&models.PlatformRecordLink{}).
		Where("platform_record_links.from_record_id = ?", recordID).
		Order("platform_record_links.created_at ASC, platform_record_links.id ASC").
		Find(&out).Error; err != nil {
		return nil, fmt.Errorf("list links from eo record %s: %w", recordID, err)
	}
	return out, nil
}

func (r *platformRecordRepository) CreateHistory(ctx context.Context, entry *models.PlatformRecordHistory) error {
	if err := r.db.WithContext(ctx).Create(entry).Error; err != nil {
		return fmt.Errorf("create eo record history for %s: %w", entry.RecordID, err)
	}
	if entry.CommentKind == "" || strings.TrimSpace(entry.Comment) == "" {
		return nil
	}
	historyID := entry.ID
	return r.CreateComment(ctx, &models.PlatformRecordComment{
		RecordID:     entry.RecordID,
		RecordTypeID: entry.RecordTypeID,
		HistoryID:    &historyID,
		Kind:         entry.CommentKind,
		Body:         strings.TrimSpace(entry.Comment),
		AuthorID:     entry.PerformedByID,
	})
}

// platformHistoryOrder is the audit trail's TOTAL order.
//
// created_at DESC alone is not one. A create writes more than one row in a
// single transaction (platform_record_service.go:938/953/1163) and a transition
// writes another (platform_transition_service.go:446), so rows share a timestamp
// routinely — and Postgres may return tied rows in any order, and need not
// return the same order twice. Under LIMIT/OFFSET paging that is not a
// cosmetic wobble: a tied row can land on two pages while another lands on
// none, so a client paging an audit trail silently loses entries. The id
// breaks the tie, exactly as platformOrderClause does for the register.
const platformHistoryOrder = "platform_record_history.created_at DESC, platform_record_history.id ASC"

func (r *platformRecordRepository) History(ctx context.Context, recordID, recordTypeID uuid.UUID, page, limit int) ([]models.PlatformRecordHistoryEntry, int64, error) {
	page, limit = platformClampPaging(page, limit)
	// Both the count and the page are built from the same predicate, so they
	// cannot drift. The composite key is spelled out because the record id
	// alone is not unique across partitions.
	scope := func() *gorm.DB {
		return r.db.WithContext(ctx).
			Model(&models.PlatformRecordHistory{}).
			Where("platform_record_history.record_id = ? AND platform_record_history.record_type_id = ?", recordID, recordTypeID)
	}

	var total int64
	if err := scope().Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("count history of eo record %s: %w", recordID, err)
	}

	var rows []models.PlatformRecordHistory
	if err := scope().
		Order(platformHistoryOrder).
		Offset((page - 1) * limit).
		Limit(limit).
		Find(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("read history of eo record %s: %w", recordID, err)
	}
	if len(rows) == 0 {
		// No ids to resolve, so no further query is issued at all. The empty
		// trail costs the count and the page and nothing else.
		return []models.PlatformRecordHistoryEntry{}, total, nil
	}

	// ONE batch read per entity kind, over the page's DISTINCT ids. Resolving
	// a name per row would be an N+1 on an audit route whose page may hold
	// platformMaxLimit rows.
	actors, err := r.platformActorNames(ctx, platformDistinctIDs(rows, func(h *models.PlatformRecordHistory) []*uuid.UUID {
		return []*uuid.UUID{h.PerformedByID}
	}))
	if err != nil {
		return nil, 0, fmt.Errorf("read history of eo record %s: %w", recordID, err)
	}
	states, err := r.platformStateNames(ctx, platformDistinctIDs(rows, func(h *models.PlatformRecordHistory) []*uuid.UUID {
		return []*uuid.UUID{h.FromStateID, h.ToStateID}
	}))
	if err != nil {
		return nil, 0, fmt.Errorf("read history of eo record %s: %w", recordID, err)
	}

	out := make([]models.PlatformRecordHistoryEntry, 0, len(rows))
	for i := range rows {
		// The served fields, copied by name: models.PlatformHistoryEntryOf is the
		// one place that decides what the audit route carries.
		entry := models.PlatformHistoryEntryOf(rows[i])
		if id := rows[i].PerformedByID; id != nil {
			entry.PerformedByName = actors[*id]
		}
		// An id that resolves to nothing leaves the name EMPTY and the row
		// otherwise intact; models.PlatformRecordHistoryEntry says why.
		if id := rows[i].FromStateID; id != nil {
			entry.FromStateName, entry.FromStateNameAr = states[*id].Name, states[*id].NameAr
		}
		if id := rows[i].ToStateID; id != nil {
			entry.ToStateName, entry.ToStateNameAr = states[*id].Name, states[*id].NameAr
		}
		out = append(out, entry)
	}
	return out, total, nil
}

// platformDistinctIDs collects the non-nil ids pick returns for each row, without
// repeats. It is what keeps the batch reads proportional to the number of
// DISTINCT actors and states on the page rather than to its length.
func platformDistinctIDs(rows []models.PlatformRecordHistory, pick func(*models.PlatformRecordHistory) []*uuid.UUID) []uuid.UUID {
	seen := map[uuid.UUID]bool{}
	out := []uuid.UUID{}
	for i := range rows {
		for _, id := range pick(&rows[i]) {
			if id == nil || *id == uuid.Nil || seen[*id] {
				continue
			}
			seen[*id] = true
			out = append(out, *id)
		}
	}
	return out
}

// platformNamePair is a configured thing's bilingual name, as every Platform payload
// spells it: the primary name and its Arabic counterpart.
type platformNamePair struct {
	Name   string
	NameAr string
}

// platformActorNames resolves user ids to one display name each, in ONE query.
//
// IT NAMES THE TABLE RATHER THAN THE MODEL, and that is not an optimisation:
// Model(&models.User{}) would add deleted_at IS NULL, so an officer who acted
// and later left — a soft-deleted user — would vanish from the trail of the
// actions they took. An audit trail records who did something, and that fact
// does not expire when the account is archived. (A user row that has been
// genuinely purged resolves to nothing, and the name is then empty.)
//
// It selects five columns rather than SELECT *: a User row carries a password
// hash and a dozen relations, none of which belong in a history payload.
func (r *platformRecordRepository) platformActorNames(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	out := map[uuid.UUID]string{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []struct {
		ID         uuid.UUID
		FirstName  string
		MiddleName string
		LastName   string
		Username   string
	}
	if err := r.db.WithContext(ctx).
		Table("users").
		Select("id, first_name, middle_name, last_name, username").
		Where("id IN ?", ids).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read history actor names: %w", err)
	}
	for _, row := range rows {
		out[row.ID] = models.PersonDisplayName(row.FirstName, row.MiddleName, row.LastName, row.Username)
	}
	return out, nil
}

// platformStateNames resolves workflow state ids to their bilingual names, in ONE
// query, and names the table for the same reason platformActorNames does: a state
// that was retired after a record passed through it still has to appear in
// that record's trail.
func (r *platformRecordRepository) platformStateNames(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]platformNamePair, error) {
	out := map[uuid.UUID]platformNamePair{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []struct {
		ID     uuid.UUID
		Name   string
		NameAr string
	}
	if err := r.db.WithContext(ctx).
		Table("workflow_states").
		Select("id, name, name_ar").
		Where("id IN ?", ids).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read history state names: %w", err)
	}
	for _, row := range rows {
		out[row.ID] = platformNamePair{Name: row.Name, NameAr: row.NameAr}
	}
	return out, nil
}

func (r *platformRecordRepository) StateNames(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][2]string, error) {
	pairs, err := r.platformStateNames(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID][2]string, len(pairs))
	for id, p := range pairs {
		out[id] = [2]string{p.Name, p.NameAr}
	}
	return out, nil
}

func (r *platformRecordRepository) StateCodes(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	out := map[uuid.UUID]string{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []struct {
		ID   uuid.UUID
		Code string
	}
	if err := r.db.WithContext(ctx).
		Table("workflow_states").
		Select("id, code").
		Where("id IN ?", ids).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read workflow state codes: %w", err)
	}
	for _, row := range rows {
		out[row.ID] = row.Code
	}
	return out, nil
}

func (r *platformRecordRepository) EnteredStateIDs(ctx context.Context, recordID, recordTypeID uuid.UUID) (map[uuid.UUID]bool, error) {
	var ids []uuid.UUID
	if err := r.db.WithContext(ctx).
		Model(&models.PlatformRecordHistory{}).
		Where("platform_record_history.record_id = ? AND platform_record_history.record_type_id = ? AND platform_record_history.to_state_id IS NOT NULL",
			recordID, recordTypeID).
		Distinct().
		Pluck("platform_record_history.to_state_id", &ids).Error; err != nil {
		return nil, fmt.Errorf("read entered states of eo record %s: %w", recordID, err)
	}
	out := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

func (r *platformRecordRepository) Transaction(ctx context.Context, fn func(PlatformRecordRepository, PlatformRecordTypeRepository, PlatformTimerRepository) error) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return fn(&platformRecordRepository{db: tx}, &platformRecordTypeRepository{db: tx}, &platformTimerRepository{db: tx})
	})
}

// platformSortColumns maps the sort_by keys a client may send to the qualified
// column each orders by. Only the mapped value reaches SQL, never the key.
var platformSortColumns = map[string]string{
	"created_at": "platform_records.created_at",
	"updated_at": "platform_records.updated_at",
	"due_date":   "platform_records.due_date",
	"reference":  "platform_records.reference",
}

const (
	platformDefaultLimit = 20
	platformMaxLimit     = 100
)

// platformClampPaging resolves page and limit to the Platform register's own defaults and
// maximum. It is the one copy: List and History both page, and a second clamp
// written beside one of them is a second convention a client would have to
// learn. A limit of zero never leaves this function — it would be an
// unbounded read, and a division by zero in the paginated envelope.
func platformClampPaging(page, limit int) (int, int) {
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > platformMaxLimit {
		limit = platformDefaultLimit
	}
	return page, limit
}

// platformVisibleToKey is the values key a record carries when it is restricted to
// one body ("the referred body only", §7.11).
const platformVisibleToKey = "visible_to"

const platformAssignedBodyKey = "assigned_body"

func (r *platformRecordRepository) List(ctx context.Context, filter *models.PlatformRecordFilter) ([]models.PlatformRecord, int64, error) {
	if filter == nil {
		filter = &models.PlatformRecordFilter{}
	}
	order, err := platformOrderClause(filter)
	if err != nil {
		return nil, 0, err
	}
	// Page and limit are resolved into locals; the caller's struct is left alone.
	page, limit := platformClampPaging(filter.Page, filter.Limit)

	var total int64
	countQ, err := applyPlatformRecordFilters(r.db.WithContext(ctx).Model(&models.PlatformRecord{}), filter)
	if err != nil {
		return nil, 0, err
	}
	if err := countQ.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("count eo records: %w", err)
	}

	listQ, err := applyPlatformRecordFilters(r.db.WithContext(ctx).Model(&models.PlatformRecord{}), filter)
	if err != nil {
		return nil, 0, err
	}
	var out []models.PlatformRecord
	if err := listQ.Order(order).Offset((page - 1) * limit).Limit(limit).Find(&out).Error; err != nil {
		return nil, 0, fmt.Errorf("list eo records: %w", err)
	}
	return out, total, nil
}

// ErrPlatformUnsupportedSort marks a sort key or direction the allow-list does not
// contain. It is a SENTINEL because it is the one List failure that is the
// caller's mistake rather than the server's: it is raised before any query
// runs, and the HTTP layer answers 400 for it instead of logging an internal
// error for somebody's typo. Matching on the message text would be the only
// alternative, and the allow-list itself must not be duplicated outside this
// file — a second copy is a second thing to keep in step with platformSortColumns.
var ErrPlatformUnsupportedSort = errors.New("unsupported sort")

// platformOrderClause builds ORDER BY from the allow-list. platform_records.id breaks ties
// so pages never repeat or skip a row.
func platformOrderClause(filter *models.PlatformRecordFilter) (string, error) {
	key := filter.SortBy
	if key == "" {
		key = "created_at"
	}
	col, ok := platformSortColumns[key]
	if !ok {
		return "", fmt.Errorf("list eo records: %w sort_by %q", ErrPlatformUnsupportedSort, filter.SortBy)
	}
	dir := "DESC"
	switch strings.ToLower(filter.SortDir) {
	case "", "desc":
	case "asc":
		dir = "ASC"
	default:
		return "", fmt.Errorf("list eo records: %w sort_dir %q", ErrPlatformUnsupportedSort, filter.SortDir)
	}
	return col + " " + dir + ", platform_records.id ASC", nil
}

// PlatformSortKeys is the allow-listed sort_by values, for an API that wants to tell
// a caller what it may ask for. It is derived from platformSortColumns, never
// written out a second time.
func PlatformSortKeys() []string {
	out := make([]string, 0, len(platformSortColumns))
	for k := range platformSortColumns {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// applyPlatformRecordFilters is the one place a register's WHERE clause is built, so
// List and any later count or summary query cannot drift. Row-level visibility
// is applied here, unconditionally: no filter field can switch it off.
func applyPlatformRecordFilters(q *gorm.DB, f *models.PlatformRecordFilter) (*gorm.DB, error) {
	q = applyPlatformRecordVisibility(q, f)
	q = applyPlatformRecordClassification(q, f)
	q = applyPlatformRecordTypePermissions(q, f)

	if f.RecordID != nil {
		q = q.Where("platform_records.id = ?", *f.RecordID)
	}
	if len(f.RecordTypeID) > 0 {
		q = q.Where("platform_records.record_type_id IN ?", f.RecordTypeID)
	}
	if len(f.StateID) > 0 {
		q = q.Where("platform_records.state_id IN ?", f.StateID)
	}
	if len(f.OwningBodyID) > 0 {
		q = q.Where("platform_records.owning_body_id IN ?", f.OwningBodyID)
	}
	if len(f.AssignedUser) > 0 {
		q = q.Where("platform_records.assigned_user_id IN ?", f.AssignedUser)
	}
	if f.ParentID != nil {
		q = q.Where("platform_records.parent_record_id = ?", *f.ParentID)
	}
	if len(f.ParentIDs) > 0 {
		q = q.Where("platform_records.parent_record_id IN ?", f.ParentIDs)
	}
	if len(f.Priority) > 0 {
		q = q.Where("platform_records.priority IN ?", f.Priority)
	}
	if len(f.Sensitivity) > 0 {
		q = q.Where("platform_records.sensitivity IN ?", f.Sensitivity)
	}
	if len(f.Source) > 0 {
		q = q.Where("platform_records.source IN ?", f.Source)
	}
	if f.Search != "" {
		like := "%" + platformLikeEscaper.Replace(f.Search) + "%"
		q = q.Where("(platform_records.reference ILIKE ? OR platform_records.subject_ar ILIKE ? OR platform_records.subject_en ILIKE ?)", like, like, like)
	}
	if f.CreatedFrom != nil {
		q = q.Where("platform_records.created_at >= ?", *f.CreatedFrom)
	}
	if f.CreatedTo != nil {
		q = q.Where("platform_records.created_at <= ?", *f.CreatedTo)
	}
	if f.DueFrom != nil {
		q = q.Where("platform_records.due_date >= ?", *f.DueFrom)
	}
	if f.DueTo != nil {
		q = q.Where("platform_records.due_date <= ?", *f.DueTo)
	}
	if len(f.Values) > 0 {
		want, err := json.Marshal(f.Values)
		if err != nil {
			return nil, fmt.Errorf("list eo records: encode values filter: %w", err)
		}
		// "values" is a reserved word that GORM does not quote in a raw
		// fragment, so it is quoted by hand.
		q = q.Where(`platform_records."values" @> ?::jsonb`, string(want))
	}
	return applyPlatformTrackerFilters(q, f), nil
}

// Same rules as trackerRows and platformTrackerLookup.item, so a filter matches what the row shows.
const (
	platformTrackerStatusSQL = `(CASE
		WHEN platform_records.closed_at IS NOT NULL OR (SELECT s.state_type FROM workflow_states s WHERE s.id = platform_records.state_id) = 'terminal' THEN 'done'
		WHEN platform_records.due_date < NOW() AND COALESCE((SELECT s.code FROM workflow_states s WHERE s.id = platform_records.state_id), '') <> 'closed' THEN 'overdue'
		WHEN platform_records.state_id IS NULL OR (SELECT s.state_type FROM workflow_states s WHERE s.id = platform_records.state_id) = 'initial' THEN 'not_started'
		ELSE 'in_progress' END)`
	platformTrackerBodySQL        = `COALESCE(NULLIF(platform_records."values"->>'assigned_body', ''), platform_records.owning_body_id::text)`
	platformTrackerResponsibleSQL = `COALESCE(NULLIF(platform_records."values"->>'assignment_owner', ''), NULLIF(platform_records."values"->>'owner', ''), platform_records.assigned_user_id::text)`
)

func applyPlatformTrackerFilters(q *gorm.DB, f *models.PlatformRecordFilter) *gorm.DB {
	if len(f.TrackerStatus) > 0 {
		q = q.Where(platformTrackerStatusSQL+" IN ?", f.TrackerStatus)
	}
	if len(f.TrackerBody) > 0 {
		q = q.Where(platformTrackerBodySQL+" IN ?", f.TrackerBody)
	}
	if len(f.TrackerResponsible) > 0 {
		q = q.Where(platformTrackerResponsibleSQL+" IN ?", f.TrackerResponsible)
	}
	return q
}

func applyPlatformRecordClassification(q *gorm.DB, f *models.PlatformRecordFilter) *gorm.DB {
	if f.IsAdmin || f.ViewAllClassifications {
		return q
	}
	const level = `COALESCE(platform_records.sensitivity, '')`

	mine, mineArgs := "FALSE", []any(nil)
	if f.UserID != uuid.Nil {
		id := f.UserID.String()
		mine = `(platform_records.assigned_user_id = ? OR platform_records.created_by_id = ?` +
			` OR platform_records."values"->>'owner' = ? OR platform_records."values"->>'assignment_owner' = ?` +
			` OR jsonb_exists(CASE WHEN jsonb_typeof(platform_records."values"->'assistants') = 'array' THEN platform_records."values"->'assistants' ELSE '[]'::jsonb END, ?))`
		mineArgs = []any{f.UserID, f.UserID, id, id, id}
	}
	body, bodyArgs := "FALSE", []any(nil)
	if len(f.VisibleToDepartmentIDs) > 0 {
		bodies := make([]string, len(f.VisibleToDepartmentIDs))
		for i, id := range f.VisibleToDepartmentIDs {
			bodies[i] = id.String()
		}
		body = `(platform_records.owning_body_id IN ? OR platform_records."values"->>'` + platformVisibleToKey + `' IN ? OR platform_records."values"->>'` + platformAssignedBodyKey + `' IN ?)`
		bodyArgs = []any{f.VisibleToDepartmentIDs, bodies, bodies}
	}

	clause := level + ` NOT IN ('internal', 'confidential', 'highly_confidential')` +
		` OR (` + level + ` = 'internal' AND (` + mine + ` OR ` + body + `))` +
		` OR (` + level + ` = 'confidential' AND (` + mine + ` OR (platform_records.parent_record_id IS NOT NULL AND ` + body + `)))`
	args := make([]any, 0, 2*(len(mineArgs)+len(bodyArgs)))
	args = append(args, mineArgs...)
	args = append(args, bodyArgs...)
	args = append(args, mineArgs...)
	args = append(args, bodyArgs...)
	return q.Where("("+clause+")", args...)
}

// applyPlatformRecordVisibility enforces §7.11 row-level visibility. A record with a
// visible_to value is shown only to an admin, to its creator (the office that
// issued a referral must see it to consolidate), or to a caller whose bodies
// include that body; a record with none is unrestricted. A caller with no
// bodies and no UserID therefore sees unrestricted records only. The
// sensitivity label is deliberately not consulted: there is no clearance policy.
//
// A caller carrying ViewAllBodies (the eo:records:view_all_bodies permission,
// the oversight role's grant) sees every record in the registers it may
// otherwise see: this function lifts only the BODY restriction. It is not a
// read-only lift: every caller of this function, including the paths that
// locate a record for update, transition or delete, is lifted too.
// applyPlatformRecordTypePermissions is a separate clause, ANDed by
// applyPlatformRecordFilters, and still limits the caller to the types it holds a
// view code on — so the flag composes with the per-type gate and widens no
// register.
func applyPlatformRecordVisibility(q *gorm.DB, f *models.PlatformRecordFilter) *gorm.DB {
	if f.IsAdmin {
		return q
	}
	if f.ViewAllBodies {
		return q
	}
	const restrictedTo = `platform_records."values"->>'` + platformVisibleToKey + `'`
	clauses := []string{restrictedTo + " IS NULL"}
	args := []any{}
	if f.UserID != uuid.Nil {
		clauses = append(clauses, "platform_records.created_by_id = ?")
		args = append(args, f.UserID)
	}
	if len(f.VisibleToDepartmentIDs) > 0 {
		bodies := make([]string, len(f.VisibleToDepartmentIDs))
		for i, id := range f.VisibleToDepartmentIDs {
			bodies[i] = id.String()
		}
		clauses = append(clauses, restrictedTo+" IN ?")
		args = append(args, bodies)
	}
	return q.Where("("+strings.Join(clauses, " OR ")+")", args...)
}

// applyPlatformRecordTypePermissions enforces §7.11's PER-TYPE permissions over the
// register. It is the second half of the control middleware.PlatformTypePermission
// starts: that gate answers 403 for one record reached by its id, and a route
// check cannot narrow a result set — without this clause a caller who does not
// hold eo:platform_decision_record:view is refused one Decision Record and shown
// every Decision Record by GET /platform-records.
//
// IT LIVES HERE, beside applyPlatformRecordVisibility and for that function's own
// reason: a new endpoint that queries the register cannot bypass it. It
// composes with visibility rather than replacing it — the two are ANDed, so a
// caller who passes the type gate can still be refused by visible_to.
//
// IT FAILS CLOSED. The keys come from the caller's own permission codes; a
// caller holding none matches no type and sees an EMPTY register. A filter
// that treated "no codes supplied" as "no restriction" would be switched off
// by every caller who forgot to supply them, which is exactly the inert guard
// this mechanism has been for two plans.
//
// THE CODE FORMAT NEVER REACHES SQL. The keys are derived in Go by
// models.PlatformTypeKeysFromPermissionCodes, the inverse of the function the seed
// writes the codes with; a literal 'eo:' || key || ':view' in this WHERE
// clause would be a second spelling that nothing could keep in step with the
// seed — the shape of the Plan 1 Critical where visibility was seeded under
// `visibility` and read as `visible_to`.
//
// The subquery names the TABLE rather than the model, deliberately: GORM would
// add deleted_at IS NULL for the model, and soft-deleting a record type would
// then drop its records out of the restricted set and unhide them for
// everybody. Deleting a type is a configuration change, not a declassification.
func applyPlatformRecordTypePermissions(q *gorm.DB, f *models.PlatformRecordFilter) *gorm.DB {
	if f.IsAdmin {
		return q
	}
	keys := models.PlatformTypeKeysFromPermissionCodes(f.PermissionCodes, models.PlatformTypePermissionView)
	allowed := q.Session(&gorm.Session{NewDB: true}).
		Table("platform_record_types").
		Select("id").
		Where("key IN ?", keys)
	return q.Where("platform_records.record_type_id IN (?)", allowed)
}

// platformLikeEscaper makes a search term match literally inside ILIKE.
var platformLikeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func (r *platformRecordRepository) UserNames(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	return r.platformActorNames(ctx, ids)
}

func (r *platformRecordRepository) BodyNames(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][2]string, error) {
	out := map[uuid.UUID][2]string{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []struct {
		ID     uuid.UUID
		Name   string
		NameAr string
	}
	if err := r.db.WithContext(ctx).
		Table("departments").
		Select("id, name, name_ar").
		Where("id IN ?", ids).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read body names: %w", err)
	}
	for _, row := range rows {
		out[row.ID] = [2]string{row.Name, row.NameAr}
	}
	return out, nil
}

func (r *platformRecordRepository) StateTypes(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	out := map[uuid.UUID]string{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []struct {
		ID        uuid.UUID
		StateType string
	}
	if err := r.db.WithContext(ctx).
		Table("workflow_states").
		Select("id, state_type").
		Where("id IN ?", ids).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read state types: %w", err)
	}
	for _, row := range rows {
		out[row.ID] = row.StateType
	}
	return out, nil
}

func (r *platformRecordRepository) HeadedBodies(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	if err := r.db.WithContext(ctx).
		Table("departments").
		Where("manager_id = ? AND deleted_at IS NULL", userID).
		Pluck("id", &ids).Error; err != nil {
		return nil, fmt.Errorf("read the bodies user %s heads: %w", userID, err)
	}
	return ids, nil
}

func (r *platformRecordRepository) UserBodies(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	if err := r.db.WithContext(ctx).Raw(`
		SELECT department_id FROM users WHERE id = ? AND department_id IS NOT NULL AND deleted_at IS NULL
		UNION
		SELECT department_id FROM user_departments WHERE user_id = ?`, userID, userID).
		Scan(&ids).Error; err != nil {
		return nil, fmt.Errorf("read the bodies of user %s: %w", userID, err)
	}
	return ids, nil
}

func (r *platformRecordRepository) BodyManagers(ctx context.Context, bodyIDs []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	out := map[uuid.UUID]uuid.UUID{}
	if len(bodyIDs) == 0 {
		return out, nil
	}
	var rows []struct {
		ID        uuid.UUID
		ManagerID *uuid.UUID
	}
	if err := r.db.WithContext(ctx).
		Table("departments").
		Select("id, manager_id").
		Where("id IN ? AND deleted_at IS NULL", bodyIDs).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read body managers: %w", err)
	}
	for _, row := range rows {
		if row.ManagerID != nil {
			out[row.ID] = *row.ManagerID
		}
	}
	return out, nil
}

type PlatformDirectoryUser struct {
	ID            uuid.UUID   `json:"id"`
	FirstName     string      `json:"first_name"`
	LastName      string      `json:"last_name"`
	Username      string      `json:"username"`
	Email         string      `json:"email"`
	IsActive      bool        `json:"is_active"`
	DepartmentIDs []uuid.UUID `gorm:"-" json:"department_ids"`
}

type PlatformDirectoryBody struct {
	ID        uuid.UUID  `json:"id"`
	Name      string     `json:"name"`
	NameAr    string     `json:"name_ar"`
	Code      string     `json:"code"`
	Type      string     `json:"type"`
	ParentID  *uuid.UUID `json:"parent_id"`
	SortOrder int        `json:"sort_order"`
	IsActive  bool       `json:"is_active"`
	ManagerID *uuid.UUID `json:"manager_id"`
}

func (r *platformRecordRepository) DirectoryUsers(ctx context.Context) ([]PlatformDirectoryUser, error) {
	var rows []PlatformDirectoryUser
	if err := r.db.WithContext(ctx).
		Table("users").
		Select("id, COALESCE(first_name, '') AS first_name, COALESCE(last_name, '') AS last_name, username, email, COALESCE(is_active, true) AS is_active").
		Where("deleted_at IS NULL").
		Order("first_name, last_name, username").
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read the EO user directory: %w", err)
	}
	var links []struct {
		UserID       uuid.UUID
		DepartmentID uuid.UUID
	}
	if err := r.db.WithContext(ctx).Raw(`SELECT id AS user_id, department_id FROM users WHERE deleted_at IS NULL AND department_id IS NOT NULL
		UNION SELECT user_id, department_id FROM user_departments`).Scan(&links).Error; err != nil {
		return nil, fmt.Errorf("read the departments of the EO user directory: %w", err)
	}
	byUser := make(map[uuid.UUID][]uuid.UUID, len(links))
	for _, l := range links {
		byUser[l.UserID] = append(byUser[l.UserID], l.DepartmentID)
	}
	for i := range rows {
		rows[i].DepartmentIDs = byUser[rows[i].ID]
		if rows[i].DepartmentIDs == nil {
			rows[i].DepartmentIDs = []uuid.UUID{}
		}
	}
	return rows, nil
}

func (r *platformRecordRepository) DirectoryBodies(ctx context.Context) ([]PlatformDirectoryBody, error) {
	var rows []PlatformDirectoryBody
	if err := r.db.WithContext(ctx).
		Table("departments").
		Select("id, name, COALESCE(name_ar, '') AS name_ar, COALESCE(code, '') AS code, COALESCE(type, 'internal') AS type, parent_id, COALESCE(sort_order, 0) AS sort_order, COALESCE(is_active, true) AS is_active, manager_id").
		Where("deleted_at IS NULL").
		Order("sort_order, name").
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read the EO body directory: %w", err)
	}
	return rows, nil
}

func (r *platformRecordRepository) PlatformWorkflowStates(ctx context.Context, workflowID uuid.UUID) ([]models.WorkflowState, error) {
	var states []models.WorkflowState
	if err := r.db.WithContext(ctx).
		Where("workflow_id = ? AND EXISTS (SELECT 1 FROM platform_record_types t WHERE t.workflow_id = ? AND t.deleted_at IS NULL)", workflowID, workflowID).
		Order("sort_order, name").
		Find(&states).Error; err != nil {
		return nil, fmt.Errorf("read the states of workflow %s: %w", workflowID, err)
	}
	return states, nil
}
