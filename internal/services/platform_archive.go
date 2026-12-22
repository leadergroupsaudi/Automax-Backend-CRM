package services

import (
	"context"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/automax/backend/pkg/i18n"
	"github.com/google/uuid"
)

const platformArchiveRootTypeKey = "platform_directive"

func PlatformArchivedBy(ctx context.Context, records repository.PlatformRecordRepository, types repository.PlatformRecordTypeRepository, rec *models.PlatformRecord) (*models.PlatformRecord, error) {
	if rec == nil || platformIsNil(records) || platformIsNil(types) {
		return nil, nil
	}
	root, err := types.GetByKey(ctx, platformArchiveRootTypeKey)
	if err != nil || root == nil {
		return nil, err
	}
	if rec.RecordTypeID == root.ID {
		if rec.ClosedAt != nil {
			return rec, nil
		}
		return nil, nil
	}
	if rec.ParentRecordID == nil {
		return nil, nil
	}
	ancestors, err := WalkAncestors(ctx, rec, func(id uuid.UUID) (*models.PlatformRecord, error) {
		return records.GetAnyByID(ctx, id)
	}, 0)
	if err != nil {
		return nil, err
	}
	for i := range ancestors {
		if ancestors[i].RecordTypeID == root.ID {
			if ancestors[i].ClosedAt != nil {
				return &ancestors[i], nil
			}
			return nil, nil
		}
	}
	return nil, nil
}

func PlatformArchivedMessage(ctx context.Context, root *models.PlatformRecord) string {
	return i18n.Tf(ctx, "platform_record_archived", root.Reference)
}

func platformRefuseArchived(ctx context.Context, records repository.PlatformRecordRepository, types repository.PlatformRecordTypeRepository, rec *models.PlatformRecord) error {
	if platformIsSystemRun(ctx) {
		return nil
	}
	root, err := PlatformArchivedBy(ctx, records, types, rec)
	if err != nil {
		return err
	}
	if root == nil {
		return nil
	}
	return platformValidationError(map[string]string{"status": PlatformArchivedMessage(ctx, root)})
}
