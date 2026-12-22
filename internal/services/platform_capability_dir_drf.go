package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/automax/backend/pkg/i18n"
	"strings"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

const (
	PlatformBodyManagerKey      = "body_manager"
	PlatformAssignmentBodiesKey = "assignment_bodies"
	PlatformTaskPlanKey         = "task_plan"
)

type platformBodyManagerSource interface {
	BodyManager(ctx context.Context, bodyID uuid.UUID) (*uuid.UUID, error)
}

func (d *platformCapabilityReader) BodyManager(ctx context.Context, bodyID uuid.UUID) (*uuid.UUID, error) {
	managers, err := d.records.BodyManagers(ctx, []uuid.UUID{bodyID})
	if err != nil {
		return nil, err
	}
	if m, ok := managers[bodyID]; ok {
		return &m, nil
	}
	return nil, nil
}

func platformIDString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case *uuid.UUID:
		if x == nil {
			return ""
		}
		return x.String()
	case uuid.UUID:
		if x == uuid.Nil {
			return ""
		}
		return x.String()
	case string:
		return strings.TrimSpace(x)
	case map[string]any:
		return platformIDString(x["id"])
	}
	return ""
}

func platformDecodeStrict(cfg datatypes.JSON, key string, out any) error {
	if len(bytes.TrimSpace(cfg)) == 0 {
		return fmt.Errorf("%s: config is required", key)
	}
	dec := json.NewDecoder(bytes.NewReader(cfg))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("%s: bad config: %w", key, err)
	}
	return nil
}

func platformIsNewChild(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, typeKey string) ([]models.PlatformRecord, bool, error) {
	if rec.ParentRecordID == nil {
		return nil, false, nil
	}
	kids, err := read.Children(ctx, *rec.ParentRecordID, typeKey)
	if err != nil {
		return nil, false, err
	}
	for i := range kids {
		if kids[i].ID == rec.ID {
			return kids, false, nil
		}
	}
	return kids, true, nil
}

type platformBodyManagerConfig struct {
	Pairs []struct {
		BodyKey     string `json:"body_key"`
		ManagerKey  string `json:"manager_key"`
		DefaultOnly bool   `json:"default_only"`
	} `json:"pairs"`
}

func platformParseBodyManager(cfg datatypes.JSON) (platformBodyManagerConfig, error) {
	var out platformBodyManagerConfig
	if err := platformDecodeStrict(cfg, PlatformBodyManagerKey, &out); err != nil {
		return out, err
	}
	if len(out.Pairs) == 0 {
		return out, fmt.Errorf("%s: config names no pairs", PlatformBodyManagerKey)
	}
	for _, p := range out.Pairs {
		if strings.TrimSpace(p.BodyKey) == "" || strings.TrimSpace(p.ManagerKey) == "" {
			return out, fmt.Errorf("%s: every pair needs body_key and manager_key", PlatformBodyManagerKey)
		}
	}
	return out, nil
}

type platformBodyManagerCapability struct {
	platformReservesNoKeys
}

func NewPlatformBodyManagerCapability() Capability { return &platformBodyManagerCapability{} }

func (c *platformBodyManagerCapability) Key() string { return PlatformBodyManagerKey }

func (c *platformBodyManagerCapability) ValidateWorkflow(cfg datatypes.JSON, wf *models.Workflow) error {
	_, err := platformParseBodyManager(cfg)
	return err
}

func (c *platformBodyManagerCapability) Validate(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]string, error) {
	_, err := platformParseBodyManager(cfg)
	return nil, err
}

func (c *platformBodyManagerCapability) OnTransition(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, t *models.WorkflowTransition, cfg datatypes.JSON) error {
	_, err := platformParseBodyManager(cfg)
	return err
}

func (c *platformBodyManagerCapability) Timers(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) ([]models.PlatformTimer, error) {
	return nil, nil
}

