package services

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
)

// platformSLATimers records what ScheduleStateSLA scheduled. Everything else on the
// interface is left to the embedded nil value: a call to it would panic, which
// is the right answer to "the SLA code touched something it should not".
type platformSLATimers struct {
	repository.PlatformTimerRepository
	scheduled   []models.PlatformTimer
	cancelled   []string
	scheduleErr error
}

func (f *platformSLATimers) Schedule(_ context.Context, t *models.PlatformTimer) error {
	if f.scheduleErr != nil {
		return f.scheduleErr
	}
	f.scheduled = append(f.scheduled, *t)
	return nil
}

func (f *platformSLATimers) CancelForRecordByCapability(_ context.Context, _ uuid.UUID, key string) error {
	f.cancelled = append(f.cancelled, key)
	return nil
}

var platformSLAEpoch = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

func platformSLAFreezeClock(t *testing.T) {
	t.Helper()
	prev := platformSLANow
	platformSLANow = func() time.Time { return platformSLAEpoch }
	t.Cleanup(func() { platformSLANow = prev })
}

func platformSLAInt(n int) *int { return &n }

func platformSLARecord() *models.PlatformRecord {
	return &models.PlatformRecord{ID: uuid.New(), RecordTypeID: uuid.New()}
}

// platformSLAState builds a state whose SLA is sla in unit, escalating through a
// policy with the given step delays (hours, as the model defines them).
func platformSLAState(sla *int, unit string, delays ...int) *models.WorkflowState {
	policy := &models.EscalationPolicy{ID: uuid.New(), IsActive: true}
	for i, d := range delays {
		policy.Steps = append(policy.Steps, models.EscalationPolicyStep{ID: uuid.New(), PolicyID: policy.ID, StepOrder: i + 1, DelayHours: d})
	}
	return &models.WorkflowState{ID: uuid.New(), SLAHours: sla, SLAUnit: unit, EscalationPolicyID: &policy.ID, EscalationPolicy: policy}
}

func TestScheduleStateSLAConvertsUnits(t *testing.T) {
	platformSLAFreezeClock(t)
	// SLAHours = 3 with SLAUnit = "days" is 72h, not 3h: the field name lies.
	cases := []struct {
		unit string
		want time.Duration
	}{
		{"minutes", 3 * time.Minute},
		{"hours", 3 * time.Hour},
		{"days", 72 * time.Hour},
		{"months", 3 * 30 * 24 * time.Hour},
		{"", 3 * time.Hour}, // the model's default unit is hours
	}
	for _, tc := range cases {
		t.Run(tc.unit, func(t *testing.T) {
			timers := &platformSLATimers{}
			if err := ScheduleStateSLA(context.Background(), platformSLARecord(), platformSLAState(platformSLAInt(3), tc.unit, 0), timers); err != nil {
				t.Fatalf("ScheduleStateSLA: %v", err)
			}
			if len(timers.scheduled) != 1 {
				t.Fatalf("scheduled %d timers, want 1", len(timers.scheduled))
			}
			if got := timers.scheduled[0].FireAt.Sub(platformSLAEpoch); got != tc.want {
				t.Errorf("fires %v after entry, want %v", got, tc.want)
			}
		})
	}
}

// DelayHours really is hours and has no unit: it is added to the SLA as hours
// whatever the state's SLAUnit is. Sub-hour escalation is not expressible.
func TestScheduleStateSLAStepDelayIsHoursNotTheStatesUnit(t *testing.T) {
	platformSLAFreezeClock(t)
	timers := &platformSLATimers{}
	state := platformSLAState(platformSLAInt(3), "days", 24)
	if err := ScheduleStateSLA(context.Background(), platformSLARecord(), state, timers); err != nil {
		t.Fatalf("ScheduleStateSLA: %v", err)
	}
	if got, want := timers.scheduled[0].FireAt.Sub(platformSLAEpoch), (72+24)*time.Hour; got != want {
		t.Errorf("fires %v after entry, want %v (3 days + 24 hours)", got, want)
	}
}

