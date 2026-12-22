package models

import "time"

// PlatformSeedStep records that one step of the Platform pilot seed has been applied. The
// row is written in the same transaction as the step's work, so "applied" is a
// durable fact, never an inference from database content. See
// internal/database/seed_platform_pilot.go (platformPilotStep).
type PlatformSeedStep struct {
	Key       string    `gorm:"size:100;primaryKey" json:"key"`
	AppliedAt time.Time `gorm:"not null;default:now()" json:"applied_at"`
}

func (PlatformSeedStep) TableName() string { return "platform_seed_steps" }
