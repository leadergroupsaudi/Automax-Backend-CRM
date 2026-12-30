package database

import (
	"encoding/json"
	"fmt"
	"log"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// This file seeds the CRM's PRINT layouts: the page a report is poured into
// when somebody exports it, as distinct from the saved reports in
// seed_crm_reports.go, which say which rows and columns.
//
// Without one of these, the renderer builds a layout on the fly with a
// hard-coded blue header and the title "Report". That is a page nobody would
// put in front of a customer, and it is not the colour of this product. The
// two layouts below are the same page in portrait and landscape, carrying the
// deployment's own brand.
//
// Columns and the title are NOT fixed here: applyTemplateOverrides replaces
// both at generate time from whichever report is being exported, which is what
// lets eight reports share two layouts.

const crmReportLayoutSeedStepKey = "crm_report_layouts"

// The brand, matching crmBrandPrimaryColor and crmBrandLogoURL in seed_crm.go.
// Named separately rather than imported from the settings row because a layout
// is written once at seed time, and an administrator who later re-brands the
// deployment edits the layout in the designer rather than expecting rows in
// the database to repaint themselves.
const (
	crmLayoutBrandColour = "#C62E10"
	crmLayoutInkColour   = "#1F2937"
	crmLayoutMutedColour = "#6B7280"
	crmLayoutStripe      = "#F9FAFB"
	crmLayoutLogoURL     = "/foxcrm.png"
)

type crmLayoutSpec struct {
	name        string
	nameAr      string
	description string
	orientation string
	// contentWidth is the printable width in mm: the page less both margins.
	// A4 is 210mm wide and 297 tall, and the margins below are 12mm each side.
	contentWidth float64
	isDefault    bool
}

func crmLayoutSpecs() []crmLayoutSpec {
	return []crmLayoutSpec{
		{
			name:         "FoxCRM standard (portrait)",
			nameAr:       "تنسيق FoxCRM القياسي (طولي)",
			description:  "A4 portrait with the FoxCRM header, a dated title and page numbers. Suits reports of up to about six columns.",
			orientation:  "portrait",
			contentWidth: 186, // 210 - 12 - 12
			isDefault:    true,
		},
		{
			name:         "FoxCRM wide (landscape)",
			nameAr:       "تنسيق FoxCRM العريض (عرضي)",
			description:  "A4 landscape for the wider registers - pipeline and lead reports, where ten columns on a portrait page would be unreadable.",
			orientation:  "landscape",
			contentWidth: 273, // 297 - 12 - 12
			isDefault:    false,
		},
	}
}

// seedCRMReportLayoutsWhenEnabled writes the print layouts on a CRM
// deployment. Guarded by its own seed step, for the same reason the report
// library is: a layout somebody deleted should stay deleted.
func seedCRMReportLayoutsWhenEnabled(db *gorm.DB, crmEnabled, engineEnabled bool) {
	if !crmEnabled || !engineEnabled {
		return
	}

	var step models.PlatformSeedStep
	if err := db.Where("key = ?", crmReportLayoutSeedStepKey).First(&step).Error; err == nil {
		return // already applied
	} else if err != gorm.ErrRecordNotFound {
		log.Printf("Warning: CRM report layout seed: read seed step: %v", err)
		return
	}

	if err := db.Transaction(crmReportLayoutSeedTx); err != nil {
		log.Printf("Warning: CRM report layout seed failed and was rolled back: %v", err)
		return
	}
	log.Printf("CRM: %d report print layouts seeded", len(crmLayoutSpecs()))
}

func crmReportLayoutSeedTx(tx *gorm.DB) error {
	var owner models.User
	ownerID := uuid.Nil
	if err := tx.Where("is_super_admin = ?", true).Order("created_at asc").First(&owner).Error; err == nil {
		ownerID = owner.ID
	} else if err != gorm.ErrRecordNotFound {
		return fmt.Errorf("read layout owner: %w", err)
	}

	for _, spec := range crmLayoutSpecs() {
		configJSON, err := json.Marshal(crmLayoutConfig(spec))
		if err != nil {
			return fmt.Errorf("layout %q: encode: %w", spec.name, err)
		}
		layout := models.ReportTemplate{
			Name:        spec.name,
			NameAr:      spec.nameAr,
			Description: spec.description,
			Template:    string(configJSON),
			IsDefault:   spec.isDefault,
			IsPublic:    true,
			CreatedByID: ownerID,
		}
		if err := tx.Create(&layout).Error; err != nil {
			return fmt.Errorf("layout %q: %w", spec.name, err)
		}
	}

	return tx.Create(&models.PlatformSeedStep{Key: crmReportLayoutSeedStepKey}).Error
}

func crmLayoutConfig(spec crmLayoutSpec) models.TemplateConfig {
	return models.TemplateConfig{
		PageSettings: models.PageSettings{
			Size:         "A4",
			Orientation:  spec.orientation,
			MarginTop:    12,
			MarginRight:  12,
			MarginBottom: 12,
			MarginLeft:   12,
		},
		Header: &models.HeaderConfig{
			Enabled:        true,
			Height:         26,
			ShowOnAllPages: true,
			Elements: []models.TemplateElement{
				{
					// The id carries "logo" so applyTemplateOverrides can swap
					// in a per-export logo; it replaces the first image in the
					// header whatever it is called, but the name says why it
					// is here.
					ID:       "header_logo",
					Type:     "image",
					Visible:  true,
					Position: models.ElementPosition{X: 0, Y: 4, Anchor: "top-left"},
					Size:     models.ElementSize{Width: 32, Height: 14, Unit: "mm"},
					Content: models.ImageContent{
						Source:     crmLayoutLogoURL,
						SourceType: "url",
						Alt:        "FoxCRM",
						Fit:        "contain",
						Position:   "left",
					},
				},
				{
					// "title" in the id is what applyTemplateOverrides matches
					// on to write the report's own name here. Without it every
					// export would be headed with whatever this seed guessed.
					ID:       "header_title",
					Type:     "text",
					Visible:  true,
					Position: models.ElementPosition{X: 36, Y: 5, Anchor: "top-left"},
					Size:     models.ElementSize{Width: spec.contentWidth - 76, Height: 9, Unit: "mm"},
					Content: models.TextContent{
						Text: "Report",
						Font: models.FontConfig{
							Family: "Arial", Size: 15, Weight: "bold", Color: crmLayoutInkColour,
						},
						Alignment:  "left",
						VAlignment: "middle",
						WordWrap:   false,
						Truncate:   true,
						MaxLines:   1,
					},
				},
				{
					ID:       "header_subtitle",
					Type:     "text",
					Visible:  true,
					Position: models.ElementPosition{X: 36, Y: 14, Anchor: "top-left"},
					Size:     models.ElementSize{Width: spec.contentWidth - 76, Height: 6, Unit: "mm"},
					Content: models.TextContent{
						Text: "FoxCRM",
						Font: models.FontConfig{
							Family: "Arial", Size: 9, Weight: "normal", Color: crmLayoutMutedColour,
						},
						Alignment:  "left",
						VAlignment: "middle",
					},
				},
				{
					ID:       "header_date",
					Type:     "dynamic_field",
					Visible:  true,
					Position: models.ElementPosition{X: spec.contentWidth - 40, Y: 6, Anchor: "top-left"},
					Size:     models.ElementSize{Width: 40, Height: 6, Unit: "mm"},
					Content: models.DynamicFieldContent{
						Field:  "date",
						Prefix: "Generated ",
						Font: models.FontConfig{
							Family: "Arial", Size: 9, Weight: "normal", Color: crmLayoutMutedColour,
						},
						Alignment: "right",
					},
				},
				{
					// A rule in the brand colour under the header block, which
					// is the only decoration on the page.
					ID:       "header_rule",
					Type:     "line",
					Visible:  true,
					Position: models.ElementPosition{X: 0, Y: 23, Anchor: "top-left"},
					Size:     models.ElementSize{Width: spec.contentWidth, Height: 1, Unit: "mm"},
					Style: models.ElementStyle{
						BackgroundColor: crmLayoutBrandColour,
						BorderColor:     crmLayoutBrandColour,
						BorderWidth:     1,
						BorderStyle:     "solid",
						Opacity:         1,
					},
					Content: models.LineContent{
						StartX:      0,
						StartY:      0,
						EndX:        spec.contentWidth,
						EndY:        0,
						StrokeColor: crmLayoutBrandColour,
						StrokeWidth: 1,
						StrokeStyle: "solid",
					},
				},
			},
		},
		Footer: &models.FooterConfig{
			Enabled:          true,
			Height:           12,
			ShowPageNumber:   true,
			PageNumberFormat: "Page {page} of {total}",
			ShowOnAllPages:   true,
			Elements: []models.TemplateElement{
				{
					ID:       "footer_source",
					Type:     "text",
					Visible:  true,
					Position: models.ElementPosition{X: 0, Y: 3, Anchor: "top-left"},
					Size:     models.ElementSize{Width: spec.contentWidth / 2, Height: 5, Unit: "mm"},
					Content: models.TextContent{
						Text: "FoxCRM",
						Font: models.FontConfig{
							Family: "Arial", Size: 8, Weight: "normal", Color: crmLayoutMutedColour,
						},
						Alignment:  "left",
						VAlignment: "middle",
					},
				},
			},
		},
		Styles: &models.GlobalStyles{
			PrimaryColor: crmLayoutBrandColour,
			TextColor:    crmLayoutInkColour,
			DefaultFont: models.FontConfig{
				Family: "Arial", Size: 9, Weight: "normal", Color: crmLayoutInkColour, LineHeight: 1.4,
			},
		},
		Elements: []models.TemplateElement{
			{
				// Columns are deliberately EMPTY. applyTemplateOverrides fills
				// them from the report being exported, which is what lets one
				// layout serve every report rather than one layout per report.
				ID:       "main_table",
				Type:     "table",
				Visible:  true,
				Position: models.ElementPosition{X: 0, Y: 0, Relative: true, Anchor: "top-left"},
				Size:     models.ElementSize{Width: spec.contentWidth, Unit: "mm", AutoHeight: true},
				Content: models.TableContent{
					Columns:       []models.TableColumn{},
					ShowHeader:    true,
					AlternateRows: true,
					HeaderStyle: models.TableCellStyle{
						BackgroundColor: crmLayoutBrandColour,
						TextColor:       "#FFFFFF",
						Font:            models.FontConfig{Size: 9, Weight: "bold"},
						Padding:         4,
					},
					RowStyle: models.TableCellStyle{
						BackgroundColor: "#FFFFFF",
						TextColor:       crmLayoutInkColour,
						Font:            models.FontConfig{Size: 8},
						Padding:         3,
					},
					AltRowStyle: models.TableCellStyle{
						BackgroundColor: crmLayoutStripe,
						TextColor:       crmLayoutInkColour,
						Font:            models.FontConfig{Size: 8},
						Padding:         3,
					},
				},
			},
		},
	}
}