func TestScheduleStateSLATreatsNilAndZeroAsNoSLA(t *testing.T) {
	platformSLAFreezeClock(t)
	for name, sla := range map[string]*int{"nil": nil, "zero": platformSLAInt(0)} {
		for _, unit := range []string{"hours", "days"} {
			t.Run(name+"/"+unit, func(t *testing.T) {
				timers := &platformSLATimers{}
				if err := ScheduleStateSLA(context.Background(), platformSLARecord(), platformSLAState(sla, unit, 0, 24), timers); err != nil {
					t.Fatalf("ScheduleStateSLA: %v", err)
				}
				if len(timers.scheduled) != 0 {
					t.Errorf("scheduled %d timers for a state with no SLA, want 0 (a zero deadline fires at once)", len(timers.scheduled))
				}
			})
		}
	}
}

func TestScheduleStateSLASchedulesNothingWithoutAnActivePolicy(t *testing.T) {
	platformSLAFreezeClock(t)
	inactive := platformSLAState(platformSLAInt(3), "days", 0)
	inactive.EscalationPolicy.IsActive = false
	noPolicy := &models.WorkflowState{ID: uuid.New(), SLAHours: platformSLAInt(3), SLAUnit: "days"}
	noSteps := platformSLAState(platformSLAInt(3), "days")
	for name, st := range map[string]*models.WorkflowState{"inactive policy": inactive, "no policy": noPolicy, "no steps": noSteps} {
		timers := &platformSLATimers{}
		if err := ScheduleStateSLA(context.Background(), platformSLARecord(), st, timers); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(timers.scheduled) != 0 {
			t.Errorf("%s: scheduled %d timers, want 0", name, len(timers.scheduled))
		}
	}
}

// A policy that is referenced but was not loaded must not read as "no
// policy": that would drop the escalation without a word.
func TestScheduleStateSLAErrorsWhenThePolicyWasNotLoaded(t *testing.T) {
	state := platformSLAState(platformSLAInt(3), "days", 0)
	state.EscalationPolicy = nil
	if err := ScheduleStateSLA(context.Background(), platformSLARecord(), state, &platformSLATimers{}); err == nil {
		t.Fatal("ScheduleStateSLA accepted a state whose escalation policy is referenced but not loaded")
	}
}

func TestScheduleStateSLARejectsDuplicateStepOrders(t *testing.T) {
	state := platformSLAState(platformSLAInt(3), "days", 0, 24)
	state.EscalationPolicy.Steps[1].StepOrder = state.EscalationPolicy.Steps[0].StepOrder
	timers := &platformSLATimers{}
	if err := ScheduleStateSLA(context.Background(), platformSLARecord(), state, timers); err == nil {
		t.Fatal("two steps with one step_order were accepted; the second would be dropped as a duplicate event")
	}
	if len(timers.scheduled) != 0 {
		t.Errorf("scheduled %d timers before rejecting, want 0", len(timers.scheduled))
	}
}

func TestScheduleStateSLAPropagatesAScheduleFailure(t *testing.T) {
	timers := &platformSLATimers{scheduleErr: errors.New("db down")}
	if err := ScheduleStateSLA(context.Background(), platformSLARecord(), platformSLAState(platformSLAInt(3), "days", 0), timers); err == nil {
		t.Fatal("a failed Schedule was swallowed; the transition would commit with no SLA clock")
	}
}

