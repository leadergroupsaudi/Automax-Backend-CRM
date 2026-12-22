package models

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// PlatformRecordFile records one upload into an Platform record's Documenta folder: who
// uploaded it and the name, type and size the upload reported.
//
// It is METADATA, NOT THE REGISTER. Which files a record has is decided by
// its `file` / `multi_file` field values alone; a row here for an id no field
// holds any more (the file was removed by an edit) is simply not listed.
//
// There is no foreign key to platform_records: that table's primary key is
// composite (id, record_type_id) and partitioned, and a row here outliving a
// deleted record is harmless.
type PlatformRecordFile struct {
	ID              uuid.UUID  `gorm:"type:uuid;primary_key" json:"id"`
	RecordID        uuid.UUID  `gorm:"type:uuid;not null;index;uniqueIndex:idx_platform_record_files_record_file" json:"record_id"`
	DocumentaFileID string     `gorm:"size:100;not null;index;uniqueIndex:idx_platform_record_files_record_file" json:"documenta_file_id"`
	FileName        string     `gorm:"size:500" json:"file_name"`
	MimeType        string     `gorm:"size:255" json:"mime_type"`
	FileSize        int64      `json:"file_size"`
	UploadedByID    *uuid.UUID `gorm:"type:uuid" json:"uploaded_by_id"`
	UploadedBy      *User      `gorm:"foreignKey:UploadedByID" json:"-"`
	CreatedAt       time.Time  `json:"created_at"`
}

func (PlatformRecordFile) TableName() string { return "platform_record_files" }

func (x *PlatformRecordFile) BeforeCreate(tx *gorm.DB) error {
	if x.ID == uuid.Nil {
		x.ID = uuid.New()
	}
	return nil
}

// PlatformRecordFileEntry is one item of GET /platform-records/:id/files. The field names
// are a contract with the frontend's Attachments tab.
type PlatformRecordFileEntry struct {
	ID         string          `json:"id"`
	FieldKey   string          `json:"field_key"`
	FileName   string          `json:"file_name"`
	MimeType   string          `json:"mime_type"`
	FileSize   int64           `json:"file_size"`
	CreatedAt  *time.Time      `json:"created_at"`
	UploadedBy *PlatformFileUploader `json:"uploaded_by"`
	// Unavailable is true when the file's metadata could not be obtained
	// (Documenta failed, is disabled, or does not file it under this record).
	Unavailable bool `json:"unavailable"`
}

// PlatformFileUploader is the uploader as the Attachments tab shows it.
type PlatformFileUploader struct {
	ID          uuid.UUID    `json:"id"`
	FirstName   string       `json:"first_name"`
	LastName    string       `json:"last_name"`
	Username    string       `json:"username"`
	Roles       []PlatformNamedRef `json:"roles"`
	Departments []PlatformNamedRef `json:"departments"`
}

// PlatformNamedRef is an id with its bilingual name.
type PlatformNamedRef struct {
	ID     uuid.UUID `json:"id"`
	Name   string    `json:"name"`
	NameAr string    `json:"name_ar"`
}

// ToPlatformFileUploader maps a user loaded with Roles and Departments. Nil in,
// nil out.
func ToPlatformFileUploader(u *User) *PlatformFileUploader {
	if u == nil {
		return nil
	}
	out := &PlatformFileUploader{
		ID:          u.ID,
		FirstName:   u.FirstName,
		LastName:    u.LastName,
		Username:    u.Username,
		Roles:       make([]PlatformNamedRef, 0, len(u.Roles)),
		Departments: make([]PlatformNamedRef, 0, len(u.Departments)),
	}
	for _, r := range u.Roles {
		out.Roles = append(out.Roles, PlatformNamedRef{ID: r.ID, Name: r.Name, NameAr: r.NameAr})
	}
	for _, d := range u.Departments {
		out.Departments = append(out.Departments, PlatformNamedRef{ID: d.ID, Name: d.Name, NameAr: d.NameAr})
	}
	return out
}
