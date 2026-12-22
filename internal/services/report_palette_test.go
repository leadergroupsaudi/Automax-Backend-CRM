package services

import (
	"context"
	"errors"
	"testing"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
)

type paletteSettingsRepo struct {
	repository.SettingsRepository
	settings *models.Settings
	err      error
}

func (f *paletteSettingsRepo) Get(context.Context) (*models.Settings, error) {
	return f.settings, f.err
}

// A deployment sets one brand colour; the export's header, band and stripe all
// come from it. Nobody configures a table stripe.
func TestTheExportPaletteComesFromTheBrandColour(t *testing.T) {
	s := &reportService{settingsRepo: &paletteSettingsRepo{
		settings: &models.Settings{PrimaryColor: "#E2571F"},
	}}
	got := s.reportPaletteFor(context.Background())

	if got.Primary.Hex() != "E2571F" {
		t.Errorf("header fill is %s, want the brand colour", got.Primary.Hex())
	}
	// The tints are lighter than the brand colour, and the row stripe lighter
	// than the header band, or the table reads as one solid block.
	if !(got.RowTint.R > got.HeaderTint.R && got.HeaderTint.R > got.Primary.R) {
		t.Errorf("tints are not progressively lighter: primary %s, header %s, row %s",
			got.Primary.Hex(), got.HeaderTint.Hex(), got.RowTint.Hex())
	}
}

// Header text has to be readable on whatever colour a deployment picked. White
// on pale yellow is not a header, it is a blank cell.
func TestHeaderTextIsReadableOnTheBrandColour(t *testing.T) {
	for _, c := range []struct {
		brand, want string
	}{
		{"#1D4ED8", "FFFFFF"}, // deep blue
		{"#111827", "FFFFFF"}, // near black
		{"#FDE047", "222222"}, // pale yellow
		{"#FFFFFF", "222222"}, // white
	} {
		s := &reportService{settingsRepo: &paletteSettingsRepo{
			settings: &models.Settings{PrimaryColor: c.brand},
		}}
		if got := s.reportPaletteFor(context.Background()).HeaderText.Hex(); got != c.want {
			t.Errorf("header text on %s is %s, want %s", c.brand, got, c.want)
		}
	}
}

// An export is not worth refusing over a colour. Anything unreadable falls
// back to the blue the writers used before the palette existed, so a
// deployment that has configured nothing gets exactly what it had.
func TestAnUnusableBrandColourFallsBackRatherThanFailing(t *testing.T) {
	for _, repo := range []*paletteSettingsRepo{
		{settings: &models.Settings{PrimaryColor: ""}},
		{settings: &models.Settings{PrimaryColor: "cornflower"}},
		{settings: &models.Settings{PrimaryColor: "#12345"}},
		{settings: nil},
		{err: errors.New("database is down")},
	} {
		s := &reportService{settingsRepo: repo}
		if got := s.reportPaletteFor(context.Background()).Primary; got != defaultReportPrimary {
			t.Errorf("fell back to %s, want the default %s", got.Hex(), defaultReportPrimary.Hex())
		}
	}

	// And with no settings repository wired at all.
	s := &reportService{}
	if got := s.reportPaletteFor(context.Background()).Primary; got != defaultReportPrimary {
		t.Errorf("with no settings source the palette is %s, want the default", got.Hex())
	}
}

// Three-digit hex is a colour a person may well have typed.
func TestShorthandHexIsAColour(t *testing.T) {
	got, ok := parseReportColor("#f0a")
	if !ok || got.Hex() != "FF00AA" {
		t.Errorf("#f0a parsed as %v (ok=%v), want FF00AA", got.Hex(), ok)
	}
}