func TestEscalationLadderStepsInOrder(t *testing.T) {
	platformSLAFreezeClock(t)
	// EO-DIR: a 3-day SLA, then escalations at 7 and 14 days. DelayHours counts
	// from the breach, so the steps' delays are 0, 4 days and 11 days.
	state := platformSLAState(platformSLAInt(3), "days", 11*24, 0, 4*24)
	// Configured out of order: StepOrder, not slice position, defines the ladder.
	steps := state.EscalationPolicy.Steps
	steps[0].StepOrder, steps[1].StepOrder, steps[2].StepOrder = 3, 1, 2

	timers := &platformSLATimers{}
	rec := platformSLARecord()
	if err := ScheduleStateSLA(context.Background(), rec, state, timers); err != nil {
		t.Fatalf("ScheduleStateSLA: %v", err)
	}
	if len(timers.scheduled) != 3 {
		t.Fatalf("scheduled %d timers, want 3", len(timers.scheduled))
	}
	wantDays := []int{3, 7, 14}
	for i, tm := range timers.scheduled {
		if got, want := tm.FireAt.Sub(platformSLAEpoch), time.Duration(wantDays[i])*24*time.Hour; got != want {
			t.Errorf("step %d fires %v after entry, want %v", i+1, got, want)
		}
		if tm.RecordID != rec.ID || tm.RecordTypeID != rec.RecordTypeID || tm.CapabilityKey != PlatformEscalationCapabilityKey {
			t.Errorf("step %d timer = %+v, want this record's %q timer", i+1, tm, PlatformEscalationCapabilityKey)
		}
		var p platformEscalationPayload
		if err := json.Unmarshal(tm.Payload, &p); err != nil {
			t.Fatalf("payload: %v", err)
		}
		if p.StepIndex != i+1 || p.StateID != state.ID || p.PolicyID != state.EscalationPolicy.ID {
			t.Errorf("step %d payload = %+v, want step_index %d of this state and policy", i+1, p, i+1)
		}
	}
}

// ── the handler ─────────────────────────────────────────────────────────────

type platformFakeEventStore struct {
	repository.PlatformEscalationEventRepository
	mu     sync.Mutex
	events []models.PlatformEscalationEvent
	err    error
}

func (f *platformFakeEventStore) Record(_ context.Context, ev *models.PlatformEscalationEvent) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return false, f.err
	}
	// The real store's unique key.
	for _, e := range f.events {
		if e.RecordID == ev.RecordID && e.StateID == ev.StateID && e.PolicyID == ev.PolicyID &&
			e.StepIndex == ev.StepIndex && e.BreachedAt.Equal(ev.BreachedAt) {
			return false, nil
		}
	}
	f.events = append(f.events, *ev)
	return true, nil
}

type platformFakeRecordLookup struct {
	repository.PlatformRecordRepository
	rec *models.PlatformRecord
}

func (f *platformFakeRecordLookup) GetAnyByID(context.Context, uuid.UUID) (*models.PlatformRecord, error) {
	return f.rec, nil
}

// platformSLAScheduledFor schedules a state's ladder and returns its timers, as the
// monitor would hand them to the handler.
func platformSLAScheduledFor(t *testing.T, rec *models.PlatformRecord, state *models.WorkflowState) []models.PlatformTimer {
	t.Helper()
	timers := &platformSLATimers{}
	if err := ScheduleStateSLA(context.Background(), rec, state, timers); err != nil {
		t.Fatalf("ScheduleStateSLA: %v", err)
	}
	return timers.scheduled
}

func TestEscalationEventIsRecordedOncePerStep(t *testing.T) {
	platformSLAFreezeClock(t)
	state := platformSLAState(platformSLAInt(3), "days", 0, 96, 264)
	rec := platformSLARecord()
	rec.StateID = &state.ID
	due := platformSLAScheduledFor(t, rec, state)

	store := &platformFakeEventStore{}
	handle := NewPlatformEscalationHandler(store, &platformFakeRecordLookup{rec: rec})

	// Re-running the sweep: the monitor delivers at least once, so every timer
	// is handled twice here, and again after a lease expiry.
	for pass := 0; pass < 3; pass++ {
		for _, tm := range due {
			if err := handle(context.Background(), tm); err != nil {
				t.Fatalf("pass %d: %v", pass, err)
			}
		}
	}
	if len(store.events) != 3 {
		t.Fatalf("recorded %d events after re-running the sweep, want 3 (one per step)", len(store.events))
	}
	for i, ev := range store.events {
		if ev.StepIndex != i+1 || ev.RecordID != rec.ID || ev.StateID != state.ID || ev.PolicyID != state.EscalationPolicy.ID {
			t.Errorf("event %d = %+v", i, ev)
		}
		if !ev.BreachedAt.Equal(due[i].FireAt) {
			t.Errorf("event %d breached_at = %v, want the timer's fire_at %v", i, ev.BreachedAt, due[i].FireAt)
		}
		if ev.NotifiedAt != nil {
			t.Errorf("event %d has notified_at set: notification belongs to the action executor", i)
		}
	}
}

