package repository

import (
	"context"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// PlatformRecordFileRepository stores upload metadata for Platform record files
// (platform_record_files). It never decides which files a record has; the record's
// field values do.
type PlatformRecordFileRepository interface {
	// Create inserts the row. A second upload row for the same
	// (record_id, documenta_file_id) is ignored, not an error.
	Create(ctx context.Context, f *models.PlatformRecordFile) error
	// ListByRecord returns the rows of recordID whose Documenta id is in
	// fileIDs, with the uploader's roles and departments preloaded.
	ListByRecord(ctx context.Context, recordID uuid.UUID, fileIDs []string) ([]models.PlatformRecordFile, error)
	// Get returns the row for one file of a record, or nil when there is none.
	Get(ctx context.Context, recordID uuid.UUID, fileID string) (*models.PlatformRecordFile, error)
}

type platformRecordFileRepository struct {
	db *gorm.DB
}

func NewPlatformRecordFileRepository(db *gorm.DB) PlatformRecordFileRepository {
	return &platformRecordFileRepository{db: db}
}

func (r *platformRecordFileRepository) Create(ctx context.Context, f *models.PlatformRecordFile) error {
	return r.db.WithContext(ctx).
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "record_id"}, {Name: "documenta_file_id"}},
			DoNothing: true,
		}).
		Create(f).Error
}

func (r *platformRecordFileRepository) ListByRecord(ctx context.Context, recordID uuid.UUID, fileIDs []string) ([]models.PlatformRecordFile, error) {
	if len(fileIDs) == 0 {
		return nil, nil
	}
	var rows []models.PlatformRecordFile
	err := r.db.WithContext(ctx).
		Preload("UploadedBy").
		Preload("UploadedBy.Roles").
		Preload("UploadedBy.Departments").
		Where("record_id = ? AND documenta_file_id IN ?", recordID, fileIDs).
		Find(&rows).Error
	return rows, err
}

func (r *platformRecordFileRepository) Get(ctx context.Context, recordID uuid.UUID, fileID string) (*models.PlatformRecordFile, error) {
	var rows []models.PlatformRecordFile
	if err := r.db.WithContext(ctx).
		Where("record_id = ? AND documenta_file_id = ?", recordID, fileID).
		Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}
