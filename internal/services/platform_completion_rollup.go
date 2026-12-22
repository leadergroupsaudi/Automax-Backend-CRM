package services

import (
	"context"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/automax/backend/pkg/i18n"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

const (
	PlatformCompletionRollupKey  = "completion_rollup"
	PlatformPrimaryAssignmentKey = "primary_assignment"
	PlatformStampOnCreateKey     = "stamp_on_create"
)

type platformCompletionConfig struct {
	WorkTypeKey        string   `json:"work_type_key"`
	TaskTypeKey        string   `json:"task_type_key"`
	PlanTypeKey        string   `json:"plan_type_key"`
	ActualKey          string   `json:"actual_key"`
	WeightKey          string   `json:"weight_key"`
	PlanKey            string   `json:"plan_key"`
	RollupKey          string   `json:"rollup_key"`
	PlanProgressKey    string   `json:"plan_progress_key"`
	CompletionDateKey  string   `json:"completion_date_key"`
	PlanRequiredKey    string   `json:"plan_required_key"`
	PlanRequiredValues []string `json:"plan_required_values"`
}

func platformParseCompletion(cfg datatypes.JSON) (platformCompletionConfig, error) {
	var out platformCompletionConfig
	if err := platformDecodeStrict(cfg, PlatformCompletionRollupKey, &out); err != nil {
		return out, err
	}
	if out.WorkTypeKey == "" || out.TaskTypeKey == "" || out.ActualKey == "" || out.RollupKey == "" {
		return out, fmt.Errorf("%s: config needs work_type_key, task_type_key, actual_key and rollup_key", PlatformCompletionRollupKey)
	}
	if (out.PlanProgressKey != "" || out.CompletionDateKey != "") && (out.PlanTypeKey == "" || out.PlanKey == "") {
		return out, fmt.Errorf("%s: plan_progress_key and completion_date_key need plan_type_key and plan_key", PlatformCompletionRollupKey)
	}
	return out, nil
}

type platformPrimaryAssignmentConfig struct {
	AssignmentTypeKey string   `json:"assignment_type_key"`
	LinkTypeKey       string   `json:"link_type_key"`
	BodyKey           string   `json:"body_key"`
	AssignedBodyKey   string   `json:"assigned_body_key"`
	RoleKey           string   `json:"role_key"`
	PrimaryValue      string   `json:"primary_value"`
	StartKey          string   `json:"start_key"`
	RequiredFor       []string `json:"required_for"`
}

func platformParsePrimaryAssignment(cfg datatypes.JSON) (platformPrimaryAssignmentConfig, error) {
	var out platformPrimaryAssignmentConfig
	if err := platformDecodeStrict(cfg, PlatformPrimaryAssignmentKey, &out); err != nil {
		return out, err
	}
	if out.AssignmentTypeKey == "" || out.LinkTypeKey == "" || out.BodyKey == "" || out.AssignedBodyKey == "" ||
		out.RoleKey == "" || out.PrimaryValue == "" {
		return out, fmt.Errorf("%s: config needs assignment_type_key, link_type_key, body_key, assigned_body_key, role_key and primary_value", PlatformPrimaryAssignmentKey)
	}
	return out, nil
}

type platformStampOnCreateConfig struct {
	DateKeys []string `json:"date_keys"`
}

func platformParseStampOnCreate(cfg datatypes.JSON) (platformStampOnCreateConfig, error) {
	var out platformStampOnCreateConfig
	if err := platformDecodeStrict(cfg, PlatformStampOnCreateKey, &out); err != nil {
		return out, err
	}
	if len(out.DateKeys) == 0 {
		return out, fmt.Errorf("%s: config names no date_keys", PlatformStampOnCreateKey)
	}
	return out, nil
}

type platformConfigOnlyCapability struct {
	platformReservesNoKeys
	key   string
	parse func(datatypes.JSON) error
}

func (c *platformConfigOnlyCapability) Key() string { return c.key }

func (c *platformConfigOnlyCapability) ValidateWorkflow(cfg datatypes.JSON, wf *models.Workflow) error {
	return c.parse(cfg)
}

func (c *platformConfigOnlyCapability) Validate(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]string, error) {
	return nil, c.parse(cfg)
}