func TestEscalationHandlerIgnoresARecordThatHasMovedOn(t *testing.T) {
	platformSLAFreezeClock(t)
	state := platformSLAState(platformSLAInt(3), "days", 0)
	rec := platformSLARecord()
	elsewhere := uuid.New()
	rec.StateID = &elsewhere // the transition's cancel lost the race with an in-flight claim
	due := platformSLAScheduledFor(t, rec, state)

	store := &platformFakeEventStore{}
	if err := NewPlatformEscalationHandler(store, &platformFakeRecordLookup{rec: rec})(context.Background(), due[0]); err != nil {
		t.Fatalf("handler: %v", err)
	}
	if len(store.events) != 0 {
		t.Errorf("recorded %d breaches for a record that left the state, want 0", len(store.events))
	}
}

func TestEscalationHandlerReportsAGoneRecord(t *testing.T) {
	platformSLAFreezeClock(t)
	state := platformSLAState(platformSLAInt(3), "days", 0)
	due := platformSLAScheduledFor(t, platformSLARecord(), state)
	err := NewPlatformEscalationHandler(&platformFakeEventStore{}, &platformFakeRecordLookup{rec: nil})(context.Background(), due[0])
	if !errors.Is(err, ErrPlatformTimerRecordGone) {
		t.Errorf("handler error = %v, want ErrPlatformTimerRecordGone so the monitor cancels the record's timers", err)
	}
}

func TestEscalationHandlerSurfacesAStoreFailure(t *testing.T) {
	platformSLAFreezeClock(t)
	state := platformSLAState(platformSLAInt(3), "days", 0)
	rec := platformSLARecord()
	rec.StateID = &state.ID
	due := platformSLAScheduledFor(t, rec, state)
	err := NewPlatformEscalationHandler(&platformFakeEventStore{err: errors.New("db down")}, &platformFakeRecordLookup{rec: rec})(context.Background(), due[0])
	if err == nil {
		t.Error("a failed event write was swallowed; the timer would be marked fired with no breach recorded")
	}
}

func TestEscalationHandlerRejectsAForeignTimer(t *testing.T) {
	tm := models.PlatformTimer{CapabilityKey: "reminder", Payload: []byte(`{}`)}
	if err := NewPlatformEscalationHandler(&platformFakeEventStore{}, &platformFakeRecordLookup{})(context.Background(), tm); err == nil {
		t.Error("handler accepted a timer that is not an escalation timer")
	}
}

// ── wiring into the transition ──────────────────────────────────────────────

type platformFakePolicies struct {
	repository.EscalationPolicyRepository
	policy *models.EscalationPolicy
	err    error
	loads  int
}

func (f *platformFakePolicies) FindByID(context.Context, uuid.UUID) (*models.EscalationPolicy, error) {
	f.loads++
	return f.policy, f.err
}

// platformSLAWiredFixture is the transition fixture with SLA clocks switched on: the
// "review" state has a 3-day SLA and a three-step policy.
func platformSLAWiredFixture(t *testing.T) (*platformTxFixture, *platformSLAStatefulTimers, *platformFakePolicies) {
	t.Helper()
	platformSLAFreezeClock(t)
	f := platformNewTxFixture(t)
	timers := &platformSLAStatefulTimers{}
	f.records.txTimers = timers
	sla := platformSLAState(platformSLAInt(3), "days", 0, 96, 264)
	policies := &platformFakePolicies{policy: sla.EscalationPolicy}
	for i := range f.workflows.wf.States {
		st := &f.workflows.wf.States[i]
		if st.ID == f.review.ID || st.ID == f.closed.ID {
			st.SLAHours, st.SLAUnit, st.EscalationPolicyID = sla.SLAHours, sla.SLAUnit, sla.EscalationPolicyID
		}
	}
	f.svc = NewPlatformTransitionServiceWithSLA(f.records, f.types, f.workflows, f.actions, policies)
	return f, timers, policies
}

