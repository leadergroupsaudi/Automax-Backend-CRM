package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/automax/backend/pkg/i18n"
)

type platformFieldLinkConfig struct {
	LinkTypeKey string `json:"link_type_key"`
}

func platformFieldLinkTypeKey(f models.PlatformFieldDef) string {
	if f.Kind != models.PlatformKindLink || len(f.Config) == 0 {
		return ""
	}
	var c platformFieldLinkConfig
	if err := json.Unmarshal(f.Config, &c); err != nil {
		return ""
	}
	return strings.TrimSpace(c.LinkTypeKey)
}

func platformFieldLinks(ctx context.Context, r repository.PlatformRecordRepository, rt repository.PlatformRecordTypeRepository, fields []models.PlatformFieldDef, rec *models.PlatformRecord, isNew bool, actor *models.User) ([]*models.PlatformRecordLink, error) {
	values := platformFlattenStored(rec)
	var existing []models.PlatformRecordLink
	if !isNew {
		var err error
		if existing, err = r.LinksFrom(ctx, rec.ID); err != nil {
			return nil, err
		}
	}
	errs := map[string]string{}
	var out []*models.PlatformRecordLink
	for _, f := range fields {
		key := platformFieldLinkTypeKey(f)
		if key == "" {
			continue
		}
		raw := strings.TrimSpace(fmt.Sprint(values[f.Key]))
		if platformIsEmpty(values[f.Key]) {
			raw = ""
		}
		var current *models.PlatformRecordLink
		for i := range existing {
			if existing[i].LinkTypeKey == key && existing[i].FromRecordID == rec.ID {
				current = &existing[i]
				break
			}
		}
		if current != nil {
			if raw != current.ToRecordID.String() {
				errs[f.Key] = i18n.T(ctx, "platform_field_link_fixed")
			}
			continue
		}
		if raw == "" {
			continue
		}
		targetID, err := uuid.Parse(raw)
		if err != nil {
			errs[f.Key] = i18n.T(ctx, "platform_field_link_target_missing")
			continue
		}
		target, err := r.GetAnyByID(ctx, targetID)
		if err != nil {
			return nil, err
		}
		if target == nil {
			errs[f.Key] = i18n.T(ctx, "platform_field_link_target_missing")
			continue
		}
		lt, err := rt.GetLinkTypeByKey(ctx, key)
		if err != nil {
			return nil, err
		}
		if lt == nil {
			return nil, fmt.Errorf("field %q names link type %q, which does not exist", f.Key, key)
		}
		if err := ValidateLink(lt, rec, target, existing); err != nil {
			errs[f.Key] = i18n.T(ctx, "platform_field_link_target_invalid")
			continue
		}
		out = append(out, &models.PlatformRecordLink{
			ID:               uuid.New(),
			FromRecordID:     rec.ID,
			FromRecordTypeID: rec.RecordTypeID,
			ToRecordID:       target.ID,
			ToRecordTypeID:   target.RecordTypeID,
			LinkTypeKey:      lt.Key,
			CreatedByID:      &actor.ID,
		})
	}
	if err := platformValidationError(errs); err != nil {
		return nil, err
	}
	return out, nil
}
