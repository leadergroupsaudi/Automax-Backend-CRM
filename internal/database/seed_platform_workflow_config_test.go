package database

import (
	"encoding/json"
	"testing"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

func TestEoPlanApprovalIsRequiredAtApprovedAndDeclaredOnApprove(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	var approved models.WorkflowState
	if err := db.Joins("JOIN workflows w ON w.id = workflow_states.workflow_id").
		Where("w.code = ? AND workflow_states.code = ?", platformWorkflowCode(platformExecutionPlanTypeKey), platformPlanApprovedStateCode).
		Limit(1).Find(&approved).Error; err != nil || approved.ID == uuid.Nil {
		t.Fatalf("the plan's approved state: %v", err)
	}
	var tr models.WorkflowTransition
	if err := db.Where("code = ? AND to_state_id = ?", platformPlanApproveTransitionCode, approved.ID).
		Limit(1).Find(&tr).Error; err != nil || tr.ID == uuid.Nil {
		t.Fatalf("the approve transition: %v", err)
	}
	for _, key := range platformPlanApprovalFieldKeys {
		var def models.PlatformFieldDef
		if err := db.Joins("JOIN platform_record_types t ON t.id = platform_field_defs.record_type_id").
			Where("t.key = ? AND platform_field_defs.key = ?", platformExecutionPlanTypeKey, key).Limit(1).Find(&def).Error; err != nil {
			t.Fatal(err)
		}
		if def.RequiredMode != models.PlatformRequiredAtState {
			t.Errorf("%s is %q, want at_state", key, def.RequiredMode)
		}
		var ids []uuid.UUID
		_ = json.Unmarshal(def.RequiredAtStateIDs, &ids)
		if len(ids) != 1 || ids[0] != approved.ID {
			t.Errorf("%s is required at %v, want only approved (%v)", key, ids, approved.ID)
		}
		var n int64
		db.Model(&models.TransitionFieldChange{}).Where("transition_id = ? AND field_name = ?", tr.ID, key).Count(&n)
		if n != 1 {
			t.Errorf("approve declares %s %d times, want 1", key, n)
		}
	}
}

func platformDirectiveCapabilityKeys(t *testing.T, raw datatypes.JSON) []string {
	t.Helper()
	var caps []struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &caps); err != nil {
		t.Fatalf("capabilities %s: %v", raw, err)
	}
	keys := make([]string, 0, len(caps))
	for _, c := range caps {
		keys = append(keys, c.Key)
	}
	return keys
}

// An existing database: the Directive was configured with unique_values
// before plan_route existed. The step appends plan_route and keeps the rest;
// a second run changes nothing.
func TestEoDirectivePlanRouteReachesAConfiguredDirective(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)

	old := `[{"key":"unique_values","config":{"keys":["subject_ar","subject_en"]}}]`
	if err := db.Model(&models.PlatformRecordType{}).Where("key = ?", platformDirectiveTypeKey).
		Update("capabilities", datatypes.JSON(old)).Error; err != nil {
		t.Fatal(err)
	}
	for run := 1; run <= 2; run++ {
		if _, err := platformEnableDirectivePlanRoute(db); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		var ty models.PlatformRecordType
		db.Where("key = ?", platformDirectiveTypeKey).Limit(1).Find(&ty)
		keys := platformDirectiveCapabilityKeys(t, ty.Capabilities)
		if len(keys) != 2 || keys[0] != platformUniqueValuesCapabilityKey || keys[1] != platformPlanRouteCapabilityKey {
			t.Fatalf("run %d: capabilities %v, want [unique_values plan_route]", run, keys)
		}
	}
}

// plan_route tolerates codes a workflow lacks, so a typo in the seeded config
// would silently never fire. This holds it to the seeded workflow.
func TestEoDirectivePlanRouteNamesSeededTransitions(t *testing.T) {
	db := platformPilotDB(t)
	seedPlatformPilot(db)
	var cfg struct {
		Plan    []string `json:"plan_transitions"`
		Direct  []string `json:"direct_transitions"`
		Approve []string `json:"approve_transitions"`
		States  []string `json:"approved_states"`
	}
	if err := json.Unmarshal([]byte(platformDirectivePlanRouteConfig), &cfg); err != nil {
		t.Fatal(err)
	}
	for _, code := range append(append(cfg.Plan, cfg.Direct...), cfg.Approve...) {
		var n int64
		db.Model(&models.WorkflowTransition{}).
			Joins("JOIN workflows w ON w.id = workflow_transitions.workflow_id").
			Where("w.code = ? AND workflow_transitions.code = ?", platformWorkflowCode(platformDirectiveTypeKey), code).Count(&n)
		if n != 1 {
			t.Errorf("plan_route names transition %q; the seeded Directive workflow has %d", code, n)
		}
	}
	for _, code := range cfg.States {
		var n int64
		db.Model(&models.WorkflowState{}).
			Joins("JOIN workflows w ON w.id = workflow_states.workflow_id").
			Where("w.code = ? AND workflow_states.code = ?", platformWorkflowCode(platformExecutionPlanTypeKey), code).Count(&n)
		if n != 1 {
			t.Errorf("plan_route names plan state %q; the seeded plan workflow has %d", code, n)
		}
	}
}
