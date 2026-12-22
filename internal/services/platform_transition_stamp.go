package services

import (
	"fmt"
	"time"

	"github.com/automax/backend/internal/models"
)

var platformStampedFieldKinds = map[string][]string{
	"approved_by":   {models.PlatformKindUser},
	"approval_date": {models.PlatformKindDate},
	"verified_by":   {models.PlatformKindUser, models.PlatformKindUserDate},
	"verified_on":   {models.PlatformKindDate},
	"actioned_by":   {models.PlatformKindUser},
	"actioned_on":   {models.PlatformKindDate},
	"resolved_on":   {models.PlatformKindDate},
	"receipt_date":  {models.PlatformKindDate},
}

func platformIsStampedField(f models.PlatformFieldDef) bool {
	if f.RequiredMode != models.PlatformRequiredAtState {
		return false
	}
	kindOK := false
	for _, k := range platformStampedFieldKinds[f.Key] {
		if f.Kind == k {
			kindOK = true
		}
	}
	if !kindOK {
		return false
	}
	return f.Provenance == "" || f.Provenance == models.PlatformProvenanceUser
}

func platformStampedFieldErrors(fields []models.PlatformFieldDef, stored, submitted map[string]any) map[string]string {
	errs := map[string]string{}
	for _, f := range fields {
		if !platformIsStampedField(f) {
			continue
		}
		v, has := submitted[f.Key]
		if !has || platformValuesEqual(v, stored[f.Key]) || (platformIsEmpty(v) && platformIsEmpty(stored[f.Key])) {
			continue
		}
		name := f.Label
		if name == "" {
			name = f.Key
		}
		errs[f.Key] = fmt.Sprintf("%s is filled in automatically", name)
	}
	return errs
}

func platformStampTransitionValues(fields []models.PlatformFieldDef, transition *models.WorkflowTransition, values map[string]any, actor *models.User) map[string]any {
	declared := make(map[string]bool, len(transition.FieldChanges))
	for _, fc := range transition.FieldChanges {
		declared[fc.FieldName] = true
	}
	out := make(map[string]any, len(values))
	for k, v := range values {
		out[k] = v
	}
	today := time.Now().In(platformDateRuleLocation).Format("2006-01-02")
	for _, f := range fields {
		if !declared[f.Key] || !platformIsStampedField(f) {
			continue
		}
		switch f.Kind {
		case models.PlatformKindUser, models.PlatformKindUserDate:
			if actor != nil {
				out[f.Key] = actor.ID.String()
			}
		case models.PlatformKindDate:
			out[f.Key] = today
		}
	}
	return out
}
