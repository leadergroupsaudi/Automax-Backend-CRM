package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/automax/backend/pkg/i18n"
	"log"
	"sort"
	"strings"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

const (
	PlatformStatusRollupKey = "status_rollup"
	PlatformPlanVersionKey  = "plan_version"

	platformStatusRollupErrorKey = "status"
	platformPlanVersionErrorKey  = "version"
	platformPlanVersionField     = "version"
	platformPlanActiveField      = "is_active"
	platformPlanSupersedesField  = "supersedes"

	platformRollupMaxDepth    = 8
	platformRollupMaxAncestor = 6
	platformRollupMaxSteps    = 4
)

type platformSystemRunCtxKey struct{}
type platformRollupDepthCtxKey struct{}
type platformRollupCauseCtxKey struct{}

type platformRollupCause struct {
	ref, comment string
}

func platformWithRollupCause(ctx context.Context, ref, comment string) context.Context {
	if _, ok := ctx.Value(platformRollupCauseCtxKey{}).(platformRollupCause); ok {
		return ctx
	}
	return context.WithValue(ctx, platformRollupCauseCtxKey{}, platformRollupCause{ref: ref, comment: strings.TrimSpace(comment)})
}

func platformRollupNote(ctx context.Context, reason string) string {
	cause, _ := ctx.Value(platformRollupCauseCtxKey{}).(platformRollupCause)
	note := "Set automatically: " + reason + "."
	if cause.ref != "" {
		note = fmt.Sprintf("Set automatically by %s: %s.", cause.ref, reason)
	}
	if cause.comment != "" {
		note += " " + cause.comment
	}
	return note
}

func platformWithSystemRun(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, platformRollupDepthCtxKey{}, platformRollupDepth(ctx)+1)
	return context.WithValue(ctx, platformSystemRunCtxKey{}, true)
}

func platformIsSystemRun(ctx context.Context) bool {
	v, _ := ctx.Value(platformSystemRunCtxKey{}).(bool)
	return v
}

func platformRollupDepth(ctx context.Context) int {
	d, _ := ctx.Value(platformRollupDepthCtxKey{}).(int)
	return d
}

type PlatformStatusRollup interface {
	AfterCreate(ctx context.Context, rec *models.PlatformRecord, actor *models.User)
	AfterUpdate(ctx context.Context, rec *models.PlatformRecord, actor *models.User)
}

func PlatformSetStatusRollup(svc PlatformRecordService, r PlatformTransitionService) {
	s, ok := svc.(*platformRecordService)
	if !ok {
		return
	}
	if ro, ok := r.(PlatformStatusRollup); ok {
		s.rollup = ro
	}
}

type platformStatusRollupConfig struct {
	ObstacleTypeKey       string              `json:"obstacle_type_key"`
	ObstacleVia           []string            `json:"obstacle_via"`
	ObstacleTransition    string              `json:"obstacle_transition"`
	ResumeTransition      string              `json:"resume_transition"`
	WorkTypeKey           string              `json:"work_type_key"`
	StartTransitions      []string            `json:"start_transitions"`
	StartStates           []string            `json:"start_states"`
	DoneTransition        string              `json:"done_transition"`
	DoneStates            []string            `json:"done_states"`
	ReopenTransition      string              `json:"reopen_transition"`
	ReopenStates          []string            `json:"reopen_states"`
	ChildReopenTransition string              `json:"child_reopen_transition"`
	PlanTypeKey           string              `json:"plan_type_key"`
	PlanTransitions       map[string][]string `json:"plan_transitions"`
}