func TestTransitionStartsTheEnteredStatesSLAClockOnTheTransactionHandle(t *testing.T) {
	f, timers, _ := platformSLAWiredFixture(t)
	// draft -> review: put the record in draft first.
	f.rec.StateID = &f.draft.ID
	if _, err := f.run("submit", f.actor, models.PlatformTransitionInput{Values: map[string]any{"he_reason": "r", "priority": "p"}}); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if len(timers.timers) != 3 {
		t.Fatalf("scheduled %d timers entering a state with a three-step ladder, want 3", len(timers.timers))
	}
	for _, tm := range timers.timers {
		if tm.RecordID != f.rec.ID {
			t.Errorf("timer for record %s, want %s", tm.RecordID, f.rec.ID)
		}
	}
	if len(timers.cancelCalls) != 1 || timers.cancelCalls[0] != PlatformEscalationCapabilityKey {
		t.Errorf("cancelled = %v, want the previous state's escalation timers only", timers.cancelCalls)
	}
	// Order matters: cancel-then-schedule leaves the new state's clock running;
	// schedule-then-cancel would destroy the timers just scheduled.
	if got := len(timers.pending()); got != 3 {
		t.Errorf("%d timers pending after the transition, want the entered state's 3", got)
	}
}

func TestTransitionOutOfASLAStateCancelsItsClockAndStartsNone(t *testing.T) {
	f, timers, _ := platformSLAWiredFixture(t)
	// review -> escalated: leaves the SLA state for one with no SLA.
	if _, err := f.run("raise", f.actor, models.PlatformTransitionInput{}); err != nil {
		t.Fatalf("raise: %v", err)
	}
	if len(timers.timers) != 0 {
		t.Errorf("scheduled %d timers entering a state with no SLA, want 0", len(timers.timers))
	}
	if len(timers.cancelCalls) != 1 {
		t.Errorf("cancelled %d times, want 1: leaving the state ends its clock", len(timers.cancelCalls))
	}
}

func TestTransitionIntoATerminalStateStartsNoClock(t *testing.T) {
	f, timers, policies := platformSLAWiredFixture(t)
	if _, err := f.run("close", f.actor, models.PlatformTransitionInput{Values: map[string]any{"closure_note": "done"}}); err != nil {
		t.Fatalf("close: %v", err)
	}
	if len(timers.timers) != 0 || policies.loads != 0 {
		t.Errorf("closing scheduled %d timers (policy loads %d), want none: a closed record does not escalate", len(timers.timers), policies.loads)
	}
}

func TestTransitionFailureLeavesTheSLAClockAlone(t *testing.T) {
	f, timers, _ := platformSLAWiredFixture(t)
	f.rec.StateID = &f.draft.ID
	// closure_note is required at closed, and the record is in the wrong state
	// for "close" anyway: any refusal must come before a timer is touched.
	if _, err := f.run("close", f.actor, models.PlatformTransitionInput{}); err == nil {
		t.Fatal("close from draft succeeded")
	}
	if len(timers.timers) != 0 || len(timers.cancelCalls) != 0 {
		t.Errorf("a refused transition touched timers: scheduled %d, cancelled %d", len(timers.timers), len(timers.cancelCalls))
	}
}

func TestTransitionFailsWhenTheSLAClockCannotBeScheduled(t *testing.T) {
	f, timers, _ := platformSLAWiredFixture(t)
	f.rec.StateID = &f.draft.ID
	timers.scheduleErr = errors.New("db down")
	if _, err := f.run("submit", f.actor, models.PlatformTransitionInput{Values: map[string]any{"he_reason": "r", "priority": "p"}}); err == nil {
		t.Fatal("transition committed without its SLA clock")
	}
	if f.records.committed {
		t.Error("the transaction committed")
	}
}

func TestTransitionWithoutSLAWiringTouchesNoTimers(t *testing.T) {
	// txTimers is nil: touching it would panic. That also relies on this
	// fixture's record type enabling no capabilities, since each one cancels
	// its timers on every transition.
	f := platformNewTxFixture(t)
	if _, err := f.run("raise", f.actor, models.PlatformTransitionInput{}); err != nil {
		t.Fatalf("raise: %v", err)
	}
}

func TestTransitionSkipsAMissingPolicyInsteadOfBlockingTheMove(t *testing.T) {
	f, timers, policies := platformSLAWiredFixture(t)
	f.rec.StateID = &f.draft.ID
	policies.policy, policies.err = nil, gorm.ErrRecordNotFound
	if _, err := f.run("submit", f.actor, models.PlatformTransitionInput{Values: map[string]any{"he_reason": "r", "priority": "p"}}); err != nil {
		t.Fatalf("a deleted policy blocked the transition: %v", err)
	}
	if len(timers.timers) != 0 {
		t.Errorf("scheduled %d timers from a policy that does not exist", len(timers.timers))
	}
}

