package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/pkg/i18n"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

const PlatformPlanAlignmentKey = "plan_alignment"

type platformPlanAlignmentCapability struct {
	platformReservesNoKeys
	platformConstrainsNoWorkflow
}

type platformPlanAlignmentConfig struct {
	AssignmentTypeKey string   `json:"assignment_type_key"`
	PlanTypeKey       string   `json:"plan_type_key"`
	ApprovedStates    []string `json:"approved_states"`
	PlanStartKey      string   `json:"plan_start_key"`
	PlanEndKey        string   `json:"plan_end_key"`
	StartKey          string   `json:"start_key"`
}

func NewPlatformPlanAlignmentCapability() Capability { return &platformPlanAlignmentCapability{} }

func (c *platformPlanAlignmentCapability) Key() string { return PlatformPlanAlignmentKey }

func (c *platformPlanAlignmentCapability) parse(cfg datatypes.JSON) (platformPlanAlignmentConfig, error) {
	var out platformPlanAlignmentConfig
	if len(bytes.TrimSpace(cfg)) == 0 {
		return out, fmt.Errorf("plan_alignment: config is required (assignment_type_key, plan_type_key, approved_states)")
	}
	dec := json.NewDecoder(bytes.NewReader(cfg))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("plan_alignment: bad config: %w", err)
	}
	out.AssignmentTypeKey = strings.TrimSpace(out.AssignmentTypeKey)
	out.PlanTypeKey = strings.TrimSpace(out.PlanTypeKey)
	if out.AssignmentTypeKey == "" || out.PlanTypeKey == "" {
		return out, fmt.Errorf("plan_alignment: config needs assignment_type_key and plan_type_key")
	}
	if len(out.ApprovedStates) == 0 {
		return out, fmt.Errorf("plan_alignment: config names no approved_states")
	}
	if out.PlanStartKey == "" {
		out.PlanStartKey = "plan_start"
	}
	if out.PlanEndKey == "" {
		out.PlanEndKey = "plan_end"
	}
	if out.StartKey == "" {
		out.StartKey = "start_date"
	}
	return out, nil
}

func (cfg platformPlanAlignmentConfig) approved(code string) bool {
	for _, s := range cfg.ApprovedStates {
		if strings.TrimSpace(s) == code {
			return true
		}
	}
	return false
}

func (c *platformPlanAlignmentCapability) Validate(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]string, error) {
	conf, err := c.parse(cfg)
	if err != nil {
		return nil, err
	}
	if rec.ParentRecordID == nil {
		return nil, nil
	}
	mine := platformFlattenStored(rec)
	stored, err := read.Record(ctx, rec.ID)
	if err != nil {
		return nil, fmt.Errorf("plan_alignment: load stored record: %w", err)
	}
	if stored != nil {
		theirs := platformFlattenStored(stored)
		if platformUUIDPtrEqual(stored.ParentRecordID, rec.ParentRecordID) &&
			platformDateKey(theirs["due_date"]) == platformDateKey(mine["due_date"]) &&
			platformDateKey(theirs[conf.StartKey]) == platformDateKey(mine[conf.StartKey]) {
			return nil, nil
		}
	}

	parent, err := read.Record(ctx, *rec.ParentRecordID)
	if err != nil {
		return nil, fmt.Errorf("plan_alignment: load parent: %w", err)
	}
	if parent == nil {
		return nil, nil
	}
	assignmentType, err := read.RecordType(ctx, conf.AssignmentTypeKey)
	if err != nil {
		return nil, fmt.Errorf("plan_alignment: %w", err)
	}
	if assignmentType == nil {
		return nil, fmt.Errorf("plan_alignment: assignment_type_key %q names no record type", conf.AssignmentTypeKey)
	}
	if parent.RecordTypeID != assignmentType.ID {
		return nil, nil
	}
	planType, err := read.RecordType(ctx, conf.PlanTypeKey)
	if err != nil {
		return nil, fmt.Errorf("plan_alignment: %w", err)
	}
	if planType == nil {
		return nil, fmt.Errorf("plan_alignment: plan_type_key %q names no record type", conf.PlanTypeKey)
	}

	plan, err := c.planOf(ctx, read, conf, parent, planType)
	if err != nil {
		return nil, err
	}
	if plan.record != nil && !plan.approved {
		return map[string]string{"parent_record_id": i18n.Tf(ctx, "platform_task_plan_not_approved", plan.record.Reference)}, nil
	}

	errs := map[string]string{}
	due := platformParseDay(mine["due_date"])
	start := platformParseDay(mine[conf.StartKey])
	assignment := platformFlattenStored(parent)
	assignmentDue := platformParseDay(assignment["due_date"])
	assignmentStart := platformParseDay(assignment[conf.StartKey])

	var planStart, planEnd *time.Time
	if plan.record != nil {
		pv := platformFlattenStored(plan.record)
		planStart, planEnd = platformParseDay(pv[conf.PlanStartKey]), platformParseDay(pv[conf.PlanEndKey])
	}

	if due != nil {
		switch {
		case assignmentDue != nil && due.After(*assignmentDue):
			errs["due_date"] = i18n.Tf(ctx, "platform_task_due_after_assignment", platformDay(assignmentDue))
		case planEnd != nil && due.After(*planEnd):
			errs["due_date"] = i18n.Tf(ctx, "platform_task_outside_plan", platformDay(planStart), platformDay(planEnd))
		case planStart != nil && due.Before(*planStart):
			errs["due_date"] = i18n.Tf(ctx, "platform_task_outside_plan", platformDay(planStart), platformDay(planEnd))
		}
	}
	if start != nil {
		switch {
		case planStart != nil && start.Before(*planStart):
			errs[conf.StartKey] = i18n.Tf(ctx, "platform_task_outside_plan", platformDay(planStart), platformDay(planEnd))
		case planEnd != nil && start.After(*planEnd):
			errs[conf.StartKey] = i18n.Tf(ctx, "platform_task_outside_plan", platformDay(planStart), platformDay(planEnd))
		case assignmentStart != nil && start.Before(*assignmentStart):
			errs[conf.StartKey] = i18n.Tf(ctx, "platform_task_start_before_assignment", platformDay(assignmentStart))
		case due != nil && start.After(*due):
			errs[conf.StartKey] = i18n.T(ctx, "platform_task_start_after_due")
		}
	}
	if len(errs) == 0 {
		return nil, nil
	}
	return errs, nil
}