func platformParseStatusRollup(cfg datatypes.JSON) (platformStatusRollupConfig, error) {
	var out platformStatusRollupConfig
	if len(bytes.TrimSpace(cfg)) == 0 {
		return out, fmt.Errorf("status_rollup: config is required")
	}
	dec := json.NewDecoder(bytes.NewReader(cfg))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("status_rollup: bad config: %w", err)
	}
	if (out.ObstacleTransition != "" || out.ResumeTransition != "" || len(out.ObstacleVia) > 0) && out.ObstacleTypeKey == "" {
		return out, fmt.Errorf("status_rollup: obstacle transitions need obstacle_type_key")
	}
	if (len(out.StartTransitions) > 0 || out.DoneTransition != "" || out.ChildReopenTransition != "") && out.WorkTypeKey == "" {
		return out, fmt.Errorf("status_rollup: start, done and reopen rules need work_type_key")
	}
	if len(out.StartTransitions) > 0 && len(out.StartStates) == 0 {
		return out, fmt.Errorf("status_rollup: start_transitions need start_states")
	}
	if out.DoneTransition != "" && len(out.DoneStates) == 0 {
		return out, fmt.Errorf("status_rollup: done_transition needs done_states")
	}
	if out.ChildReopenTransition != "" && (out.ReopenTransition == "" || len(out.ReopenStates) == 0) {
		return out, fmt.Errorf("status_rollup: child_reopen_transition needs reopen_transition and reopen_states")
	}
	if len(out.PlanTransitions) > 0 && out.PlanTypeKey == "" {
		return out, fmt.Errorf("status_rollup: plan_transitions need plan_type_key")
	}
	return out, nil
}

func platformStatusRollupOf(caps []PlatformEnabledCapability) (platformStatusRollupConfig, bool) {
	for _, c := range caps {
		if c.Key() != PlatformStatusRollupKey {
			continue
		}
		conf, err := platformParseStatusRollup(c.Config)
		if err != nil {
			log.Printf("platform: %v", err)
			return conf, false
		}
		return conf, true
	}
	return platformStatusRollupConfig{}, false
}

func platformHas(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func platformRefs(recs []models.PlatformRecord) string {
	refs := make([]string, len(recs))
	for i := range recs {
		refs[i] = recs[i].Reference
	}
	return strings.Join(refs, ", ")
}

func platformActivePlan(plans []models.PlatformRecord) *models.PlatformRecord {
	if len(plans) == 0 {
		return nil
	}
	sorted := append([]models.PlatformRecord(nil), plans...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].CreatedAt.Before(sorted[j].CreatedAt) })
	return &sorted[len(sorted)-1]
}

func platformOpenObstacles(ctx context.Context, read PlatformCapabilityReader, conf platformStatusRollupConfig, rec *models.PlatformRecord) ([]models.PlatformRecord, error) {
	if conf.ObstacleTypeKey == "" {
		return nil, nil
	}
	holders := []models.PlatformRecord{*rec}
	for _, key := range conf.ObstacleVia {
		kids, err := read.Children(ctx, rec.ID, key)
		if err != nil {
			return nil, fmt.Errorf("status_rollup: read %s children: %w", key, err)
		}
		holders = append(holders, kids...)
	}
	var open []models.PlatformRecord
	for i := range holders {
		obs, err := read.Children(ctx, holders[i].ID, conf.ObstacleTypeKey)
		if err != nil {
			return nil, fmt.Errorf("status_rollup: read obstacles: %w", err)
		}
		for j := range obs {
			if obs[j].ClosedAt == nil {
				open = append(open, obs[j])
			}
		}
	}
	return open, nil
}

type platformChildState struct {
	rec  models.PlatformRecord
	code string
}

func platformChildStates(ctx context.Context, read PlatformCapabilityReader, parentID uuid.UUID, typeKey string) ([]platformChildState, error) {
	if typeKey == "" {
		return nil, nil
	}
	kids, err := read.Children(ctx, parentID, typeKey)
	if err != nil {
		return nil, fmt.Errorf("status_rollup: read %s children: %w", typeKey, err)
	}
	out := make([]platformChildState, 0, len(kids))
	for i := range kids {
		code, err := read.StateCode(ctx, kids[i].StateID)
		if err != nil {
			return nil, fmt.Errorf("status_rollup: read state of %s: %w", kids[i].Reference, err)
		}
		out = append(out, platformChildState{rec: kids[i], code: code})
	}
	return out, nil
}

func platformActivePlanState(ctx context.Context, read PlatformCapabilityReader, planTypeKey string, parentID uuid.UUID) (*models.PlatformRecord, string, error) {
	plans, err := read.Children(ctx, parentID, planTypeKey)
	if err != nil {
		return nil, "", fmt.Errorf("read plans: %w", err)
	}
	plan := platformActivePlan(plans)
	if plan == nil {
		return nil, "", nil
	}
	code, err := read.StateCode(ctx, plan.StateID)
	if err != nil {
		return nil, "", fmt.Errorf("read plan state: %w", err)
	}
	return plan, code, nil
}