func (c *platformBodyManagerCapability) Derive(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]any, error) {
	conf, err := platformParseBodyManager(cfg)
	if err != nil {
		return nil, err
	}
	src, ok := read.(platformBodyManagerSource)
	if !ok {
		return nil, nil
	}
	values := platformFlattenStored(rec)
	out := map[string]any{}
	for _, p := range conf.Pairs {
		if p.DefaultOnly && platformIDString(values[p.ManagerKey]) != "" {
			continue
		}
		id, err := uuid.Parse(platformIDString(values[p.BodyKey]))
		if err != nil {
			out[p.ManagerKey] = nil
			continue
		}
		manager, err := src.BodyManager(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("%s: read the manager of %s: %w", PlatformBodyManagerKey, id, err)
		}
		if manager == nil {
			out[p.ManagerKey] = nil
			continue
		}
		out[p.ManagerKey] = manager.String()
	}
	return out, nil
}

type platformAssignmentBodiesConfig struct {
	AssignmentTypeKey string `json:"assignment_type_key"`
	DecisionTypeKey   string `json:"decision_type_key"`
	BodyKey           string `json:"body_key"`
	RoleKey           string `json:"role_key"`
	PrimaryValue      string `json:"primary_value"`
	OwnerKey          string `json:"owner_key"`
	DueKey            string `json:"due_key"`
}

func platformParseAssignmentBodies(cfg datatypes.JSON) (platformAssignmentBodiesConfig, error) {
	var out platformAssignmentBodiesConfig
	if err := platformDecodeStrict(cfg, PlatformAssignmentBodiesKey, &out); err != nil {
		return out, err
	}
	if out.AssignmentTypeKey == "" || out.DecisionTypeKey == "" || out.BodyKey == "" ||
		out.RoleKey == "" || out.PrimaryValue == "" || out.OwnerKey == "" {
		return out, fmt.Errorf("%s: config needs assignment_type_key, decision_type_key, body_key, role_key, primary_value and owner_key", PlatformAssignmentBodiesKey)
	}
	return out, nil
}

type platformAssignmentBodiesCapability struct {
	platformReservesNoKeys
}

func NewPlatformAssignmentBodiesCapability() Capability { return &platformAssignmentBodiesCapability{} }

func (c *platformAssignmentBodiesCapability) Key() string { return PlatformAssignmentBodiesKey }

func (c *platformAssignmentBodiesCapability) ValidateWorkflow(cfg datatypes.JSON, wf *models.Workflow) error {
	_, err := platformParseAssignmentBodies(cfg)
	return err
}

func (c *platformAssignmentBodiesCapability) OnTransition(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, t *models.WorkflowTransition, cfg datatypes.JSON) error {
	_, err := platformParseAssignmentBodies(cfg)
	return err
}

func (c *platformAssignmentBodiesCapability) Derive(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]any, error) {
	_, err := platformParseAssignmentBodies(cfg)
	return nil, err
}

func (c *platformAssignmentBodiesCapability) Timers(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) ([]models.PlatformTimer, error) {
	return nil, nil
}

func (c *platformAssignmentBodiesCapability) Validate(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]string, error) {
	conf, err := platformParseAssignmentBodies(cfg)
	if err != nil || rec.ParentRecordID == nil {
		return nil, err
	}
	parent, err := read.Record(ctx, *rec.ParentRecordID)
	if err != nil || parent == nil {
		return nil, err
	}
	decisionType, err := read.RecordType(ctx, conf.DecisionTypeKey)
	if err != nil || decisionType == nil || parent.RecordTypeID != decisionType.ID {
		return nil, err
	}
	siblings, isNew, err := platformIsNewChild(ctx, read, rec, conf.AssignmentTypeKey)
	if err != nil {
		return nil, fmt.Errorf("%s: read assignments: %w", PlatformAssignmentBodiesKey, err)
	}

	values := platformFlattenStored(rec)
	body := platformIDString(values[conf.BodyKey])
	role := strings.TrimSpace(fmt.Sprint(values[conf.RoleKey]))
	owner := platformIDString(platformFlattenStored(parent)[conf.OwnerKey])
	errs := map[string]string{}

	if isNew && body != "" && owner != "" {
		if role == conf.PrimaryValue && body != owner {
			errs[conf.RoleKey] = i18n.Tf(ctx, "platform_assignment_primary_other_body", parent.Reference)
		}
		if role != conf.PrimaryValue && body == owner {
			errs[conf.RoleKey] = i18n.Tf(ctx, "platform_assignment_owner_primary", parent.Reference)
		}
	}
	if conf.DueKey != "" {
		due := platformParseDay(values[conf.DueKey])
		parentDue := platformParseDay(platformFlattenStored(parent)[conf.DueKey])
		if due != nil && parentDue != nil && due.After(*parentDue) {
			errs[conf.DueKey] = i18n.Tf(ctx, "platform_assignment_due_after_parent", parent.Reference, platformDay(parentDue))
		}
	}
	if body != "" {
		for i := range siblings {
			if siblings[i].ID == rec.ID {
				continue
			}
			if platformIDString(platformFlattenStored(&siblings[i])[conf.BodyKey]) == body {
				errs[conf.BodyKey] = i18n.Tf(ctx, "platform_assignment_body_taken", parent.Reference, siblings[i].Reference)
				break
			}
		}
	}
	return errs, nil
}

