package database

import (
	"fmt"
	"log"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const platformAssignmentCompletionFromTasksStepKey = "assignment_completion_from_tasks"

const platformCompletionRateKey = "completion_rate"

func platformAssignmentCompletionFromTasks(tx *gorm.DB) (bool, error) {
	var asg, task models.PlatformRecordType
	for key, dst := range map[string]*models.PlatformRecordType{platformAssignmentTypeKey: &asg, platformTaskTypeKey: &task} {
		if err := tx.Where("key = ?", key).Limit(1).Find(dst).Error; err != nil {
			return false, fmt.Errorf("find record type %q: %w", key, err)
		}
		if dst.ID == uuid.Nil {
			return false, fmt.Errorf("record type %q is not seeded", key)
		}
	}
	var own models.PlatformFieldDef
	if err := tx.Where("record_type_id = ? AND key = ?", asg.ID, platformCompletionRateKey).Limit(1).Find(&own).Error; err != nil {
		return false, fmt.Errorf("read %s.%s: %w", platformAssignmentTypeKey, platformCompletionRateKey, err)
	}
	if own.ID == uuid.Nil {
		var model models.PlatformFieldDef
		if err := tx.Where("record_type_id = ? AND key = ?", task.ID, platformCompletionRateKey).Limit(1).Find(&model).Error; err != nil {
			return false, fmt.Errorf("read %s.%s: %w", platformTaskTypeKey, platformCompletionRateKey, err)
		}
		own = models.PlatformFieldDef{
			RecordTypeID: asg.ID,
			Key:          platformCompletionRateKey,
			Label:        "Completion rate",
			LabelAr:      "نسبة الإنجاز",
			Kind:         models.PlatformKindPercent,
			Provenance:   models.PlatformProvenanceDerived,
			RequiredMode: models.PlatformRequiredNever,
		}
		if model.ID != uuid.Nil {
			own.Label, own.LabelAr, own.Kind, own.Config, own.SortOrder, own.ArUntranslated =
				model.Label, model.LabelAr, model.Kind, model.Config, model.SortOrder, model.ArUntranslated
		}
		if err := tx.Create(&own).Error; err != nil {
			return false, fmt.Errorf("create %s.%s: %w", platformAssignmentTypeKey, platformCompletionRateKey, err)
		}
		log.Printf("EO pilot: %s had no %q field; created it as the average of its tasks", platformAssignmentTypeKey, platformCompletionRateKey)
	}
	if err := tx.Model(&models.PlatformFieldDef{}).Where("id = ?", own.ID).Updates(map[string]any{
		"provenance":    models.PlatformProvenanceDerived,
		"required_mode": models.PlatformRequiredNever,
		"formula":       "children_" + platformTaskTypeKey + "_avg_" + platformCompletionRateKey,
		"recompute_on":  datatypes.JSON(`[{"scope":"child","type":"` + platformTaskTypeKey + `","field":"` + platformCompletionRateKey + `","aggregates":["avg"]}]`),
		"help_text":     "Calculated from the completion of its tasks.",
		"help_text_ar":  "محسوبة من نسبة إنجاز مهامه.",
	}).Error; err != nil {
		return false, fmt.Errorf("derive %s.%s from its tasks: %w", platformAssignmentTypeKey, platformCompletionRateKey, err)
	}

	res := tx.Exec(`UPDATE platform_records a
		SET "values" = jsonb_set(COALESCE(a."values", '{}'::jsonb), ARRAY[CAST(? AS text)], to_jsonb(t.rate))
		FROM (
			SELECT parent_record_id, AVG((("values" ->> CAST(? AS text)))::numeric) AS rate
			FROM platform_records
			WHERE record_type_id = ? AND deleted_at IS NULL
			  AND jsonb_typeof("values" -> CAST(? AS text)) = 'number'
			GROUP BY parent_record_id
		) t
		WHERE a.id = t.parent_record_id AND a.record_type_id = ? AND a.deleted_at IS NULL`,
		platformCompletionRateKey, platformCompletionRateKey, task.ID, platformCompletionRateKey, asg.ID)
	if res.Error != nil {
		return false, fmt.Errorf("recalculate the completion of existing assignments: %w", res.Error)
	}
	log.Printf("EO pilot: %s.%s is now the average of its tasks' completion (%d existing assignment(s) recalculated)", platformAssignmentTypeKey, platformCompletionRateKey, res.RowsAffected)
	return true, nil
}

const platformTaskCompletionFromStateStepKey = "task_completion_from_state"

var platformTaskCompletionByState = map[string]float64{"open": 0, "in_progress": 50, "closed": 100}

func platformTaskCompletionFromState(tx *gorm.DB) (bool, error) {
	var task models.PlatformRecordType
	if err := tx.Where("key = ?", platformTaskTypeKey).Limit(1).Find(&task).Error; err != nil {
		return false, fmt.Errorf("find record type %q: %w", platformTaskTypeKey, err)
	}
	if task.ID == uuid.Nil {
		return false, fmt.Errorf("record type %q is not seeded", platformTaskTypeKey)
	}
	var own models.PlatformFieldDef
	if err := tx.Where("record_type_id = ? AND key = ?", task.ID, platformCompletionRateKey).Limit(1).Find(&own).Error; err != nil {
		return false, fmt.Errorf("read %s.%s: %w", platformTaskTypeKey, platformCompletionRateKey, err)
	}
	if own.ID == uuid.Nil {
		return false, fmt.Errorf("%s has no %q field to set from its state", platformTaskTypeKey, platformCompletionRateKey)
	}
	if err := tx.Model(&models.PlatformFieldDef{}).Where("id = ?", own.ID).Updates(map[string]any{
		"provenance":    models.PlatformProvenanceAuto,
		"required_mode": models.PlatformRequiredNever,
		"help_text":     "Set from the task's progress: Open 0%, In progress 50%, Closed 100%.",
		"help_text_ar":  "تحدد من تقدم المهمة: مفتوحة 0%، قيد التنفيذ 50%، مغلقة 100%.",
	}).Error; err != nil {
		return false, fmt.Errorf("set %s.%s from the state: %w", platformTaskTypeKey, platformCompletionRateKey, err)
	}

	var total int64
	for code, rate := range platformTaskCompletionByState {
		res := tx.Exec(`UPDATE platform_records r
			SET "values" = jsonb_set(COALESCE(r."values", '{}'::jsonb), ARRAY[CAST(? AS text)], to_jsonb(CAST(? AS numeric)))
			FROM workflow_states s
			WHERE s.id = r.state_id AND s.code = ? AND r.record_type_id = ? AND r.deleted_at IS NULL`,
			platformCompletionRateKey, rate, code, task.ID)
		if res.Error != nil {
			return false, fmt.Errorf("set the completion of existing %s tasks: %w", code, res.Error)
		}
		total += res.RowsAffected
	}
	log.Printf("EO pilot: %s.%s now follows the task's state (%d existing task(s) updated)", platformTaskTypeKey, platformCompletionRateKey, total)
	return true, nil
}