// ── creation starts the initial state's clock ──────────────────────────────

// platformSLAStatefulTimers keeps each timer's status, so a create and a later
// transition can share one and the test can ask what is still pending.
type platformSLAStatefulTimers struct {
	repository.PlatformTimerRepository
	timers      []models.PlatformTimer
	cancelCalls []string
	scheduleErr error
}

func (f *platformSLAStatefulTimers) Schedule(_ context.Context, t *models.PlatformTimer) error {
	if f.scheduleErr != nil {
		return f.scheduleErr
	}
	c := *t
	c.Status = models.PlatformTimerPending
	f.timers = append(f.timers, c)
	return nil
}

func (f *platformSLAStatefulTimers) CancelForRecordByCapability(_ context.Context, id uuid.UUID, key string) error {
	f.cancelCalls = append(f.cancelCalls, key)
	for i := range f.timers {
		if f.timers[i].RecordID == id && f.timers[i].CapabilityKey == key && f.timers[i].Status == models.PlatformTimerPending {
			f.timers[i].Status = models.PlatformTimerCancelled
		}
	}
	return nil
}

func (f *platformSLAStatefulTimers) pending() []models.PlatformTimer {
	var out []models.PlatformTimer
	for _, t := range f.timers {
		if t.Status == models.PlatformTimerPending {
			out = append(out, t)
		}
	}
	return out
}

// platformSLACreateFixture is the record-service fixture whose initial state carries
// the given SLA and a three-step ladder (delays 0, 96, 264 hours).
func platformSLACreateFixture(t *testing.T, sla *int, unit string) (*platformSvcFixture, *platformSLAStatefulTimers, *platformFakePolicies) {
	t.Helper()
	platformSLAFreezeClock(t)
	f := platformNewSvcFixture(t)
	timers := &platformSLAStatefulTimers{}
	f.records.txTimers = timers
	st := platformSLAState(sla, unit, 0, 96, 264)
	policies := &platformFakePolicies{policy: st.EscalationPolicy}
	s := &f.workflows.workflows[0].States[0]
	s.SLAHours, s.SLAUnit, s.EscalationPolicyID = st.SLAHours, st.SLAUnit, st.EscalationPolicyID
	f.svc = NewPlatformRecordServiceWithSLA(f.records, f.types, f.sequences, f.workflows, policies)
	return f, timers, policies
}

func platformSLACreate(f *platformSvcFixture) (*models.PlatformRecord, error) {
	return f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
		RecordTypeID: f.recordType.ID,
		Values:       map[string]any{"subject_ar": "توجيه"},
	}, f.actor)
}

func TestCreateStartsTheInitialStatesSLAClock(t *testing.T) {
	cases := []struct {
		unit string
		sla  int
		want time.Duration
	}{
		{"minutes", 3, 3 * time.Minute},
		{"hours", 3, 3 * time.Hour},
		{"days", 3, 72 * time.Hour},
		{"months", 1, 30 * 24 * time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.unit, func(t *testing.T) {
			f, timers, _ := platformSLACreateFixture(t, platformSLAInt(tc.sla), tc.unit)
			rec, err := platformSLACreate(f)
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			if len(timers.timers) != 3 {
				t.Fatalf("scheduled %d timers at creation, want 3", len(timers.timers))
			}
			for i, tm := range timers.timers {
				if tm.RecordID != rec.ID || tm.RecordTypeID != rec.RecordTypeID {
					t.Errorf("timer %d is for %s/%s, want the created record", i, tm.RecordID, tm.RecordTypeID)
				}
				delay := []time.Duration{0, 96 * time.Hour, 264 * time.Hour}[i]
				if got := tm.FireAt.Sub(platformSLAEpoch); got != tc.want+delay {
					t.Errorf("timer %d fires %v after creation, want %v", i, got, tc.want+delay)
				}
			}
		})
	}
}