func (c *platformConfigOnlyCapability) Derive(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]any, error) {
	return nil, c.parse(cfg)
}

func (c *platformConfigOnlyCapability) OnTransition(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, t *models.WorkflowTransition, cfg datatypes.JSON) error {
	return c.parse(cfg)
}

func (c *platformConfigOnlyCapability) Timers(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) ([]models.PlatformTimer, error) {
	return nil, nil
}

func NewPlatformCompletionRollupCapability() Capability {
	return &platformConfigOnlyCapability{key: PlatformCompletionRollupKey, parse: func(cfg datatypes.JSON) error {
		_, err := platformParseCompletion(cfg)
		return err
	}}
}

func NewPlatformPrimaryAssignmentCapability() Capability {
	return &platformPrimaryAssignmentCapability{platformConfigOnlyCapability{key: PlatformPrimaryAssignmentKey, parse: func(cfg datatypes.JSON) error {
		_, err := platformParsePrimaryAssignment(cfg)
		return err
	}}}
}

type platformPrimaryAssignmentCapability struct {
	platformConfigOnlyCapability
}

func (c *platformPrimaryAssignmentCapability) OnTransition(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, t *models.WorkflowTransition, cfg datatypes.JSON) error {
	conf, err := platformParsePrimaryAssignment(cfg)
	if err != nil {
		return err
	}
	if t == nil || !platformHas(conf.RequiredFor, t.Code) {
		return nil
	}
	kids, err := read.Children(ctx, rec.ID, conf.AssignmentTypeKey)
	if err != nil {
		return fmt.Errorf("%s: read assignments: %w", PlatformPrimaryAssignmentKey, err)
	}
	owner := platformIDString(platformFlattenStored(rec)[conf.BodyKey])
	for i := range kids {
		v := platformFlattenStored(&kids[i])
		if strings.TrimSpace(fmt.Sprint(v[conf.RoleKey])) == conf.PrimaryValue && (owner == "" || platformIDString(v[conf.AssignedBodyKey]) == owner) {
			return nil
		}
	}
	return platformValidationError(map[string]string{platformStatusRollupErrorKey: i18n.Tf(ctx, "platform_primary_assignment_missing", rec.Reference)})
}

type platformStampOnCreateCapability struct {
	platformConfigOnlyCapability
}

func NewPlatformStampOnCreateCapability() Capability {
	return &platformStampOnCreateCapability{platformConfigOnlyCapability{key: PlatformStampOnCreateKey, parse: func(cfg datatypes.JSON) error {
		_, err := platformParseStampOnCreate(cfg)
		return err
	}}}
}

func (c *platformStampOnCreateCapability) Derive(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]any, error) {
	conf, err := platformParseStampOnCreate(cfg)
	if err != nil {
		return nil, err
	}
	values := platformFlattenStored(rec)
	out := map[string]any{}
	today := time.Now().In(platformDateRuleLocation).Format("2006-01-02")
	for _, key := range conf.DateKeys {
		if platformIsEmpty(values[key]) {
			out[key] = today
		}
	}
	return out, nil
}

func platformCapabilityConfig(caps []PlatformEnabledCapability, key string) (datatypes.JSON, bool) {
	for _, c := range caps {
		if c.Key() == key {
			return c.Config, true
		}
	}
	return nil, false
}

func platformFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	}
	return 0, false
}

func platformWeightedPercent(tasks []models.PlatformRecord, actualKey, weightKey string) any {
	if len(tasks) == 0 {
		return nil
	}
	weighted := false
	if weightKey != "" {
		for i := range tasks {
			if w, ok := platformFloat(platformFlattenStored(&tasks[i])[weightKey]); ok && w > 0 {
				weighted = true
				break
			}
		}
	}
	var sum, total float64
	for i := range tasks {
		values := platformFlattenStored(&tasks[i])
		w := 1.0
		if weighted {
			w, _ = platformFloat(values[weightKey])
			if w < 0 {
				w = 0
			}
		}
		v, _ := platformFloat(values[actualKey])
		sum += v * w
		total += w
	}
	if total == 0 {
		return nil
	}
	return math.Round(sum/total*100) / 100
}

