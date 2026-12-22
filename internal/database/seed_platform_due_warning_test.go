package database

import (
	"strings"
	"testing"

	"github.com/automax/backend/internal/models"
)

// The DIR/DRF rework rewrites the capabilities of decisions and assignments, so the due date
// warning and the escalation are turned on after it, and must still be on at the end.
func TestDueAlertsStayOnAfterTheDirDrfRework(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	seedPlatformDirDrfWhenEnabled(db, true)

	caps := func(typeKey string) string {
		t.Helper()
		var ty models.PlatformRecordType
		if err := db.Where("key = ?", typeKey).First(&ty).Error; err != nil {
			t.Fatalf("read %s: %v", typeKey, err)
		}
		return string(ty.Capabilities)
	}

	for _, typeKey := range platformDueAlertTypeKeys {
		got := caps(typeKey)
		for _, key := range []string{platformDueWarningCapabilityKey, platformDueEscalationCapabilityKey} {
			if !strings.Contains(got, `"`+key+`"`) {
				t.Errorf("%s capabilities %s are missing %s", typeKey, got, key)
			}
		}
	}
	if got := caps(platformAssignmentTypeKey); !strings.Contains(got, `"plan_gate"`) {
		t.Errorf("assignment capabilities %s lost the rework's plan_gate", got)
	}
	for _, key := range []string{platformDueWarningCapabilityKey, platformDueEscalationCapabilityKey} {
		if got := caps(platformTaskTypeKey); strings.Contains(got, `"`+key+`"`) {
			t.Errorf("task capabilities %s have %s, but a task has no due date", got, key)
		}
	}

	// adding it again changes nothing
	before := caps(platformAssignmentTypeKey)
	if _, added, err := platformAddCapability(db, platformAssignmentTypeKey, platformDueWarningCapabilityKey, platformDueWarningConfig); err != nil || added {
		t.Errorf("added %v, err %v, want it left alone", added, err)
	}
	if after := caps(platformAssignmentTypeKey); after != before {
		t.Errorf("capabilities changed from %s to %s", before, after)
	}
}