type platformAlignedPlan struct {
	record   *models.PlatformRecord
	approved bool
}

func (c *platformPlanAlignmentCapability) planOf(ctx context.Context, read PlatformCapabilityReader, conf platformPlanAlignmentConfig, assignment *models.PlatformRecord, planType *models.PlatformRecordType) (platformAlignedPlan, error) {
	if assignment.ParentRecordID == nil {
		return platformAlignedPlan{}, nil
	}
	up, err := read.Record(ctx, *assignment.ParentRecordID)
	if err != nil {
		return platformAlignedPlan{}, fmt.Errorf("plan_alignment: load assignment parent: %w", err)
	}
	if up == nil {
		return platformAlignedPlan{}, nil
	}
	if up.RecordTypeID == planType.ID {
		code, err := read.StateCode(ctx, up.StateID)
		if err != nil {
			return platformAlignedPlan{}, fmt.Errorf("plan_alignment: read plan state: %w", err)
		}
		return platformAlignedPlan{record: up, approved: conf.approved(code)}, nil
	}
	plans, err := read.Children(ctx, up.ID, conf.PlanTypeKey)
	if err != nil {
		return platformAlignedPlan{}, fmt.Errorf("plan_alignment: read plans: %w", err)
	}
	var latest *models.PlatformRecord
	for i := range plans {
		code, err := read.StateCode(ctx, plans[i].StateID)
		if err != nil {
			return platformAlignedPlan{}, fmt.Errorf("plan_alignment: read plan state: %w", err)
		}
		if conf.approved(code) {
			return platformAlignedPlan{record: &plans[i], approved: true}, nil
		}
		latest = &plans[i]
	}
	if latest != nil {
		return platformAlignedPlan{record: latest}, nil
	}
	return platformAlignedPlan{}, nil
}

func (c *platformPlanAlignmentCapability) Derive(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]any, error) {
	if _, err := c.parse(cfg); err != nil {
		return nil, err
	}
	return nil, nil
}

func (c *platformPlanAlignmentCapability) OnTransition(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, t *models.WorkflowTransition, cfg datatypes.JSON) error {
	return nil
}

func (c *platformPlanAlignmentCapability) Timers(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) ([]models.PlatformTimer, error) {
	return nil, nil
}

func platformParseDay(v any) *time.Time {
	var t time.Time
	switch x := platformPlain(v).(type) {
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return nil
		}
		parsed := false
		for _, layout := range []string{"2006-01-02", time.RFC3339, time.RFC3339Nano} {
			if p, err := time.Parse(layout, s); err == nil {
				t, parsed = p, true
				break
			}
		}
		if !parsed {
			return nil
		}
	default:
		return nil
	}
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return &d
}

func platformDateKey(v any) string {
	if d := platformParseDay(v); d != nil {
		return d.Format("2006-01-02")
	}
	return ""
}

func platformDay(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Format("2006-01-02")
}

func platformUUIDPtrEqual(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
