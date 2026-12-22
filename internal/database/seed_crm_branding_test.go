package database

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/automax/backend/internal/models"
)

// crmBrandingTestDB gives the branding seed the one table it touches, in a
// throwaway schema. It reuses platformSeedTestDB's handle and so skips unless
// AUTOMAX_TEST_DB_DSN is set.
func crmBrandingTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := platformSeedTestDB(t)
	if err := db.AutoMigrate(&models.Settings{}); err != nil {
		t.Fatalf("create settings table: %v", err)
	}
	return db
}

func loadSettings(t *testing.T, db *gorm.DB) models.Settings {
	t.Helper()
	var s models.Settings
	if err := db.First(&s).Error; err != nil {
		t.Fatalf("read settings: %v", err)
	}
	return s
}

// An empty database gets the row, rather than waiting for the first request to
// create an Automax-branded one that the first person to log in would see.
func TestBrandingSeedCreatesTheRowWhenThereIsNone(t *testing.T) {
	db := crmBrandingTestDB(t)

	if err := db.Transaction(crmBrandDefaultSettingsTx); err != nil {
		t.Fatalf("brand: %v", err)
	}

	got := loadSettings(t, db)
	if got.AppName != crmBrandAppName {
		t.Errorf("app name = %q, want %q", got.AppName, crmBrandAppName)
	}
	if got.LogoURL != crmBrandLogoURL || got.LogoSmallURL != crmBrandLogoSmallURL {
		t.Errorf("logos = %q / %q, want %q / %q", got.LogoURL, got.LogoSmallURL, crmBrandLogoURL, crmBrandLogoSmallURL)
	}
	if got.PrimaryColor != crmBrandPrimaryColor {
		t.Errorf("primary colour = %q, want %q — the frontend writes this straight into --primary", got.PrimaryColor, crmBrandPrimaryColor)
	}
	if got.DefaultLanguage == "" || got.DateFormat == "" {
		t.Errorf("the created row lost its non-branding defaults: language %q, date format %q", got.DefaultLanguage, got.DateFormat)
	}
}

// A database seeded before this existed carries the shipped Automax row; the
// seed replaces it, so an existing CRM install re-brands on its next boot.
func TestBrandingSeedReplacesTheShippedAutomaxRow(t *testing.T) {
	db := crmBrandingTestDB(t)
	shipped := models.Settings{
		ID:           uuid.New(),
		AppName:      "Automax",
		LogoURL:      "/epm-logo.png",
		LogoSmallURL: "/epm-logo.png",
		PrimaryColor: "#2563eb",
	}
	if err := db.Create(&shipped).Error; err != nil {
		t.Fatalf("seed the shipped row: %v", err)
	}

	if err := db.Transaction(crmBrandDefaultSettingsTx); err != nil {
		t.Fatalf("brand: %v", err)
	}

	got := loadSettings(t, db)
	if got.ID != shipped.ID {
		t.Fatalf("the seed created a second row instead of branding the one that was there")
	}
	if got.AppName != crmBrandAppName || got.PrimaryColor != crmBrandPrimaryColor {
		t.Errorf("row not re-branded: app name %q, primary colour %q", got.AppName, got.PrimaryColor)
	}
}

// Branding an administrator chose is theirs. Once the row differs from the
// shipped defaults the seed never writes to it again — including on the next
// boot, which is when this would otherwise undo their work.
func TestBrandingSeedLeavesCustomisedBrandingAlone(t *testing.T) {
	db := crmBrandingTestDB(t)
	theirs := models.Settings{
		ID:           uuid.New(),
		AppName:      "Northwind Sales",
		LogoURL:      "/uploads/northwind.png",
		PrimaryColor: "#004466",
	}
	if err := db.Create(&theirs).Error; err != nil {
		t.Fatalf("seed their row: %v", err)
	}

	for i := 0; i < 2; i++ {
		if err := db.Transaction(crmBrandDefaultSettingsTx); err != nil {
			t.Fatalf("brand (boot %d): %v", i+1, err)
		}
	}

	got := loadSettings(t, db)
	if got.AppName != "Northwind Sales" || got.LogoURL != "/uploads/northwind.png" || got.PrimaryColor != "#004466" {
		t.Errorf("the seed overwrote an administrator's branding: %q / %q / %q", got.AppName, got.LogoURL, got.PrimaryColor)
	}
}

// Running twice on a fresh database must not leave two rows: settingsRepository
// reads the first row it finds, so a duplicate is branding that silently wins
// or loses by insertion order.
func TestBrandingSeedIsIdempotent(t *testing.T) {
	db := crmBrandingTestDB(t)

	for i := 0; i < 3; i++ {
		if err := db.Transaction(crmBrandDefaultSettingsTx); err != nil {
			t.Fatalf("brand (boot %d): %v", i+1, err)
		}
	}

	var count int64
	if err := db.Model(&models.Settings{}).Count(&count).Error; err != nil {
		t.Fatalf("count settings: %v", err)
	}
	if count != 1 {
		t.Errorf("settings rows = %d, want 1", count)
	}
}
