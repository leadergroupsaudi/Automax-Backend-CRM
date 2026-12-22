package database

import (
	"fmt"
	"log"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const platformPlanInheritsDirectiveStepKey = "plan_inherits_directive_fields"

var platformPlanInheritedFromDirective = []string{"priority", "sensitivity", "owning_body_id", "due_date"}

func platformPlanInheritsDirectiveFields(tx *gorm.DB) (bool, error) {
	var plan, dir models.PlatformRecordType
	if err := tx.Where("key = ?", platformExecutionPlanTypeKey).Limit(1).Find(&plan).Error; err != nil {
		return false, fmt.Errorf("find record type %q: %w", platformExecutionPlanTypeKey, err)
	}
	if plan.ID == uuid.Nil {
		return false, fmt.Errorf("record type %q is not seeded", platformExecutionPlanTypeKey)
	}
	if plan.ParentTypeID == nil {
		return false, fmt.Errorf("record type %q has no parent type, so it inherits no fields to derive", platformExecutionPlanTypeKey)
	}
	if err := tx.Where("key = ?", platformDirectiveTypeKey).Limit(1).Find(&dir).Error; err != nil {
		return false, fmt.Errorf("find record type %q: %w", platformDirectiveTypeKey, err)
	}
	if dir.ID == uuid.Nil {
		return false, fmt.Errorf("record type %q is not seeded", platformDirectiveTypeKey)
	}

	for _, key := range platformPlanInheritedFromDirective {
		var own models.PlatformFieldDef
		if err := tx.Where("record_type_id = ? AND key = ?", plan.ID, key).Limit(1).Find(&own).Error; err != nil {
			return false, fmt.Errorf("read %s.%s: %w", platformExecutionPlanTypeKey, key, err)
		}
		if own.ID != uuid.Nil {
			log.Printf("EO pilot: %s already defines its own %q (provenance %q); left as it is", platformExecutionPlanTypeKey, key, own.Provenance)
			continue
		}
		base, err := platformPlanSourceDef(tx, key, *plan.ParentTypeID)
		if err != nil {
			return false, err
		}
		if base.ID == uuid.Nil {
			log.Printf("EO pilot: the parent of %s defines no %q (removed); %s.%s is not derived", platformExecutionPlanTypeKey, key, platformExecutionPlanTypeKey, key)
			continue
		}
		def := models.PlatformFieldDef{
			RecordTypeID:   plan.ID,
			Key:            key,
			Label:          base.Label,
			LabelAr:        base.LabelAr,
			Kind:           base.Kind,
			Config:         base.Config,
			Provenance:     models.PlatformProvenanceDerived,
			RequiredMode:   models.PlatformRequiredNever,
			Formula:        "ancestor_" + platformDirectiveTypeKey + "_" + key,
			RecomputeOn:    datatypes.JSON(`[{"scope":"ancestor","type":"` + platformDirectiveTypeKey + `","field":"` + key + `"}]`),
			SortOrder:      base.SortOrder,
			HelpText:       "Taken from the parent directive.",
			HelpTextAr:     "مأخوذ من التوجيه الأصل.",
			ArUntranslated: base.ArUntranslated,
		}
		if err := tx.Create(&def).Error; err != nil {
			return false, fmt.Errorf("create the derived %q on %s: %w", key, platformExecutionPlanTypeKey, err)
		}
	}

	res := tx.Exec(`UPDATE platform_records p
		SET priority = d.priority,
		    sensitivity = d.sensitivity,
		    owning_body_id = d.owning_body_id,
		    due_date = d.due_date
		FROM platform_records d
		WHERE p.parent_record_id = d.id
		  AND p.record_type_id = ?
		  AND d.record_type_id = ?
		  AND p.deleted_at IS NULL`, plan.ID, dir.ID)
	if res.Error != nil {
		return false, fmt.Errorf("copy directive details onto existing execution plans: %w", res.Error)
	}
	log.Printf("EO pilot: %s now takes priority, classification, owning body and due date from its directive (%d existing plan(s) updated)", platformExecutionPlanTypeKey, res.RowsAffected)
	return true, nil
}

const platformPlanInheritsSubjectSourceStepKey = "plan_inherits_directive_subject_and_source"

var platformPlanEditableSubjects = []string{"subject_ar", "subject_en"}

func platformPlanDerivedFrom(planID uuid.UUID, src models.PlatformFieldDef, key string) models.PlatformFieldDef {
	return models.PlatformFieldDef{
		RecordTypeID:   planID,
		Key:            key,
		Label:          src.Label,
		LabelAr:        src.LabelAr,
		Kind:           src.Kind,
		Config:         src.Config,
		Provenance:     models.PlatformProvenanceDerived,
		RequiredMode:   models.PlatformRequiredNever,
		Formula:        "ancestor_" + platformDirectiveTypeKey + "_" + key,
		RecomputeOn:    datatypes.JSON(`[{"scope":"ancestor","type":"` + platformDirectiveTypeKey + `","field":"` + key + `"}]`),
		SortOrder:      src.SortOrder,
		HelpText:       "Taken from the parent directive.",
		HelpTextAr:     "مأخوذ من التوجيه الأصل.",
		ArUntranslated: src.ArUntranslated,
	}
}

func platformPlanInheritsDirectiveSubjectAndSource(tx *gorm.DB) (bool, error) {
	var plan, dir models.PlatformRecordType
	if err := tx.Where("key = ?", platformExecutionPlanTypeKey).Limit(1).Find(&plan).Error; err != nil {
		return false, fmt.Errorf("find record type %q: %w", platformExecutionPlanTypeKey, err)
	}
	if plan.ID == uuid.Nil || plan.ParentTypeID == nil {
		return false, fmt.Errorf("record type %q is not seeded with a parent type", platformExecutionPlanTypeKey)
	}
	if err := tx.Where("key = ?", platformDirectiveTypeKey).Limit(1).Find(&dir).Error; err != nil {
		return false, fmt.Errorf("find record type %q: %w", platformDirectiveTypeKey, err)
	}
	if dir.ID == uuid.Nil {
		return false, fmt.Errorf("record type %q is not seeded", platformDirectiveTypeKey)
	}

	type source struct {
		key    string
		typeID uuid.UUID
		order  *int
	}
	zero := 0
	sources := []source{{key: platformDirectiveSourceFormula, typeID: dir.ID, order: &zero}}

	for _, s := range sources {
		var own models.PlatformFieldDef
		if err := tx.Where("record_type_id = ? AND key = ?", plan.ID, s.key).Limit(1).Find(&own).Error; err != nil {
			return false, fmt.Errorf("read %s.%s: %w", platformExecutionPlanTypeKey, s.key, err)
		}
		if own.ID != uuid.Nil {
			log.Printf("EO pilot: %s already defines its own %q (provenance %q); left as it is", platformExecutionPlanTypeKey, s.key, own.Provenance)
			continue
		}
		src, err := platformPlanSourceDef(tx, s.key, s.typeID)
		if err != nil {
			return false, err
		}
		if src.ID == uuid.Nil {
			log.Printf("EO pilot: no %q definition to derive %s.%s from; left as it is", s.key, platformExecutionPlanTypeKey, s.key)
			continue
		}
		def := platformPlanDerivedFrom(plan.ID, src, s.key)
		if s.order != nil {
			def.SortOrder = *s.order
		}
		if err := tx.Create(&def).Error; err != nil {
			return false, fmt.Errorf("create the derived %q on %s: %w", s.key, platformExecutionPlanTypeKey, err)
		}
	}

	res := tx.Exec(`UPDATE platform_records p
		SET "values" = CASE WHEN d."values" -> CAST(? AS text) IS NOT NULL
		                    THEN jsonb_set(COALESCE(p."values", '{}'::jsonb), ARRAY[CAST(? AS text)], d."values" -> CAST(? AS text))
		                    ELSE p."values" END
		FROM platform_records d
		WHERE p.parent_record_id = d.id
		  AND p.record_type_id = ?
		  AND d.record_type_id = ?
		  AND p.deleted_at IS NULL`,
		platformDirectiveSourceFormula, platformDirectiveSourceFormula, platformDirectiveSourceFormula, plan.ID, dir.ID)
	if res.Error != nil {
		return false, fmt.Errorf("copy directive subjects and source onto existing execution plans: %w", res.Error)
	}
	log.Printf("EO pilot: %s now takes its directive source from its directive (%d existing plan(s) updated)", platformExecutionPlanTypeKey, res.RowsAffected)
	return true, nil
}

func platformPlanSourceDef(tx *gorm.DB, key string, typeIDs ...uuid.UUID) (models.PlatformFieldDef, error) {
	for _, id := range typeIDs {
		var def models.PlatformFieldDef
		if err := tx.Where("record_type_id = ? AND key = ?", id, key).Limit(1).Find(&def).Error; err != nil {
			return models.PlatformFieldDef{}, fmt.Errorf("read the %q definition to copy: %w", key, err)
		}
		if def.ID != uuid.Nil {
			return def, nil
		}
	}
	return models.PlatformFieldDef{}, nil
}

const platformPlanSubjectsEditableStepKey = "plan_subjects_editable"

func platformPlanSubjectsEditable(tx *gorm.DB) (bool, error) {
	var plan models.PlatformRecordType
	if err := tx.Where("key = ?", platformExecutionPlanTypeKey).Limit(1).Find(&plan).Error; err != nil {
		return false, fmt.Errorf("find record type %q: %w", platformExecutionPlanTypeKey, err)
	}
	if plan.ID == uuid.Nil {
		return false, fmt.Errorf("record type %q is not seeded", platformExecutionPlanTypeKey)
	}
	res := tx.Where("record_type_id = ? AND key IN ? AND provenance = ? AND formula LIKE ?",
		plan.ID, platformPlanEditableSubjects, models.PlatformProvenanceDerived, "ancestor_%").
		Delete(&models.PlatformFieldDef{})
	if res.Error != nil {
		return false, fmt.Errorf("make the %s subjects editable: %w", platformExecutionPlanTypeKey, res.Error)
	}
	if res.RowsAffected > 0 {
		log.Printf("EO pilot: %s subjects are editable again (%d derived definition(s) removed)", platformExecutionPlanTypeKey, res.RowsAffected)
	}
	return true, nil
}

const platformAssignmentInheritsDirectiveStepKey = "assignment_inherits_directive_fields"

var platformAssignmentInheritedFromBase = []string{"priority", "sensitivity", "owning_body_id", "due_date"}

func platformAssignmentInheritsDirectiveFields(tx *gorm.DB) (bool, error) {
	var asg, plan, dir models.PlatformRecordType
	for key, dst := range map[string]*models.PlatformRecordType{platformAssignmentTypeKey: &asg, platformExecutionPlanTypeKey: &plan, platformDirectiveTypeKey: &dir} {
		if err := tx.Where("key = ?", key).Limit(1).Find(dst).Error; err != nil {
			return false, fmt.Errorf("find record type %q: %w", key, err)
		}
		if dst.ID == uuid.Nil {
			return false, fmt.Errorf("record type %q is not seeded", key)
		}
	}
	if asg.ParentTypeID == nil {
		return false, fmt.Errorf("record type %q has no parent type, so it inherits no fields to derive", platformAssignmentTypeKey)
	}

	type source struct {
		key    string
		typeID uuid.UUID
		order  *int
	}
	zero := 0
	var sources []source
	for _, k := range platformAssignmentInheritedFromBase {
		sources = append(sources, source{key: k, typeID: *asg.ParentTypeID})
	}
	sources = append(sources, source{key: platformDirectiveSourceFormula, typeID: dir.ID, order: &zero})

	for _, s := range sources {
		var own models.PlatformFieldDef
		if err := tx.Where("record_type_id = ? AND key = ?", asg.ID, s.key).Limit(1).Find(&own).Error; err != nil {
			return false, fmt.Errorf("read %s.%s: %w", platformAssignmentTypeKey, s.key, err)
		}
		if own.ID != uuid.Nil {
			log.Printf("EO pilot: %s already defines its own %q (provenance %q); left as it is", platformAssignmentTypeKey, s.key, own.Provenance)
			continue
		}
		src, err := platformPlanSourceDef(tx, s.key, s.typeID)
		if err != nil {
			return false, err
		}
		if src.ID == uuid.Nil {
			log.Printf("EO pilot: no %q definition to derive %s.%s from (removed); not derived", s.key, platformAssignmentTypeKey, s.key)
			continue
		}
		def := platformPlanDerivedFrom(asg.ID, src, s.key)
		if s.order != nil {
			def.SortOrder = *s.order
		}
		if err := tx.Create(&def).Error; err != nil {
			return false, fmt.Errorf("create the derived %q on %s: %w", s.key, platformAssignmentTypeKey, err)
		}
	}

	res := tx.Exec(`UPDATE platform_records p
		SET priority = d.priority,
		    sensitivity = d.sensitivity,
		    owning_body_id = d.owning_body_id,
		    due_date = d.due_date,
		    "values" = CASE WHEN d."values" -> CAST(? AS text) IS NOT NULL
		                    THEN jsonb_set(COALESCE(p."values", '{}'::jsonb), ARRAY[CAST(? AS text)], d."values" -> CAST(? AS text))
		                    ELSE p."values" END
		FROM platform_records d
		WHERE p.record_type_id = ?
		  AND d.record_type_id = ?
		  AND p.deleted_at IS NULL
		  AND d.id = COALESCE(
		        (SELECT m.parent_record_id FROM platform_records m WHERE m.id = p.parent_record_id AND m.record_type_id = ?),
		        p.parent_record_id)`,
		platformDirectiveSourceFormula, platformDirectiveSourceFormula, platformDirectiveSourceFormula, asg.ID, dir.ID, plan.ID)
	if res.Error != nil {
		return false, fmt.Errorf("copy directive details onto existing assignments: %w", res.Error)
	}
	log.Printf("EO pilot: %s now takes priority, classification, owning body, due date and directive source from its directive (%d existing assignment(s) updated)", platformAssignmentTypeKey, res.RowsAffected)
	return true, nil
}
