package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/automax/backend/internal/models"
)

// PlatformEscalationEventRepository stores Platform's breach log (spec §7.8), a table of
// its own: the incident product's breach log is not touched.
type PlatformEscalationEventRepository interface {
	// Record inserts the event unless one already exists for the same record,
	// state, policy, step and breached_at, and reports whether it inserted.
	// It is what makes a timer's at-least-once delivery record one breach.
	Record(ctx context.Context, ev *models.PlatformEscalationEvent) (created bool, err error)
	// ListForRecord returns the record's events, earliest breach first.
	ListForRecord(ctx context.Context, recordID uuid.UUID) ([]models.PlatformEscalationEvent, error)
}

type platformEscalationEventRepository struct {
	db *gorm.DB
}

func NewPlatformEscalationEventRepository(db *gorm.DB) PlatformEscalationEventRepository {
	return &platformEscalationEventRepository{db: db}
}

func (r *platformEscalationEventRepository) Record(ctx context.Context, ev *models.PlatformEscalationEvent) (bool, error) {
	if ev.RecordID == uuid.Nil || ev.RecordTypeID == uuid.Nil || ev.StateID == uuid.Nil || ev.PolicyID == uuid.Nil || ev.BreachedAt.IsZero() {
		return false, fmt.Errorf("record escalation event: record_id, record_type_id, state_id, policy_id and breached_at are required")
	}
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(ev)
	if res.Error != nil {
		return false, fmt.Errorf("record escalation event: %w", res.Error)
	}
	return res.RowsAffected == 1, nil
}

func (r *platformEscalationEventRepository) ListForRecord(ctx context.Context, recordID uuid.UUID) ([]models.PlatformEscalationEvent, error) {
	var out []models.PlatformEscalationEvent
	if err := r.db.WithContext(ctx).Where("platform_escalation_events.record_id = ?", recordID).
		Order("platform_escalation_events.breached_at, platform_escalation_events.step_index").Find(&out).Error; err != nil {
		return nil, fmt.Errorf("list escalation events: %w", err)
	}
	return out, nil
}

type PlatformEscalatedRecordsReader interface {
	EscalatedRecordIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error)
}

func (r *platformEscalationEventRepository) EscalatedRecordIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := map[uuid.UUID]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	var found []uuid.UUID
	if err := r.db.WithContext(ctx).Model(&models.PlatformEscalationEvent{}).
		Where("platform_escalation_events.record_id IN ?", ids).
		Distinct("platform_escalation_events.record_id").Pluck("platform_escalation_events.record_id", &found).Error; err != nil {
		return nil, fmt.Errorf("read escalated records: %w", err)
	}
	for _, id := range found {
		out[id] = true
	}
	return out, nil
}