func TestCreateWithNilOrZeroSLAOrNoneSchedulesNothing(t *testing.T) {
	for name, sla := range map[string]*int{"nil": nil, "zero": platformSLAInt(0)} {
		t.Run(name, func(t *testing.T) {
			f, timers, policies := platformSLACreateFixture(t, sla, "days")
			if _, err := platformSLACreate(f); err != nil {
				t.Fatalf("create: %v", err)
			}
			if len(timers.timers) != 0 || policies.loads != 0 {
				t.Errorf("scheduled %d timers (policy loads %d) for a state with no SLA, want none", len(timers.timers), policies.loads)
			}
		})
	}
	t.Run("no policy", func(t *testing.T) {
		f, timers, _ := platformSLACreateFixture(t, platformSLAInt(3), "days")
		f.workflows.workflows[0].States[0].EscalationPolicyID = nil
		if _, err := platformSLACreate(f); err != nil {
			t.Fatalf("create: %v", err)
		}
		if len(timers.timers) != 0 {
			t.Errorf("scheduled %d timers with no policy, want 0", len(timers.timers))
		}
	})
}

func TestCreateWithoutSLAWiringTouchesNoTimers(t *testing.T) {
	f := platformNewSvcFixture(t) // txTimers is nil: touching it would panic
	if _, err := platformSLACreate(f); err != nil {
		t.Fatalf("create: %v", err)
	}
}

func TestCreateLeavesNoTimerWhenTheCreateFails(t *testing.T) {
	f, timers, _ := platformSLACreateFixture(t, platformSLAInt(3), "days")
	f.records.historyErr = errors.New("db down")
	if _, err := platformSLACreate(f); err == nil {
		t.Fatal("create succeeded despite a failed history write")
	}
	if len(timers.timers) != 0 {
		t.Errorf("a failed create scheduled %d timers", len(timers.timers))
	}
}

func TestCreateFailsWhenTheSLAClockCannotBeScheduled(t *testing.T) {
	f, _, _ := platformSLACreateFixture(t, platformSLAInt(3), "days")
	f.records.txTimers = &platformSLATimers{scheduleErr: errors.New("db down")}
	if _, err := platformSLACreate(f); err == nil {
		t.Fatal("a record was created without its SLA clock")
	}
}

// The first timers belong to the initial state; leaving it must cancel them.
func TestTransitionOutOfTheInitialStateCancelsTheClockCreationStarted(t *testing.T) {
	cf, timers, _ := platformSLACreateFixture(t, platformSLAInt(3), "days")
	created, err := platformSLACreate(cf)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := len(timers.pending()); got != 3 {
		t.Fatalf("pending after create = %d, want 3", got)
	}

	// Move the same record out of draft, through the transition service, onto
	// the same timer store.
	tf := platformNewTxFixture(t)
	tf.records.txTimers = timers
	tf.svc = NewPlatformTransitionServiceWithSLA(tf.records, tf.types, tf.workflows, tf.actions, &platformFakePolicies{})
	tf.rec.ID, tf.rec.StateID = created.ID, &tf.draft.ID
	tf.records.stored[tf.rec.ID] = tf.rec
	if _, err := tf.run("submit", tf.actor, models.PlatformTransitionInput{Values: map[string]any{"he_reason": "r", "priority": "p"}}); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if got := len(timers.pending()); got != 0 {
		t.Errorf("%d creation timers still pending after the record left its initial state, want 0", got)
	}
	for _, tm := range timers.timers {
		if tm.Status != models.PlatformTimerCancelled {
			t.Errorf("timer status = %q, want cancelled", tm.Status)
		}
	}
}

func TestScheduleStateSLASchedulesNothingForATerminalState(t *testing.T) {
	platformSLAFreezeClock(t)
	state := platformSLAState(platformSLAInt(3), "days", 0, 96)
	state.StateType = "terminal"
	timers := &platformSLATimers{}
	if err := ScheduleStateSLA(context.Background(), platformSLARecord(), state, timers); err != nil {
		t.Fatalf("ScheduleStateSLA: %v", err)
	}
	if len(timers.scheduled) != 0 {
		t.Errorf("scheduled %d timers on a terminal state, want 0", len(timers.scheduled))
	}
}