type platformStatusRollupCapability struct {
	platformReservesNoKeys
}

func NewPlatformStatusRollupCapability() Capability { return &platformStatusRollupCapability{} }

func (c *platformStatusRollupCapability) Key() string { return PlatformStatusRollupKey }

func (c *platformStatusRollupCapability) ValidateWorkflow(cfg datatypes.JSON, wf *models.Workflow) error {
	_, err := platformParseStatusRollup(cfg)
	return err
}

func (c *platformStatusRollupCapability) Validate(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]string, error) {
	_, err := platformParseStatusRollup(cfg)
	return nil, err
}

func (c *platformStatusRollupCapability) Derive(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]any, error) {
	_, err := platformParseStatusRollup(cfg)
	return nil, err
}

func (c *platformStatusRollupCapability) Timers(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) ([]models.PlatformTimer, error) {
	return nil, nil
}

func (c *platformStatusRollupCapability) OnTransition(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, t *models.WorkflowTransition, cfg datatypes.JSON) error {
	conf, err := platformParseStatusRollup(cfg)
	if err != nil {
		return err
	}
	if t == nil {
		return nil
	}
	fail := func(key string, args ...any) error {
		return platformValidationError(map[string]string{platformStatusRollupErrorKey: i18n.Tf(ctx, key, args...)})
	}

	if conf.ObstacleTypeKey != "" && (t.Code == conf.ObstacleTransition || t.Code == conf.ResumeTransition) {
		open, err := platformOpenObstacles(ctx, read, conf, rec)
		if err != nil {
			return err
		}
		if t.Code == conf.ObstacleTransition && len(open) == 0 {
			return fail("platform_rollup_no_obstacle", rec.Reference)
		}
		if t.Code == conf.ResumeTransition && len(open) > 0 {
			return fail("platform_rollup_open_obstacles", rec.Reference, platformRefs(open))
		}
	}

	if t.Code == conf.DoneTransition {
		work, err := platformChildStates(ctx, read, rec.ID, conf.WorkTypeKey)
		if err != nil {
			return err
		}
		if len(work) == 0 {
			return fail("platform_rollup_no_assignments", rec.Reference)
		}
		var pending []models.PlatformRecord
		for _, w := range work {
			if !platformHas(conf.DoneStates, w.code) {
				pending = append(pending, w.rec)
			}
		}
		if len(pending) > 0 {
			return fail("platform_rollup_assignments_open", rec.Reference, platformRefs(pending))
		}
	}

	for state, codes := range conf.PlanTransitions {
		if !platformHas(codes, t.Code) {
			continue
		}
		plan, code, err := platformActivePlanState(ctx, read, conf.PlanTypeKey, rec.ID)
		if err != nil {
			return fmt.Errorf("status_rollup: %w", err)
		}
		if plan == nil {
			return fail("platform_rollup_no_plan", rec.Reference)
		}
		if code != state {
			key := "platform_rollup_plan_" + state
			if i18n.T(ctx, key) == key {
				key = "platform_rollup_plan_wait"
			}
			return fail(key, plan.Reference)
		}
	}
	return nil
}

type platformPlanVersionConfig struct {
	PlanTypeKey string   `json:"plan_type_key"`
	RedoStates  []string `json:"redo_states"`
}

func platformParsePlanVersion(cfg datatypes.JSON) (platformPlanVersionConfig, error) {
	var out platformPlanVersionConfig
	if len(bytes.TrimSpace(cfg)) == 0 {
		return out, fmt.Errorf("plan_version: config is required (plan_type_key, redo_states)")
	}
	dec := json.NewDecoder(bytes.NewReader(cfg))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("plan_version: bad config: %w", err)
	}
	if strings.TrimSpace(out.PlanTypeKey) == "" || len(out.RedoStates) == 0 {
		return out, fmt.Errorf("plan_version: config needs plan_type_key and redo_states")
	}
	return out, nil
}

type platformPlanVersionCapability struct {
	platformReservesNoKeys
}

func NewPlatformPlanVersionCapability() Capability { return &platformPlanVersionCapability{} }

func (c *platformPlanVersionCapability) Key() string { return PlatformPlanVersionKey }

func (c *platformPlanVersionCapability) ValidateWorkflow(cfg datatypes.JSON, wf *models.Workflow) error {
	_, err := platformParsePlanVersion(cfg)
	return err
}

