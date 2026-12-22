package database

import (
	"encoding/json"
	"fmt"
	"log"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// Both step keys are PERMANENT identifiers; see the comment on platformPilotSteps.
// Never rename or reuse them.
const (
	platformPlanApprovalAtStateStepKey      = "plan_approval_required_at_approved"
	platformEnableDirectivePlanRouteStepKey = "enable_directive_plan_route"
)

// platformDirectivePlanRouteConfig is plan_route's config on the Directive. It is
// shared by the registry entry (fresh databases) and the one-shot step
// (existing ones), so the two cannot write different configurations.
const platformDirectivePlanRouteConfig = `{"plan_type_key":"` + platformExecutionPlanTypeKey + `",` +
	`"approved_states":["approved"],` +
	`"plan_required_key":"plan_required",` +
	`"plan_transitions":["require_plan"],` +
	`"direct_transitions":["assign_directly"],` +
	`"approve_transitions":["plan_approved"]}`

// The plan's approval record and the step that makes it.
const (
	platformPlanApprovedStateCode     = "approved"
	platformPlanApproveTransitionCode = "approve"
)

var platformPlanApprovalFieldKeys = []string{"approved_by", "approval_date"}

// platformPlanApprovalAtState fixes an Execution Plan that could not be drafted.
//
// THE DEFECT. `approved_by` and `approval_date` were seeded required ALWAYS,
// so a plan in `drafting` — not yet approved by anyone — could not be saved
// without inventing who approved it and when. The record of approval belongs
// to the approval (EO-DIR 2.2; the `approve` transition's own why says
// "`approved_by` and `approval_date` are the record of it").
//
// THE RULING. Both are required AT the `approved` state: not asked while the
// plan is drafted, demanded by the `approve` transition (which validates
// against the state it enters), and kept required while the plan stays
// approved. The `approve` transition DECLARES both as field changes, because
// a transition may write only the keys it declares; IsRequired is false on
// both, as on the closure artefacts, so the state requirement is the one rule.
//
// ONE-SHOT. A field that is no longer `always` was changed by an
// administrator and is left alone. Existing plans are not rewritten: one in
// `approved` already carries both values, since they were required from the
// start.
func platformPlanApprovalAtState(tx *gorm.DB) (bool, error) {
	var ty models.PlatformRecordType
	if err := tx.Where("key = ?", platformExecutionPlanTypeKey).Limit(1).Find(&ty).Error; err != nil {
		return false, fmt.Errorf("find record type %q: %w", platformExecutionPlanTypeKey, err)
	}
	if ty.ID == uuid.Nil {
		return false, fmt.Errorf("record type %q is not seeded", platformExecutionPlanTypeKey)
	}

	code := platformWorkflowCode(platformExecutionPlanTypeKey)
	var wf models.Workflow
	if err := tx.Where("code = ?", code).Limit(1).Find(&wf).Error; err != nil {
		return false, fmt.Errorf("find workflow %q: %w", code, err)
	}
	if wf.ID == uuid.Nil {
		return false, fmt.Errorf("workflow %q is not seeded", code)
	}
	var states []models.WorkflowState
	if err := tx.Where("workflow_id = ? AND code = ?", wf.ID, platformPlanApprovedStateCode).Find(&states).Error; err != nil {
		return false, fmt.Errorf("read state %q of workflow %q: %w", platformPlanApprovedStateCode, code, err)
	}
	if len(states) != 1 {
		return false, fmt.Errorf("workflow %q has %d states coded %q, want exactly 1", code, len(states), platformPlanApprovedStateCode)
	}
	if states[0].StateType == platformStateTerminal {
		return false, fmt.Errorf("state %q of workflow %q is terminal; a field required there would make approved plans uneditable", platformPlanApprovedStateCode, code)
	}
	var transition models.WorkflowTransition
	if err := tx.Where("workflow_id = ? AND code = ? AND to_state_id = ?", wf.ID, platformPlanApproveTransitionCode, states[0].ID).
		Limit(1).Find(&transition).Error; err != nil {
		return false, fmt.Errorf("read transition %q of workflow %q: %w", platformPlanApproveTransitionCode, code, err)
	}
	if transition.ID == uuid.Nil {
		return false, fmt.Errorf("workflow %q has no transition %q into %q, so the approval record could never be supplied", code, platformPlanApproveTransitionCode, platformPlanApprovedStateCode)
	}
	ids, err := json.Marshal([]uuid.UUID{states[0].ID})
	if err != nil {
		return false, fmt.Errorf("encode state %q: %w", platformPlanApprovedStateCode, err)
	}

	for i, key := range platformPlanApprovalFieldKeys {
		var def models.PlatformFieldDef
		if err := tx.Where("record_type_id = ? AND key = ?", ty.ID, key).Limit(1).Find(&def).Error; err != nil {
			return false, fmt.Errorf("read field %s.%s: %w", platformExecutionPlanTypeKey, key, err)
		}
		if def.ID == uuid.Nil {
			return false, fmt.Errorf("%s has no field %q", platformExecutionPlanTypeKey, key)
		}

		if def.RequiredMode == models.PlatformRequiredAlways {
			if err := tx.Model(&models.PlatformFieldDef{}).Where("id = ?", def.ID).
				Updates(map[string]any{
					"required_mode":         models.PlatformRequiredAtState,
					"required_at_state_ids": datatypes.JSON(ids),
				}).Error; err != nil {
				return false, fmt.Errorf("move %s.%s to state %q: %w", platformExecutionPlanTypeKey, key, platformPlanApprovedStateCode, err)
			}
			log.Printf("EO pilot: %s.%s is now required at state %q, not at creation", platformExecutionPlanTypeKey, key, platformPlanApprovedStateCode)
		} else {
			log.Printf("EO pilot: %s.%s is %q, not `always`; its requiredness is left as it is", platformExecutionPlanTypeKey, key, def.RequiredMode)
		}

		var n int64
		if err := tx.Model(&models.TransitionFieldChange{}).
			Where("transition_id = ? AND field_name = ?", transition.ID, key).Count(&n).Error; err != nil {
			return false, fmt.Errorf("check field change %q of transition %q: %w", key, platformPlanApproveTransitionCode, err)
		}
		if n > 0 {
			continue
		}
		if err := tx.Create(&models.TransitionFieldChange{
			ID:           uuid.New(),
			TransitionID: transition.ID,
			FieldName:    key,
			Label:        def.Label,
			LabelAr:      def.LabelAr,
			IsRequired:   false,
			SortOrder:    i + 1,
		}).Error; err != nil {
			return false, fmt.Errorf("declare field change %q on transition %q: %w", key, platformPlanApproveTransitionCode, err)
		}
	}
	return true, nil
}

// platformEnableDirectivePlanRoute appends plan_route to the Directive's
// capabilities on a database whose Directive was configured before the
// registry entry existed: platformEnableCapabilities configures a type once and
// never again, so that the designer's edits survive a restart.
//
// ONE-SHOT, and it appends only. A Directive that already enables plan_route
// — a fresh database, where platformEnableCapabilities wrote it, or an
// administrator's choice — is left as it is, config included.
func platformEnableDirectivePlanRoute(tx *gorm.DB) (bool, error) {
	var ty models.PlatformRecordType
	if err := tx.Where("key = ?", platformDirectiveTypeKey).Limit(1).Find(&ty).Error; err != nil {
		return false, fmt.Errorf("find record type %q: %w", platformDirectiveTypeKey, err)
	}
	if ty.ID == uuid.Nil {
		return false, fmt.Errorf("record type %q is not seeded", platformDirectiveTypeKey)
	}
	var caps []map[string]json.RawMessage
	if len(ty.Capabilities) > 0 {
		if err := json.Unmarshal(ty.Capabilities, &caps); err != nil {
			return false, fmt.Errorf("%s capabilities %s do not decode: %w", platformDirectiveTypeKey, ty.Capabilities, err)
		}
	}
	for _, c := range caps {
		var key string
		if err := json.Unmarshal(c["key"], &key); err == nil && key == platformPlanRouteCapabilityKey {
			log.Printf("EO pilot: %s already enables %s; left as it is", platformDirectiveTypeKey, platformPlanRouteCapabilityKey)
			return true, nil
		}
	}
	keyJSON, _ := json.Marshal(platformPlanRouteCapabilityKey)
	caps = append(caps, map[string]json.RawMessage{
		"key":    keyJSON,
		"config": json.RawMessage(platformDirectivePlanRouteConfig),
	})
	blob, err := json.Marshal(caps)
	if err != nil {
		return false, fmt.Errorf("encode %s capabilities: %w", platformDirectiveTypeKey, err)
	}
	if err := tx.Model(&models.PlatformRecordType{}).Where("id = ?", ty.ID).
		Update("capabilities", datatypes.JSON(blob)).Error; err != nil {
		return false, fmt.Errorf("enable %s on %s: %w", platformPlanRouteCapabilityKey, platformDirectiveTypeKey, err)
	}
	log.Printf("EO pilot: %s now enables %s: its route follows plan_required and plan_approved needs an approved plan", platformDirectiveTypeKey, platformPlanRouteCapabilityKey)
	return true, nil
}

// platformIsPlanApprovalAtState reports a field platformPlanApprovalAtState moves from
// `always` to `at_state`, so the matrix checks know it is a ruling and not drift.
func platformIsPlanApprovalAtState(typeKey, fieldKey string) bool {
	if typeKey != platformExecutionPlanTypeKey {
		return false
	}
	for _, k := range platformPlanApprovalFieldKeys {
		if k == fieldKey {
			return true
		}
	}
	return false
}
