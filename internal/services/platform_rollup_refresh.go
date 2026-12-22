package services

import (
	"context"
	"encoding/json"
	"fmt"
	"log"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
)

const platformRollupRefreshMaxDepth = 6

func platformRefreshAncestorRollups(ctx context.Context, records repository.PlatformRecordRepository, rec *models.PlatformRecord) {
	if rec == nil || records == nil || rec.ParentRecordID == nil {
		return
	}
	err := records.Transaction(ctx, func(r repository.PlatformRecordRepository, rt repository.PlatformRecordTypeRepository, _ repository.PlatformTimerRepository) error {
		child := rec
		for depth := 0; depth < platformRollupRefreshMaxDepth && child.ParentRecordID != nil; depth++ {
			parent, err := r.GetAnyByID(ctx, *child.ParentRecordID)
			if err != nil || parent == nil {
				return err
			}
			if err := platformRefreshRollupsOf(ctx, r, rt, parent); err != nil {
				return err
			}
			child = parent
		}
		return nil
	})
	if err != nil {
		log.Printf("platform: record %s: roll-up refresh failed: %v", rec.Reference, err)
	}
}

func platformRefreshRollupsOf(ctx context.Context, r repository.PlatformRecordRepository, rt repository.PlatformRecordTypeRepository, parent *models.PlatformRecord) error {
	t, err := rt.GetByID(ctx, parent.RecordTypeID)
	if err != nil || t == nil {
		return err
	}
	fields, err := platformEffectiveFields(ctx, rt, t)
	if err != nil {
		return err
	}
	keys := platformChildRollupKeys(fields)
	if len(keys) == 0 {
		return nil
	}
	fresh, err := r.LockForUpdate(ctx, parent.ID, parent.RecordTypeID)
	if err != nil || fresh == nil {
		return err
	}
	before := platformFlattenStored(fresh)
	platformApplyDerived(ctx, fields, fresh, &platformRecordDeps{records: r, types: rt})
	after := platformFlattenStored(fresh)
	for _, k := range keys {
		if !platformValuesEqual(before[k], after[k]) {
			if err := r.Update(ctx, fresh); err != nil {
				return fmt.Errorf("store the roll-ups of %s: %w", fresh.Reference, err)
			}
			return nil
		}
	}
	return nil
}

func platformChildRollupKeys(fields []models.PlatformFieldDef) []string {
	var keys []string
	for _, f := range fields {
		if f.Provenance != models.PlatformProvenanceDerived || len(f.RecomputeOn) == 0 {
			continue
		}
		var deps []platformDependency
		if err := json.Unmarshal(f.RecomputeOn, &deps); err != nil {
			continue
		}
		for _, d := range deps {
			if d.Scope == platformScopeChild {
				keys = append(keys, f.Key)
				break
			}
		}
	}
	return keys
}
