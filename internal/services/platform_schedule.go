package services

import (
	"context"
	"fmt"
	"github.com/automax/backend/pkg/i18n"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/google/uuid"
)

const (
	platformScheduleDirectiveKey  = "platform_directive"
	platformSchedulePlanKey       = "platform_execution_plan"
	platformScheduleAssignmentKey = "platform_assignment"
	platformSchedulePlanDueKey    = "plan_submission_date"
	platformScheduleSearchDepth   = 4
)

var platformScheduledTypes = map[string]bool{
	platformScheduleDirectiveKey: true,
}

func platformSchedulePlanDue(typeKey string, rec *models.PlatformRecord) {
	if typeKey != platformSchedulePlanKey || rec == nil {
		return
	}
	rec.DueDate = platformParseDay(platformDecodeValues(rec.Values)[platformSchedulePlanDueKey])
}

func platformScheduleCheck(ctx context.Context, deps DependencyLoader, typeKey string, rec *models.PlatformRecord) (map[string]string, error) {
	if rec == nil || deps == nil {
		return nil, nil
	}
	var key string
	var own *time.Time
	switch typeKey {
	case platformSchedulePlanKey:
		key = platformSchedulePlanDueKey
		own = platformParseDay(platformDecodeValues(rec.Values)[platformSchedulePlanDueKey])
	case platformScheduleAssignmentKey:
		key = "due_date"
		if rec.DueDate != nil {
			own = platformParseDay(rec.DueDate.Format("2006-01-02"))
		}
	default:
		return nil, nil
	}
	dir, err := deps.Ancestor(ctx, rec, platformScheduleDirectiveKey)
	if err != nil {
		return nil, fmt.Errorf("due date check: %w", err)
	}
	if dir == nil || dir.DueDate == nil {
		return nil, nil
	}
	due := platformParseDay(dir.DueDate.Format("2006-01-02"))
	if typeKey == platformScheduleAssignmentKey && own == nil {
		rec.DueDate = due
		return nil, nil
	}
	if own != nil && due != nil && own.After(*due) {
		return map[string]string{key: i18n.Tf(ctx, "platform_date_after_directive_due", platformDay(due))}, nil
	}
	return nil, nil
}

func platformRefreshSchedule(ctx context.Context, records repository.PlatformRecordRepository, rec *models.PlatformRecord) {
	if rec == nil || records == nil {
		return
	}
	err := records.Transaction(ctx, func(r repository.PlatformRecordRepository, rt repository.PlatformRecordTypeRepository, timers repository.PlatformTimerRepository) error {
		ids := map[string]uuid.UUID{}
		for _, key := range []string{platformScheduleDirectiveKey, platformScheduleAssignmentKey} {
			t, err := rt.GetByKey(ctx, key)
			if err != nil {
				return err
			}
			if t == nil {
				return nil
			}
			ids[key] = t.ID
		}
		dir, err := platformScheduleDirectiveOf(ctx, r, rec, ids[platformScheduleDirectiveKey])
		if err != nil || dir == nil || dir.DueDate == nil {
			return err
		}
		byType, err := platformScheduleDescendants(ctx, r, dir.ID, ids)
		if err != nil {
			return err
		}
		due := platformParseDay(dir.DueDate.Format("2006-01-02"))
		for _, asg := range byType[ids[platformScheduleAssignmentKey]] {
			if asg.DueDate != nil && !asg.DueDate.After(*due) {
				continue
			}
			if err := platformScheduleSetDue(ctx, r, rt, timers, rec, asg, due); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		log.Printf("platform: record %s: schedule refresh failed: %v", rec.Reference, err)
	}
}

func platformScheduleDirectiveOf(ctx context.Context, r repository.PlatformRecordRepository, rec *models.PlatformRecord, dirTypeID uuid.UUID) (*models.PlatformRecord, error) {
	cur := rec
	for depth := 0; depth <= platformScheduleSearchDepth && cur != nil; depth++ {
		if cur.RecordTypeID == dirTypeID {
			return r.GetAnyByID(ctx, cur.ID)
		}
		if cur.ParentRecordID == nil {
			return nil, nil
		}
		next, err := r.GetAnyByID(ctx, *cur.ParentRecordID)
		if err != nil {
			return nil, err
		}
		cur = next
	}
	return nil, nil
}

func platformScheduleDescendants(ctx context.Context, r repository.PlatformRecordRepository, rootID uuid.UUID, ids map[string]uuid.UUID) (map[uuid.UUID][]models.PlatformRecord, error) {
	wanted := map[uuid.UUID]bool{ids[platformScheduleAssignmentKey]: true}
	out := map[uuid.UUID][]models.PlatformRecord{}
	frontier := []uuid.UUID{rootID}
	for depth := 0; depth < platformScheduleSearchDepth && len(frontier) > 0; depth++ {
		var next []uuid.UUID
		for _, id := range frontier {
			kids, err := r.Children(ctx, id, nil)
			if err != nil {
				return nil, err
			}
			for _, k := range kids {
				if wanted[k.RecordTypeID] {
					out[k.RecordTypeID] = append(out[k.RecordTypeID], k)
				}
				next = append(next, k.ID)
			}
		}
		frontier = next
	}
	return out, nil
}

func platformScheduleSetDue(ctx context.Context, r repository.PlatformRecordRepository, rt repository.PlatformRecordTypeRepository, timers repository.PlatformTimerRepository, target *models.PlatformRecord, rec models.PlatformRecord, due *time.Time) error {
	if target != nil && target.ID == rec.ID {
		target.DueDate = due
	}
	if platformSameDay(rec.DueDate, due) {
		return nil
	}
	fresh, err := r.LockForUpdate(ctx, rec.ID, rec.RecordTypeID)
	if err != nil || fresh == nil {
		return err
	}
	fresh.DueDate = due
	if err := r.Update(ctx, fresh); err != nil {
		return fmt.Errorf("store the due date of %s: %w", fresh.Reference, err)
	}
	return platformRearmDueTimers(ctx, r, rt, timers, fresh)
}

func platformSameDay(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.UTC().Format("2006-01-02") == b.UTC().Format("2006-01-02")
}

func platformTrackerFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	}
	return 0, false
}

func ptrUUID(id uuid.UUID) *uuid.UUID { return &id }

func PlatformEffectiveFieldsOf(ctx context.Context, types repository.PlatformRecordTypeRepository, t *models.PlatformRecordType) ([]models.PlatformFieldDef, error) {
	return platformEffectiveFields(ctx, types, t)
}