type platformTaskPlanConfig struct {
	TaskTypeKey        string   `json:"task_type_key"`
	AssignmentTypeKey  string   `json:"assignment_type_key"`
	DecisionTypeKey    string   `json:"decision_type_key"`
	PlanTypeKey        string   `json:"plan_type_key"`
	PlanKey            string   `json:"plan_key"`
	PlanRequiredKey    string   `json:"plan_required_key"`
	PlanRequiredValues []string `json:"plan_required_values"`
	RejectedStates     []string `json:"rejected_states"`
	SequenceKey        string   `json:"sequence_key"`
	ZeroKeys           []string `json:"zero_keys"`
}

func platformParseTaskPlan(cfg datatypes.JSON) (platformTaskPlanConfig, error) {
	var out platformTaskPlanConfig
	if err := platformDecodeStrict(cfg, PlatformTaskPlanKey, &out); err != nil {
		return out, err
	}
	if out.TaskTypeKey == "" || out.AssignmentTypeKey == "" || out.DecisionTypeKey == "" ||
		out.PlanTypeKey == "" || out.PlanKey == "" {
		return out, fmt.Errorf("%s: config needs task_type_key, assignment_type_key, decision_type_key, plan_type_key and plan_key", PlatformTaskPlanKey)
	}
	return out, nil
}

type platformTaskPlanCapability struct {
	platformReservesNoKeys
}

func NewPlatformTaskPlanCapability() Capability { return &platformTaskPlanCapability{} }

func (c *platformTaskPlanCapability) Key() string { return PlatformTaskPlanKey }

func (c *platformTaskPlanCapability) ValidateWorkflow(cfg datatypes.JSON, wf *models.Workflow) error {
	_, err := platformParseTaskPlan(cfg)
	return err
}

func (c *platformTaskPlanCapability) OnTransition(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, t *models.WorkflowTransition, cfg datatypes.JSON) error {
	_, err := platformParseTaskPlan(cfg)
	return err
}

func (c *platformTaskPlanCapability) Derive(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]any, error) {
	conf, err := platformParseTaskPlan(cfg)
	if err != nil || rec.ParentRecordID == nil || (conf.SequenceKey == "" && len(conf.ZeroKeys) == 0) {
		return nil, err
	}
	parent, err := read.Record(ctx, *rec.ParentRecordID)
	if err != nil || parent == nil {
		return nil, err
	}
	asg, err := read.RecordType(ctx, conf.AssignmentTypeKey)
	if err != nil || asg == nil || parent.RecordTypeID != asg.ID {
		return nil, err
	}
	siblings, isNew, err := platformIsNewChild(ctx, read, rec, conf.TaskTypeKey)
	if err != nil || !isNew {
		return nil, err
	}
	values := platformFlattenStored(rec)
	out := map[string]any{}
	for _, key := range conf.ZeroKeys {
		if platformIsEmpty(values[key]) {
			out[key] = 0
		}
	}
	if conf.SequenceKey != "" && platformIsEmpty(values[conf.SequenceKey]) {
		plan := platformIDString(values[conf.PlanKey])
		next := 1
		for i := range siblings {
			sv := platformFlattenStored(&siblings[i])
			if platformIDString(sv[conf.PlanKey]) != plan {
				continue
			}
			if n, ok := platformFloat(sv[conf.SequenceKey]); ok && int(n) >= next {
				next = int(n) + 1
			}
		}
		out[conf.SequenceKey] = next
	}
	return out, nil
}