func (s *platformTransitionService) completionOwner(ctx context.Context, rec *models.PlatformRecord) (*models.PlatformRecord, platformCompletionConfig, bool) {
	cur := rec
	for depth := 0; cur != nil && depth < platformRollupMaxAncestor; depth++ {
		t, err := s.types.GetByID(ctx, cur.RecordTypeID)
		if err != nil || t == nil {
			return nil, platformCompletionConfig{}, false
		}
		caps, err := s.caps.resolve(t)
		if err != nil {
			return nil, platformCompletionConfig{}, false
		}
		if cfg, ok := platformCapabilityConfig(caps, PlatformCompletionRollupKey); ok {
			conf, err := platformParseCompletion(cfg)
			if err != nil {
				log.Printf("platform: record %s: %v", cur.Reference, err)
				return nil, conf, false
			}
			return cur, conf, true
		}
		if cur.ParentRecordID == nil {
			break
		}
		next, err := s.loadRecord(ctx, *cur.ParentRecordID)
		if err != nil {
			return nil, platformCompletionConfig{}, false
		}
		cur = next
	}
	return nil, platformCompletionConfig{}, false
}

func (s *platformTransitionService) refreshCompletion(ctx context.Context, rec *models.PlatformRecord) {
	if rec == nil {
		return
	}
	owner, conf, ok := s.completionOwner(ctx, rec)
	if !ok {
		return
	}
	read := platformNewCapabilityReader(s.records, s.types)
	work, err := read.Children(ctx, owner.ID, conf.WorkTypeKey)
	if err != nil {
		log.Printf("platform: record %s: completion roll-up: %v", owner.Reference, err)
		return
	}
	updates := map[uuid.UUID]map[string]any{}
	types := map[uuid.UUID]uuid.UUID{owner.ID: owner.RecordTypeID}
	var allTasks []models.PlatformRecord
	var sum float64
	for i := range work {
		tasks, err := read.Children(ctx, work[i].ID, conf.TaskTypeKey)
		if err != nil {
			log.Printf("platform: record %s: completion roll-up: %v", owner.Reference, err)
			return
		}
		allTasks = append(allTasks, tasks...)
		pct := platformWeightedPercent(tasks, conf.ActualKey, conf.WeightKey)
		if f, ok := pct.(float64); ok {
			sum += f
		}
		if !platformValuesEqual(platformFlattenStored(&work[i])[conf.RollupKey], pct) {
			updates[work[i].ID] = map[string]any{conf.RollupKey: pct}
			types[work[i].ID] = work[i].RecordTypeID
		}
	}
	ownerValues := platformFlattenStored(owner)
	ownerUpdate := map[string]any{}
	var ownerPct any
	if len(work) > 0 {
		ownerPct = math.Round(sum/float64(len(work))*100) / 100
	}
	if !platformValuesEqual(ownerValues[conf.RollupKey], ownerPct) {
		ownerUpdate[conf.RollupKey] = ownerPct
	}

	if conf.PlanTypeKey != "" {
		plans, err := read.Children(ctx, owner.ID, conf.PlanTypeKey)
		if err != nil {
			log.Printf("platform: record %s: completion roll-up: %v", owner.Reference, err)
			return
		}
		if conf.PlanProgressKey != "" {
			for i := range plans {
				var onPlan []models.PlatformRecord
				for j := range allTasks {
					if platformIDString(platformFlattenStored(&allTasks[j])[conf.PlanKey]) == plans[i].ID.String() {
						onPlan = append(onPlan, allTasks[j])
					}
				}
				pct := platformWeightedPercent(onPlan, conf.ActualKey, conf.WeightKey)
				if !platformValuesEqual(platformFlattenStored(&plans[i])[conf.PlanProgressKey], pct) {
					updates[plans[i].ID] = map[string]any{conf.PlanProgressKey: pct}
					types[plans[i].ID] = plans[i].RecordTypeID
				}
			}
		}
		if conf.CompletionDateKey != "" && len(plans) > 0 &&
			(conf.PlanRequiredKey == "" || platformPlanNeeded(conf.PlanRequiredValues, ownerValues[conf.PlanRequiredKey])) {
			var last *time.Time
			for j := range allTasks {
				if c := allTasks[j].ClosedAt; c != nil && (last == nil || c.After(*last)) {
					last = c
				}
			}
			if last != nil {
				day := last.In(platformDateRuleLocation).Format("2006-01-02")
				if !platformValuesEqual(ownerValues[conf.CompletionDateKey], day) {
					ownerUpdate[conf.CompletionDateKey] = day
				}
			}
		}
	}
	if len(ownerUpdate) > 0 {
		updates[owner.ID] = ownerUpdate
	}
	if len(updates) == 0 {
		return
	}
	err = s.records.Transaction(ctx, func(r repository.PlatformRecordRepository, _ repository.PlatformRecordTypeRepository, _ repository.PlatformTimerRepository) error {
		for id, values := range updates {
			fresh, err := r.LockForUpdate(ctx, id, types[id])
			if err != nil || fresh == nil {
				return err
			}
			if errs := platformApplyValues(fresh, values); len(errs) > 0 {
				return fmt.Errorf("store %v on %s: %v", values, fresh.Reference, errs)
			}
			if err := r.Update(ctx, fresh); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		log.Printf("platform: record %s: completion roll-up not stored: %v", owner.Reference, err)
	}
}

func (s *platformTransitionService) AfterUpdate(ctx context.Context, rec *models.PlatformRecord, actor *models.User) {
	if rec == nil || actor == nil {
		return
	}
	s.refreshCompletion(ctx, rec)
	ctx = platformWithRollupCause(ctx, rec.Reference, "")
	if fresh, err := s.loadRecord(ctx, rec.ID); err == nil && fresh != nil {
		s.reconcile(ctx, fresh, actor)
	}
	s.reconcileAncestors(ctx, rec, actor)
}

func (s *platformRecordService) createPrimaryAssignment(ctx context.Context, caps []PlatformEnabledCapability, rec *models.PlatformRecord, actor *models.User) {
	cfg, ok := platformCapabilityConfig(caps, PlatformPrimaryAssignmentKey)
	if !ok {
		return
	}
	conf, err := platformParsePrimaryAssignment(cfg)
	if err != nil {
		log.Printf("platform: record %s: %v", rec.Reference, err)
		return
	}
	body := platformIDString(platformFlattenStored(rec)[conf.BodyKey])
	if body == "" {
		return
	}
	at, err := s.types.GetByKey(ctx, conf.AssignmentTypeKey)
	if err != nil || at == nil {
		log.Printf("platform: record %s: primary assignment: no record type %q: %v", rec.Reference, conf.AssignmentTypeKey, err)
		return
	}
	values := map[string]any{
		"subject_ar":         rec.SubjectAr,
		conf.AssignedBodyKey: body,
		conf.RoleKey:         conf.PrimaryValue,
	}
	if strings.TrimSpace(rec.SubjectEn) != "" {
		values["subject_en"] = rec.SubjectEn
	}
	if conf.StartKey != "" {
		values[conf.StartKey] = time.Now().In(platformDateRuleLocation).Format("2006-01-02")
	}
	parentID := rec.ID
	if _, err := s.create(ctx, &models.PlatformRecordCreateRequest{
		RecordTypeID: at.ID, ParentRecordID: &parentID, ParentLinkTypeKey: conf.LinkTypeKey, Values: values,
	}, actor); err != nil {
		log.Printf("platform: record %s: the primary assignment was not created: %v", rec.Reference, err)
	}
}