func (c *platformPlanVersionCapability) OnTransition(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, t *models.WorkflowTransition, cfg datatypes.JSON) error {
	_, err := platformParsePlanVersion(cfg)
	return err
}

func (c *platformPlanVersionCapability) Timers(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) ([]models.PlatformTimer, error) {
	return nil, nil
}

func (c *platformPlanVersionCapability) siblings(ctx context.Context, read PlatformCapabilityReader, conf platformPlanVersionConfig, rec *models.PlatformRecord) ([]models.PlatformRecord, bool, error) {
	if rec.ParentRecordID == nil {
		return nil, false, nil
	}
	plans, err := read.Children(ctx, *rec.ParentRecordID, conf.PlanTypeKey)
	if err != nil {
		return nil, false, fmt.Errorf("plan_version: read plans: %w", err)
	}
	for i := range plans {
		if plans[i].ID == rec.ID {
			return plans, false, nil
		}
	}
	return plans, true, nil
}

func (c *platformPlanVersionCapability) Validate(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]string, error) {
	conf, err := platformParsePlanVersion(cfg)
	if err != nil {
		return nil, err
	}
	plans, isNew, err := c.siblings(ctx, read, conf, rec)
	if err != nil || !isNew {
		return nil, err
	}
	latest := platformActivePlan(plans)
	if latest == nil {
		return nil, nil
	}
	code, err := read.StateCode(ctx, latest.StateID)
	if err != nil {
		return nil, fmt.Errorf("plan_version: read plan state: %w", err)
	}
	if platformHas(conf.RedoStates, code) {
		return nil, nil
	}
	return map[string]string{platformPlanVersionErrorKey: i18n.Tf(ctx, "platform_plan_version_open", latest.Reference)}, nil
}

func platformNumber(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

func (c *platformPlanVersionCapability) Derive(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]any, error) {
	conf, err := platformParsePlanVersion(cfg)
	if err != nil {
		return nil, err
	}
	plans, isNew, err := c.siblings(ctx, read, conf, rec)
	if err != nil || rec.ParentRecordID == nil {
		return nil, err
	}
	latest := platformActivePlan(plans)
	if !isNew {
		return map[string]any{platformPlanActiveField: latest != nil && latest.ID == rec.ID}, nil
	}
	version := 0
	for i := range plans {
		if v := platformNumber(platformFlattenStored(&plans[i])[platformPlanVersionField]); v > version {
			version = v
		}
	}
	if version < len(plans) {
		version = len(plans)
	}
	out := map[string]any{platformPlanVersionField: version + 1, platformPlanActiveField: true}
	if latest != nil {
		out[platformPlanSupersedesField] = latest.ID.String()
	}
	return out, nil
}

func (s *platformTransitionService) AfterCreate(ctx context.Context, rec *models.PlatformRecord, actor *models.User) {
	if rec == nil || actor == nil {
		return
	}
	t, err := s.types.GetByID(ctx, rec.RecordTypeID)
	if err != nil || t == nil {
		log.Printf("platform: record %s: status roll-up after create: read type: %v", rec.Reference, err)
		return
	}
	caps, err := s.caps.resolve(t)
	if err != nil {
		log.Printf("platform: record %s: status roll-up after create: %v", rec.Reference, err)
		return
	}
	for _, c := range caps {
		if c.Key() == PlatformPlanVersionKey {
			s.retireOlderPlans(ctx, c.Config, rec)
		}
	}
	s.refreshCompletion(ctx, rec)
	s.reconcileAncestors(platformWithRollupCause(ctx, rec.Reference, ""), rec, actor)
}

func (s *platformTransitionService) retireOlderPlans(ctx context.Context, cfg datatypes.JSON, rec *models.PlatformRecord) {
	conf, err := platformParsePlanVersion(cfg)
	if err != nil || rec.ParentRecordID == nil {
		return
	}
	read := platformNewCapabilityReader(s.records, s.types)
	plans, err := read.Children(ctx, *rec.ParentRecordID, conf.PlanTypeKey)
	if err != nil {
		log.Printf("platform: record %s: plan versions: %v", rec.Reference, err)
		return
	}
	for i := range plans {
		if plans[i].ID == rec.ID || platformFlattenStored(&plans[i])[platformPlanActiveField] == false {
			continue
		}
		fresh, err := s.records.GetByID(ctx, plans[i].ID, plans[i].RecordTypeID)
		if err != nil || fresh == nil {
			log.Printf("platform: record %s: plan versions: read %s: %v", rec.Reference, plans[i].Reference, err)
			continue
		}
		if errs := platformApplyValues(fresh, map[string]any{platformPlanActiveField: false}); len(errs) > 0 {
			log.Printf("platform: record %s: plan versions: %v", rec.Reference, errs)
			continue
		}
		if err := s.records.Update(ctx, fresh); err != nil {
			log.Printf("platform: record %s: plan versions: retire %s: %v", rec.Reference, fresh.Reference, err)
		}
	}
}