func (c *platformTaskPlanCapability) Timers(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) ([]models.PlatformTimer, error) {
	return nil, nil
}

func (c *platformTaskPlanCapability) Validate(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]string, error) {
	conf, err := platformParseTaskPlan(cfg)
	if err != nil || rec.ParentRecordID == nil {
		return nil, err
	}
	parent, err := read.Record(ctx, *rec.ParentRecordID)
	if err != nil || parent == nil {
		return nil, err
	}
	types := map[string]*models.PlatformRecordType{}
	for _, key := range []string{conf.AssignmentTypeKey, conf.DecisionTypeKey, conf.PlanTypeKey} {
		t, err := read.RecordType(ctx, key)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", PlatformTaskPlanKey, err)
		}
		if t == nil {
			return nil, fmt.Errorf("%s: no record type %q", PlatformTaskPlanKey, key)
		}
		types[key] = t
	}
	_, isNew, err := platformIsNewChild(ctx, read, rec, conf.TaskTypeKey)
	if err != nil {
		return nil, fmt.Errorf("%s: read tasks: %w", PlatformTaskPlanKey, err)
	}

	if parent.RecordTypeID == types[conf.DecisionTypeKey].ID {
		if !isNew {
			return nil, nil
		}
		return map[string]string{"parent_record_id": i18n.Tf(ctx, "platform_task_under_decision", parent.Reference)}, nil
	}
	if parent.RecordTypeID != types[conf.AssignmentTypeKey].ID || parent.ParentRecordID == nil {
		return nil, nil
	}
	decision, err := read.Record(ctx, *parent.ParentRecordID)
	if err != nil || decision == nil || decision.RecordTypeID != types[conf.DecisionTypeKey].ID {
		return nil, err
	}

	planRef := platformIDString(platformFlattenStored(rec)[conf.PlanKey])
	if planRef == "" {
		if isNew && conf.PlanRequiredKey != "" &&
			platformPlanNeeded(conf.PlanRequiredValues, platformFlattenStored(decision)[conf.PlanRequiredKey]) {
			return map[string]string{conf.PlanKey: i18n.Tf(ctx, "platform_task_choose_plan", decision.Reference)}, nil
		}
		return nil, nil
	}
	planID, err := uuid.Parse(planRef)
	if err != nil {
		return map[string]string{conf.PlanKey: i18n.T(ctx, "platform_task_plan_invalid")}, nil
	}
	plan, err := read.Record(ctx, planID)
	if err != nil {
		return nil, fmt.Errorf("%s: read plan: %w", PlatformTaskPlanKey, err)
	}
	if plan == nil || plan.RecordTypeID != types[conf.PlanTypeKey].ID ||
		plan.ParentRecordID == nil || *plan.ParentRecordID != decision.ID {
		return map[string]string{conf.PlanKey: i18n.Tf(ctx, "platform_task_plan_other_directive", decision.Reference)}, nil
	}
	if !isNew {
		return nil, nil
	}
	plans, err := read.Children(ctx, decision.ID, conf.PlanTypeKey)
	if err != nil {
		return nil, fmt.Errorf("%s: read plans: %w", PlatformTaskPlanKey, err)
	}
	active := platformActivePlan(plans)
	if active != nil && active.ID != plan.ID {
		return map[string]string{conf.PlanKey: i18n.Tf(ctx, "platform_task_plan_replaced", plan.Reference, active.Reference)}, nil
	}
	code, err := read.StateCode(ctx, plan.StateID)
	if err != nil {
		return nil, fmt.Errorf("%s: read plan state: %w", PlatformTaskPlanKey, err)
	}
	if platformHas(conf.RejectedStates, code) {
		return map[string]string{conf.PlanKey: i18n.Tf(ctx, "platform_task_plan_rejected", plan.Reference)}, nil
	}
	return nil, nil
}

func PlatformRecordLateEscalated(rec *models.PlatformRecord) bool {
	if rec == nil {
		return false
	}
	level, _ := platformTrackerFloat(platformDecodeValues(rec.Values)[platformEscalatedLevelKey])
	return level > 0
}
