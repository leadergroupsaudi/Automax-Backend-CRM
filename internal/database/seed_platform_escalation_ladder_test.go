package database

import (
	"strings"
	"testing"

	"github.com/automax/backend/internal/models"
)

func TestEscalationLadderHasNamesForEveryCode(t *testing.T) {
	for _, code := range models.PlatformLadderDepartmentCodes {
		names, ok := platformLadderNames[code]
		if !ok || names[0] == "" || names[1] == "" {
			t.Errorf("ladder code %q has no English or Arabic name: %v", code, names)
		}
	}
}

func TestEscalationLadderRefusesACodeWithoutNames(t *testing.T) {
	old := models.PlatformLadderDepartmentCodes
	models.PlatformLadderDepartmentCodes = []string{"exec_office", "no_such_unit"}
	t.Cleanup(func() { models.PlatformLadderDepartmentCodes = old })

	// the top code is checked first, before anything is read from the database
	if _, err := platformEscalationLadder(nil); err == nil || !strings.Contains(err.Error(), "no_such_unit") {
		t.Errorf("want an error naming the missing code, got %v", err)
	}
}
