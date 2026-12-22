package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var platformRevisionHiddenKeys = map[string]bool{
	"referral_tree": true,
	"created_at":    true,
	"updated_at":    true,
}

func (r *platformRecordRepository) CreateComment(ctx context.Context, c *models.PlatformRecordComment) error {
	if err := r.db.WithContext(ctx).Create(c).Error; err != nil {
		return fmt.Errorf("create comment on eo record %s: %w", c.RecordID, err)
	}
	return nil
}

func (r *platformRecordRepository) HistoryBelongsTo(ctx context.Context, historyID, recordID, recordTypeID uuid.UUID) (bool, error) {
	var n int64
	if err := r.db.WithContext(ctx).
		Model(&models.PlatformRecordHistory{}).
		Where("id = ? AND record_id = ? AND record_type_id = ?", historyID, recordID, recordTypeID).
		Count(&n).Error; err != nil {
		return false, fmt.Errorf("check revision %s: %w", historyID, err)
	}
	return n > 0, nil
}

func (r *platformRecordRepository) Comments(ctx context.Context, recordID, recordTypeID uuid.UUID) ([]models.PlatformRecordCommentEntry, error) {
	var rows []models.PlatformRecordComment
	if err := r.db.WithContext(ctx).
		Where("record_id = ? AND record_type_id = ?", recordID, recordTypeID).
		Order("created_at DESC, id ASC").
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("read comments of eo record %s: %w", recordID, err)
	}
	return r.commentEntries(ctx, rows)
}