func (s *platformTransitionService) rollupAfterTransition(ctx context.Context, recType *models.PlatformRecordType, caps []PlatformEnabledCapability, rec *models.PlatformRecord, t *models.WorkflowTransition, actor *models.User, comment string) {
	if rec == nil || t == nil || actor == nil {
		return
	}
	if platformRollupDepth(ctx) >= platformRollupMaxDepth {
		log.Printf("platform: record %s: status roll-up stopped at depth %d", rec.Reference, platformRollupDepth(ctx))
		return
	}
	if !platformIsSystemRun(ctx) {
		ctx = platformWithRollupCause(ctx, rec.Reference, comment)
	}
	s.refreshCompletion(ctx, rec)
	if conf, ok := platformStatusRollupOf(caps); ok && !platformIsSystemRun(ctx) &&
		conf.ChildReopenTransition != "" && t.Code == conf.ReopenTransition {
		s.reopenFailedWork(ctx, conf, rec, actor, comment)
	}
	s.reconcileAncestors(ctx, rec, actor)
}

func (s *platformTransitionService) reopenFailedWork(ctx context.Context, conf platformStatusRollupConfig, rec *models.PlatformRecord, actor *models.User, comment string) {
	read := platformNewCapabilityReader(s.records, s.types)
	work, err := platformChildStates(ctx, read, rec.ID, conf.WorkTypeKey)
	if err != nil {
		log.Printf("platform: record %s: reopen assignments: %v", rec.Reference, err)
		return
	}
	note := fmt.Sprintf("Reopened because closure of %s was rejected.", rec.Reference)
	if c := strings.TrimSpace(comment); c != "" {
		note += " " + c
	}
	for i := range work {
		if !platformHas(conf.ReopenStates, work[i].code) {
			continue
		}
		child := work[i].rec
		if _, err := s.runSystem(ctx, &child, conf.ChildReopenTransition, actor, note); err != nil {
			log.Printf("platform: record %s: reopen %s: %v", rec.Reference, child.Reference, err)
		}
	}
}

func (s *platformTransitionService) reconcileAncestors(ctx context.Context, rec *models.PlatformRecord, actor *models.User) {
	child := rec
	for depth := 0; depth < platformRollupMaxAncestor && child.ParentRecordID != nil; depth++ {
		parent, err := s.loadRecord(ctx, *child.ParentRecordID)
		if err != nil || parent == nil {
			if err != nil {
				log.Printf("platform: record %s: status roll-up: read parent: %v", child.Reference, err)
			}
			return
		}
		if s.reconcile(ctx, parent, actor) {
			return
		}
		child = parent
	}
}

func (s *platformTransitionService) loadRecord(ctx context.Context, id uuid.UUID) (*models.PlatformRecord, error) {
	var out *models.PlatformRecord
	err := s.records.Transaction(ctx, func(r repository.PlatformRecordRepository, _ repository.PlatformRecordTypeRepository, _ repository.PlatformTimerRepository) error {
		rec, err := r.GetAnyByID(ctx, id)
		out = rec
		return err
	})
	return out, err
}

type platformRollupMove struct {
	code   string
	reason string
}

