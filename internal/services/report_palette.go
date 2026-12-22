package services

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
)

// An exported report is the most-forwarded thing this system produces: it
// leaves the application and lands in an inbox, where the only thing saying
// who made it is how it looks. Every colour in the Excel and PDF writers was a
// literal, so every export came out in a blue nobody chose and no deployment's
// branding could reach it.
//
// The colours are the ones the application is already themed with - the
// settings a deployment edits once, in Appearance - so a report matches the
// screen it was built on without anyone configuring a second palette.

// reportPalette is the few colours an export needs. The tints are derived
// rather than stored: a deployment picks a brand colour, not a table stripe.
type reportPalette struct {
	// Primary is the brand colour: header fills and accent text.
	Primary reportColor
	// HeaderText reads against Primary - black or white, whichever has the
	// contrast. A brand colour may be pale, and white on pale yellow is
	// unreadable.
	HeaderText reportColor
	// HeaderTint is Primary lightened for the PDF's header band, which is a
	// quiet band rather than a solid block.
	HeaderTint reportColor
	// RowTint is Primary barely lightened, for alternating table rows.
	RowTint reportColor
}

type reportColor struct{ R, G, B int }

// Hex renders the colour the way excelize wants it: six digits, no hash.
func (c reportColor) Hex() string {
	return fmt.Sprintf("%02X%02X%02X", c.R, c.G, c.B)
}

// defaultReportPrimary is the blue every export used before the palette
// existed. It is the fallback, so a deployment that has set no brand colour
// gets exactly what it got before rather than something new.
var defaultReportPrimary = reportColor{R: 0x3B, G: 0x82, B: 0xF6}

// parseReportColor reads "#RRGGBB" or "RRGGBB". Anything else is not a colour,
// and an export is not the place to find that out, so the caller falls back.
func parseReportColor(s string) (reportColor, bool) {
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "#"))
	if len(s) == 3 {
		// #abc is #aabbcc.
		s = string([]byte{s[0], s[0], s[1], s[1], s[2], s[2]})
	}
	if len(s) != 6 {
		return reportColor{}, false
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return reportColor{}, false
	}
	return reportColor{R: int(v >> 16 & 0xFF), G: int(v >> 8 & 0xFF), B: int(v & 0xFF)}, true
}

// mix moves a colour toward white by amount (0 = unchanged, 1 = white).
func (c reportColor) mix(amount float64) reportColor {
	toward := func(v int) int {
		return v + int(float64(255-v)*amount)
	}
	return reportColor{R: toward(c.R), G: toward(c.G), B: toward(c.B)}
}

// readableOn returns black or white, whichever is readable on c. The weights
// are the sRGB luminance ones: the eye reads green as much brighter than blue,
// so a plain average picks white on colours it should not.
func (c reportColor) readableOn() reportColor {
	luminance := (0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B)) / 255
	if luminance > 0.6 {
		return reportColor{R: 0x22, G: 0x22, B: 0x22}
	}
	return reportColor{R: 0xFF, G: 0xFF, B: 0xFF}
}

func paletteFrom(primary reportColor) reportPalette {
	return reportPalette{
		Primary:    primary,
		HeaderText: primary.readableOn(),
		HeaderTint: primary.mix(0.88),
		RowTint:    primary.mix(0.94),
	}
}

// reportPaletteFor reads the deployment's brand colour. It never fails: an
// export is not worth refusing over a colour, so anything unreadable falls
// back to the blue the writers used before this existed.
func (s *reportService) reportPaletteFor(ctx context.Context) reportPalette {
	if s.settingsRepo == nil {
		return paletteFrom(defaultReportPrimary)
	}
	settings, err := s.settingsRepo.Get(ctx)
	if err != nil || settings == nil {
		return paletteFrom(defaultReportPrimary)
	}
	primary, ok := parseReportColor(settings.PrimaryColor)
	if !ok {
		if strings.TrimSpace(settings.PrimaryColor) != "" {
			log.Printf("report export: brand colour %q is not a hex colour, using the default",
				settings.PrimaryColor)
		}
		return paletteFrom(defaultReportPrimary)
	}
	return paletteFrom(primary)
}