func (r *platformRecordRepository) commentEntries(ctx context.Context, rows []models.PlatformRecordComment) ([]models.PlatformRecordCommentEntry, error) {
	out := make([]models.PlatformRecordCommentEntry, 0, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	seen := map[uuid.UUID]bool{}
	var ids []uuid.UUID
	for _, c := range rows {
		if c.AuthorID != nil && !seen[*c.AuthorID] {
			seen[*c.AuthorID] = true
			ids = append(ids, *c.AuthorID)
		}
	}
	names, err := r.platformActorNames(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, c := range rows {
		e := models.PlatformRecordCommentEntry{
			ID:         c.ID,
			RecordID:   c.RecordID,
			RevisionID: c.HistoryID,
			Kind:       c.Kind,
			Body:       c.Body,
			AuthorID:   c.AuthorID,
			CreatedAt:  c.CreatedAt,
		}
		if c.AuthorID != nil {
			e.AuthorName = names[*c.AuthorID]
		}
		out = append(out, e)
	}
	return out, nil
}

func (r *platformRecordRepository) Revisions(ctx context.Context, recordID, recordTypeID uuid.UUID, fields []models.PlatformFieldDef, page, limit int) ([]models.PlatformRecordRevision, int64, error) {
	page, limit = platformClampPaging(page, limit)
	scope := func() *gorm.DB {
		return r.db.WithContext(ctx).
			Model(&models.PlatformRecordHistory{}).
			Where("platform_record_history.record_id = ? AND platform_record_history.record_type_id = ?", recordID, recordTypeID)
	}

	var total int64
	if err := scope().Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("count revisions of eo record %s: %w", recordID, err)
	}
	var rows []models.PlatformRecordHistory
	if err := scope().
		Order(platformHistoryOrder).
		Offset((page - 1) * limit).
		Limit(limit).
		Find(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("read revisions of eo record %s: %w", recordID, err)
	}
	out := make([]models.PlatformRecordRevision, 0, len(rows))
	if len(rows) == 0 {
		return out, total, nil
	}

	actors, err := r.platformActorNames(ctx, platformDistinctIDs(rows, func(h *models.PlatformRecordHistory) []*uuid.UUID {
		return []*uuid.UUID{h.PerformedByID}
	}))
	if err != nil {
		return nil, 0, err
	}
	states, err := r.platformStateNames(ctx, platformDistinctIDs(rows, func(h *models.PlatformRecordHistory) []*uuid.UUID {
		return []*uuid.UUID{h.FromStateID, h.ToStateID}
	}))
	if err != nil {
		return nil, 0, err
	}

	historyIDs := make([]uuid.UUID, 0, len(rows))
	for _, h := range rows {
		historyIDs = append(historyIDs, h.ID)
	}
	var commentRows []models.PlatformRecordComment
	if err := r.db.WithContext(ctx).
		Where("history_id IN ?", historyIDs).
		Order("created_at ASC, id ASC").
		Find(&commentRows).Error; err != nil {
		return nil, 0, fmt.Errorf("read revision comments of eo record %s: %w", recordID, err)
	}
	commentEntries, err := r.commentEntries(ctx, commentRows)
	if err != nil {
		return nil, 0, err
	}
	byHistory := map[uuid.UUID][]models.PlatformRecordCommentEntry{}
	for _, c := range commentEntries {
		if c.RevisionID != nil {
			byHistory[*c.RevisionID] = append(byHistory[*c.RevisionID], c)
		}
	}

	offset := (page - 1) * limit
	for i, h := range rows {
		rev := models.PlatformRecordRevision{
			ID:             h.ID,
			RevisionNumber: int(total) - offset - i,
			Action:         platformRevisionAction(h),
			TransitionID:   h.TransitionID,
			FromStateID:    h.FromStateID,
			ToStateID:      h.ToStateID,
			PerformedByID:  h.PerformedByID,
			IsSystemAction: h.IsSystemAction,
			Comment:        h.Comment,
			CreatedAt:      h.CreatedAt,
			Changes:        platformRevisionChanges(fields, h.OldValues, h.NewValues),
			Comments:       byHistory[h.ID],
		}
		if rev.Comments == nil {
			rev.Comments = []models.PlatformRecordCommentEntry{}
		}
		if h.PerformedByID != nil {
			rev.PerformedByName = actors[*h.PerformedByID]
		}
		if h.FromStateID != nil {
			rev.FromStateName, rev.FromStateNameAr = states[*h.FromStateID].Name, states[*h.FromStateID].NameAr
		}
		if h.ToStateID != nil {
			rev.ToStateName, rev.ToStateNameAr = states[*h.ToStateID].Name, states[*h.ToStateID].NameAr
		}
		out = append(out, rev)
	}
	return out, total, nil
}

func platformRevisionAction(h models.PlatformRecordHistory) string {
	switch {
	case h.TransitionID != nil:
		return "transition"
	case h.IsSystemAction:
		return "system"
	case h.FromStateID == nil && h.ToStateID != nil:
		return "created"
	default:
		return "updated"
	}
}

func platformRevisionChanges(fields []models.PlatformFieldDef, oldRaw, newRaw []byte) []models.PlatformRevisionChange {
	oldV, newV := map[string]any{}, map[string]any{}
	if len(oldRaw) > 0 {
		_ = json.Unmarshal(oldRaw, &oldV)
	}
	if len(newRaw) > 0 {
		_ = json.Unmarshal(newRaw, &newV)
	}
	out := []models.PlatformRevisionChange{}
	for _, f := range fields {
		if platformRevisionHiddenKeys[f.Key] {
			continue
		}
		o, hasOld := oldV[f.Key]
		n, hasNew := newV[f.Key]
		if !hasOld && !hasNew {
			continue
		}
		if platformRevisionSame(o, n) {
			continue
		}
		label := strings.TrimSpace(f.Label)
		if label == "" {
			label = f.Key
		}
		out = append(out, models.PlatformRevisionChange{
			Field:   f.Key,
			Label:   label,
			LabelAr: f.LabelAr,
			Kind:    f.Kind,
			Old:     o,
			New:     n,
		})
	}
	return out
}

func platformRevisionSame(a, b any) bool {
	if platformRevisionEmpty(a) && platformRevisionEmpty(b) {
		return true
	}
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(ja) == string(jb)
}

func platformRevisionEmpty(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(x) == ""
	case []any:
		return len(x) == 0
	}
	return false
}