func (s *platformTransitionService) rollupMoves(ctx context.Context, read PlatformCapabilityReader, conf platformStatusRollupConfig, rec *models.PlatformRecord) ([]platformRollupMove, error) {
	var moves []platformRollupMove
	if conf.ObstacleTypeKey != "" {
		open, err := platformOpenObstacles(ctx, read, conf, rec)
		if err != nil {
			return nil, err
		}
		if len(open) > 0 && conf.ObstacleTransition != "" {
			moves = append(moves, platformRollupMove{conf.ObstacleTransition, "an obstacle is open (" + platformRefs(open) + ")"})
		}
		if len(open) == 0 && conf.ResumeTransition != "" {
			moves = append(moves, platformRollupMove{conf.ResumeTransition, "every obstacle is closed"})
		}
	}
	if conf.PlanTypeKey != "" && len(conf.PlanTransitions) > 0 {
		plan, code, err := platformActivePlanState(ctx, read, conf.PlanTypeKey, rec.ID)
		if err != nil {
			return nil, fmt.Errorf("status_rollup: %w", err)
		}
		if plan != nil {
			for _, tc := range conf.PlanTransitions[code] {
				moves = append(moves, platformRollupMove{tc, fmt.Sprintf("plan %s was %s", plan.Reference, code)})
			}
		}
	}
	if conf.WorkTypeKey != "" {
		work, err := platformChildStates(ctx, read, rec.ID, conf.WorkTypeKey)
		if err != nil {
			return nil, err
		}
		started, reopened := false, false
		for _, w := range work {
			if platformHas(conf.StartStates, w.code) {
				started = true
			}
			if len(conf.DoneStates) > 0 && !platformHas(conf.DoneStates, w.code) {
				reopened = true
			}
		}
		if started {
			for _, tc := range conf.StartTransitions {
				moves = append(moves, platformRollupMove{tc, "an assignment is active"})
			}
		}
		if reopened && conf.ReopenTransition != "" {
			moves = append(moves, platformRollupMove{conf.ReopenTransition, "an assignment was reopened"})
		}
		if !reopened && len(work) > 0 && conf.DoneTransition != "" {
			moves = append(moves, platformRollupMove{conf.DoneTransition, "every assignment is completed"})
		}
	}
	return moves, nil
}

func (s *platformTransitionService) reconcile(ctx context.Context, rec *models.PlatformRecord, actor *models.User) bool {
	t, err := s.types.GetByID(ctx, rec.RecordTypeID)
	if err != nil || t == nil {
		return false
	}
	caps, err := s.caps.resolve(t)
	if err != nil {
		log.Printf("platform: record %s: status roll-up: %v", rec.Reference, err)
		return false
	}
	conf, ok := platformStatusRollupOf(caps)
	if !ok {
		return false
	}
	read := platformNewCapabilityReader(s.records, s.types)
	moved := false
	for step := 0; step < platformRollupMaxSteps; step++ {
		moves, err := s.rollupMoves(ctx, read, conf, rec)
		if err != nil {
			log.Printf("platform: record %s: status roll-up: %v", rec.Reference, err)
			return moved
		}
		ran := false
		for _, m := range moves {
			tr, err := s.transitionFrom(ctx, rec, m.code)
			if err != nil || tr == nil {
				continue
			}
			updated, err := s.Execute(platformWithSystemRun(ctx), rec, tr.ID, actor, models.PlatformTransitionInput{Comment: platformRollupNote(ctx, m.reason)})
			if err != nil {
				log.Printf("platform: record %s: status roll-up %q not applied: %v", rec.Reference, m.code, err)
				continue
			}
			rec, ran, moved = updated, true, true
			break
		}
		if !ran {
			break
		}
	}
	return moved
}

func (s *platformTransitionService) transitionFrom(ctx context.Context, rec *models.PlatformRecord, code string) (*models.WorkflowTransition, error) {
	if rec.StateID == nil {
		return nil, nil
	}
	wf, err := ResolveWorkflowForType(ctx, rec.RecordTypeID, s.workflows)
	if err != nil {
		return nil, err
	}
	for i := range wf.Transitions {
		tr := wf.Transitions[i]
		if tr.IsActive && tr.Code == code && tr.FromStateID == *rec.StateID {
			return &tr, nil
		}
	}
	return nil, nil
}

func (s *platformTransitionService) runSystem(ctx context.Context, rec *models.PlatformRecord, code string, actor *models.User, comment string) (*models.PlatformRecord, error) {
	tr, err := s.transitionFrom(ctx, rec, code)
	if err != nil {
		return nil, err
	}
	if tr == nil {
		return nil, fmt.Errorf("no %q transition out of the current state", code)
	}
	return s.Execute(platformWithSystemRun(ctx), rec, tr.ID, actor, models.PlatformTransitionInput{Comment: comment})
}
