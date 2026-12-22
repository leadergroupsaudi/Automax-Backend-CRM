package services

import (
	"context"
	"errors"
	"testing"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// platformWireCap records which hooks the pipelines call and with what.
type platformWireCap struct {
	Capability
	validateCalls, transitionCalls, deriveCalls int
	validateErrs                                map[string]string
	transitionErr                               error
	derived                                     map[string]any
	actorSeen                                   *models.User
	transitionSeen                              string
	valuesSeenByValidate                        string
}

func (c *platformWireCap) Key() string { return "platform_wire" }

func (c *platformWireCap) ReservedKeys(datatypes.JSON) ([]string, error) { return nil, nil }

func (c *platformWireCap) ValidateWorkflow(datatypes.JSON, *models.Workflow) error { return nil }

func (c *platformWireCap) Validate(_ context.Context, _ PlatformCapabilityReader, rec *models.PlatformRecord, _ datatypes.JSON) (map[string]string, error) {
	c.validateCalls++
	c.valuesSeenByValidate = string(rec.Values)
	return c.validateErrs, nil
}

// Timers declares none. The transition bridge still cancels the capability's
// timers on every transition, so the fixture needs a timer handle.
func (c *platformWireCap) Timers(context.Context, PlatformCapabilityReader, *models.PlatformRecord, datatypes.JSON) ([]models.PlatformTimer, error) {
	return nil, nil
}

func (c *platformWireCap) Derive(context.Context, PlatformCapabilityReader, *models.PlatformRecord, datatypes.JSON) (map[string]any, error) {
	c.deriveCalls++
	return c.derived, nil
}

func (c *platformWireCap) OnTransition(ctx context.Context, _ PlatformCapabilityReader, rec *models.PlatformRecord, t *models.WorkflowTransition, _ datatypes.JSON) error {
	c.transitionCalls++
	c.transitionSeen = t.Code
	c.actorSeen, _ = ctx.Value(platformActorCtxKey{}).(*models.User)
	return c.transitionErr
}

func platformWireResolver(c Capability) platformCapabilityResolver {
	return func(*models.PlatformRecordType) ([]PlatformEnabledCapability, error) {
		return []PlatformEnabledCapability{{Capability: c}}, nil
	}
}

func TestCapabilityHooksFireOnSave(t *testing.T) {
	create := func(f *platformSvcFixture) (*models.PlatformRecord, error) {
		return f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
			RecordTypeID: f.recordType.ID, Values: map[string]any{"subject_ar": "x"},
		}, f.actor)
	}

	t.Run("create runs Validate and Derive, and a derived key needs no field definition", func(t *testing.T) {
		f := platformNewSvcFixture(t)
		c := &platformWireCap{derived: map[string]any{"platform_wire_flag": true}}
		f.svc.(*platformRecordService).caps = platformWireResolver(c)
		rec, err := create(f)
		if err != nil {
			t.Fatal(err)
		}
		if c.validateCalls != 1 || c.deriveCalls != 1 {
			t.Fatalf("validate=%d derive=%d, want 1 and 1", c.validateCalls, c.deriveCalls)
		}
		if platformSvcValues(t, rec.Values)["platform_wire_flag"] != true {
			t.Errorf("derived value not on the record: %s", rec.Values)
		}
	})
	t.Run("create: capability validation errors reject the save and nothing is persisted", func(t *testing.T) {
		f := platformNewSvcFixture(t)
		f.svc.(*platformRecordService).caps = platformWireResolver(&platformWireCap{validateErrs: map[string]string{"x": "bad"}})
		_, err := create(f)
		if platformSvcFieldErrors(t, err)["x"] != "bad" || len(f.records.created) != 0 {
			t.Fatalf("err=%v created=%d", err, len(f.records.created))
		}
	})
	t.Run("create: an unknown capability on the type is an error", func(t *testing.T) {
		f := platformNewSvcFixture(t)
		f.recordType.Capabilities = datatypes.JSON(`[{"key":"platform_nonexistent_cap"}]`)
		_, err := create(f)
		if !errors.Is(err, ErrPlatformUnknownCapability) || len(f.records.created) != 0 {
			t.Fatalf("err=%v created=%d", err, len(f.records.created))
		}
	})
	t.Run("update runs Validate and Derive", func(t *testing.T) {
		f := platformNewSvcFixture(t, platformSvcField("note", models.PlatformRequiredNever))
		rec := platformSvcExisting(f, nil)
		c := &platformWireCap{derived: map[string]any{"platform_wire_flag": 1}}
		f.svc.(*platformRecordService).caps = platformWireResolver(c)
		got, err := f.svc.Update(context.Background(), rec.ID, &models.PlatformRecordUpdateRequest{
			RecordTypeID: rec.RecordTypeID, Values: map[string]any{"note": "n"},
		}, f.actor)
		if err != nil {
			t.Fatal(err)
		}
		if c.validateCalls != 1 || c.deriveCalls != 1 {
			t.Fatalf("validate=%d derive=%d", c.validateCalls, c.deriveCalls)
		}
		if platformSvcValues(t, got.Values)["platform_wire_flag"] != float64(1) {
			t.Errorf("derived value missing: %s", got.Values)
		}
	})
	t.Run("update: capability validation errors reject the save", func(t *testing.T) {
		f := platformNewSvcFixture(t, platformSvcField("note", models.PlatformRequiredNever))
		rec := platformSvcExisting(f, nil)
		f.svc.(*platformRecordService).caps = platformWireResolver(&platformWireCap{validateErrs: map[string]string{"x": "bad"}})
		_, err := f.svc.Update(context.Background(), rec.ID, &models.PlatformRecordUpdateRequest{
			RecordTypeID: rec.RecordTypeID, Values: map[string]any{"note": "n"},
		}, f.actor)
		if platformSvcFieldErrors(t, err)["x"] != "bad" || len(f.records.updated) != 0 {
			t.Fatalf("err=%v updated=%d", err, len(f.records.updated))
		}
	})
	t.Run("a request cannot write the sealed approval stamp key", func(t *testing.T) {
		f := platformNewSvcFixture(t)
		_, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
			RecordTypeID: f.recordType.ID,
			Values:       map[string]any{"subject_ar": "x", "approval": map[string]any{"recorded_by": "forged"}},
		}, f.actor)
		if platformSvcFieldErrors(t, err)["approval"] == "" {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestCapabilityHooksFireOnTransition(t *testing.T) {
	t.Run("Validate, OnTransition and Derive run, with the actor in ctx, and the result is committed", func(t *testing.T) {
		f := platformNewTxFixture(t)
		f.records.txTimers = &platformBridgeTimers{} // the bridge cancels on every transition
		c := &platformWireCap{derived: map[string]any{"platform_wire_flag": true}}
		f.svc.(*platformTransitionService).caps = platformWireResolver(c)
		got, err := f.run("raise", f.actor, models.PlatformTransitionInput{})
		if err != nil {
			t.Fatal(err)
		}
		if c.validateCalls != 1 || c.transitionCalls != 1 || c.deriveCalls != 1 {
			t.Fatalf("validate=%d transition=%d derive=%d", c.validateCalls, c.transitionCalls, c.deriveCalls)
		}
		if c.transitionSeen != "raise" || c.actorSeen != f.actor {
			t.Errorf("transition=%q actor=%v", c.transitionSeen, c.actorSeen)
		}
		if platformSvcValues(t, got.Values)["platform_wire_flag"] != true || !f.records.committed {
			t.Errorf("derived=%s committed=%v", got.Values, f.records.committed)
		}
	})
	t.Run("an OnTransition error rolls the transition back", func(t *testing.T) {
		f := platformNewTxFixture(t)
		f.records.txTimers = &platformBridgeTimers{} // the bridge cancels on every transition
		f.svc.(*platformTransitionService).caps = platformWireResolver(&platformWireCap{transitionErr: errors.New("no")})
		if _, err := f.run("raise", f.actor, models.PlatformTransitionInput{}); err == nil {
			t.Fatal("want error")
		}
		if f.records.committed || len(f.records.updated) != 0 {
			t.Error("the record was written despite the hook error")
		}
	})
	t.Run("a Validate error rejects the transition", func(t *testing.T) {
		f := platformNewTxFixture(t)
		f.records.txTimers = &platformBridgeTimers{} // the bridge cancels on every transition
		f.svc.(*platformTransitionService).caps = platformWireResolver(&platformWireCap{validateErrs: map[string]string{"x": "bad"}})
		_, err := f.run("raise", f.actor, models.PlatformTransitionInput{})
		if platformSvcFieldErrors(t, err)["x"] != "bad" || f.records.committed {
			t.Fatalf("err=%v committed=%v", err, f.records.committed)
		}
	})
	t.Run("an unknown capability on the type is an error before anything is written", func(t *testing.T) {
		f := platformNewTxFixture(t)
		f.records.txTimers = &platformBridgeTimers{} // the bridge cancels on every transition
		f.recordType.Capabilities = datatypes.JSON(`[{"key":"platform_nonexistent_cap"}]`)
		_, err := f.run("raise", f.actor, models.PlatformTransitionInput{})
		if !errors.Is(err, ErrPlatformUnknownCapability) || f.records.committed {
			t.Fatalf("err=%v committed=%v", err, f.records.committed)
		}
	})
}

// The approval capability end to end through the real transition pipeline.
func TestApprovalStampThroughTransition(t *testing.T) {
	setup := func(t *testing.T) *platformTxFixture {
		f := platformNewTxFixture(t)
		f.records.txTimers = &platformBridgeTimers{} // the bridge cancels on every transition
		f.types.defs = append(f.types.defs,
			platformTxField("approval_authority", models.PlatformKindText, models.PlatformRequiredNever, f.recordType.ID),
			platformTxField("approval_delegation_note", models.PlatformKindText, models.PlatformRequiredNever, f.recordType.ID))
		f.transition("raise").FieldChanges = []models.TransitionFieldChange{
			{FieldName: "approval_authority", Label: "Authority"},
			{FieldName: "approval_delegation_note", Label: "Delegation"},
		}
		f.svc.(*platformTransitionService).caps = func(*models.PlatformRecordType) ([]PlatformEnabledCapability, error) {
			return []PlatformEnabledCapability{{Capability: NewPlatformApprovalCapability(), Config: datatypes.JSON(`{"transitions":["raise"]}`)}}, nil
		}
		return f
	}
	t.Run("the stamp records the actor and the authority separately", func(t *testing.T) {
		f := setup(t)
		got, err := f.run("raise", f.actor, models.PlatformTransitionInput{Values: map[string]any{
			"approval_authority": "H.E. the Secretary", "approval_delegation_note": "via his office",
		}})
		if err != nil {
			t.Fatal(err)
		}
		s, _ := platformSvcValues(t, got.Values)["approval"].(map[string]any)
		if s["recorded_by"] != f.actor.ID.String() || s["authority"] != "H.E. the Secretary" || s["delegation_note"] != "via his office" {
			t.Fatalf("stamp = %v", s)
		}
	})
	t.Run("no authority: the transition is refused and nothing is written", func(t *testing.T) {
		f := setup(t)
		_, err := f.run("raise", f.actor, models.PlatformTransitionInput{})
		if platformSvcFieldErrors(t, err)["approval_authority"] == "" || f.records.committed {
			t.Fatalf("err=%v committed=%v", err, f.records.committed)
		}
	})
	t.Run("an unlisted transition does not stamp", func(t *testing.T) {
		f := setup(t)
		f.svc.(*platformTransitionService).caps = func(*models.PlatformRecordType) ([]PlatformEnabledCapability, error) {
			return []PlatformEnabledCapability{{Capability: NewPlatformApprovalCapability(), Config: datatypes.JSON(`{"transitions":["close"]}`)}}, nil
		}
		got, err := f.run("raise", f.actor, models.PlatformTransitionInput{})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := platformSvcValues(t, got.Values)["approval"]; ok {
			t.Error("stamped on an unlisted transition")
		}
	})
}

// platformInTxRecords marks the window in which a transaction is open.
type platformInTxRecords struct {
	*platformTxRecordRepo
	open *bool
}

func (r platformInTxRecords) Transaction(ctx context.Context, fn func(repository.PlatformRecordRepository, repository.PlatformRecordTypeRepository, repository.PlatformTimerRepository) error) error {
	*r.open = true
	defer func() { *r.open = false }()
	return r.platformTxRecordRepo.Transaction(ctx, fn)
}

// platformInTxTypes is the POOLED type repository, recording every read taken while
// a transaction is open. The transaction-bound one is a different object
// (platformTxBoundTypes), so a read that reaches this one went to the wrong handle.
type platformInTxTypes struct {
	*platformTxTypeRepo
	open *bool
	inTx *[]string
}

func (r platformInTxTypes) note(name string) {
	if *r.open {
		*r.inTx = append(*r.inTx, name)
	}
}

func (r platformInTxTypes) GetByID(ctx context.Context, id uuid.UUID) (*models.PlatformRecordType, error) {
	r.note("GetByID")
	return r.platformTxTypeRepo.GetByID(ctx, id)
}

func (r platformInTxTypes) GetByKey(ctx context.Context, key string) (*models.PlatformRecordType, error) {
	r.note("GetByKey")
	return r.platformTxTypeRepo.GetByKey(ctx, key)
}

func (r platformInTxTypes) Ancestors(ctx context.Context, t *models.PlatformRecordType) ([]models.PlatformRecordType, error) {
	r.note("Ancestors")
	return r.platformTxTypeRepo.Ancestors(ctx, t)
}

func (r platformInTxTypes) FieldDefs(ctx context.Context, ids []uuid.UUID) ([]models.PlatformFieldDef, error) {
	r.note("FieldDefs")
	return r.platformTxTypeRepo.FieldDefs(ctx, ids)
}

func (r platformInTxTypes) GetLinkTypeByKey(ctx context.Context, key string) (*models.PlatformLinkType, error) {
	r.note("GetLinkTypeByKey")
	return r.platformTxTypeRepo.GetLinkTypeByKey(ctx, key)
}

// Inside the transaction every repository read goes through the
// transaction-bound handles. The scenario exercises each read the pipeline can
// make there: the effective fields and capability list (read before it), the
// link types behind blocking children, and the type lookups of a roll-up.
func TestTransitionReadsTypeAndFieldsBeforeTheTransaction(t *testing.T) {
	f := platformNewTxFixture(t)
	f.records.txTimers = &platformBridgeTimers{} // the bridge cancels on every transition
	f.rec.StateID = &f.draft.ID
	f.records.stored[f.rec.ID] = f.rec

	stage := &models.PlatformRecordType{ID: uuid.New(), Key: "platform_stage", Name: "Stage", IsActive: true}
	f.types.types[stage.ID] = stage
	f.types.linkTypes["note_on"] = &models.PlatformLinkType{Key: "note_on"}
	child := f.addChild("note_on", false)
	f.records.children[f.rec.ID][0].RecordTypeID = stage.ID
	f.records.children[f.rec.ID][0].Values = datatypes.JSON(`{"weeks":2}`)
	_ = child
	total := platformDerivedField("total_weeks", "children_platform_stage_sum_weeks",
		[]map[string]any{{"scope": "child", "type": "platform_stage", "field": "weeks", "aggregates": []string{"sum"}}})
	total.ID, total.RecordTypeID, total.Kind = uuid.New(), f.recordType.ID, models.PlatformKindNumber
	f.types.defs = append(f.types.defs, total)

	open := false
	var inTx []string
	svc := NewPlatformTransitionService(
		platformInTxRecords{f.records, &open},
		platformInTxTypes{platformTxTypeRepo: f.types, open: &open, inTx: &inTx},
		f.workflows, f.actions)
	got, err := svc.Execute(context.Background(), f.rec, f.transition("submit").ID, f.actor, models.PlatformTransitionInput{})
	if err != nil {
		t.Fatal(err)
	}
	if platformSvcValues(t, got.Values)["total_weeks"] != 2.0 {
		t.Fatalf("the roll-up did not run, so the probe proved nothing for it: %s", got.Values)
	}
	if len(inTx) != 0 {
		t.Fatalf("pooled type reads inside the transaction: %v", inTx)
	}
}

func TestMergeFieldErrorsToleratesANilDestination(t *testing.T) {
	got := platformMergeFieldErrors(nil, map[string]string{"a": "bad"})
	if got["a"] != "bad" {
		t.Fatalf("got %v", got)
	}
	if got := platformMergeFieldErrors(nil, nil); got == nil {
		t.Error("want a usable map back, not nil")
	}
}

// ── the approval capability's guards in the pipelines ──────────────────────

func platformApprovalTxFixture(t *testing.T, cfg string) *platformTxFixture {
	t.Helper()
	f := platformNewTxFixture(t)
	f.records.txTimers = &platformBridgeTimers{} // the bridge cancels on every transition
	f.types.defs = append(f.types.defs,
		platformTxField("approval_authority", models.PlatformKindText, models.PlatformRequiredNever, f.recordType.ID))
	f.transition("raise").FieldChanges = []models.TransitionFieldChange{{FieldName: "approval_authority", Label: "Authority"}}
	f.svc.(*platformTransitionService).caps = func(*models.PlatformRecordType) ([]PlatformEnabledCapability, error) {
		return []PlatformEnabledCapability{{Capability: NewPlatformApprovalCapability(), Config: datatypes.JSON(cfg)}}, nil
	}
	return f
}

func TestApprovalStampKeyCannotBeWrittenByARequest(t *testing.T) {
	t.Run("a transition field change naming the stamp key is refused", func(t *testing.T) {
		f := platformApprovalTxFixture(t, `{"transitions":["raise"]}`)
		// The attack: no field definition at all, just a field change.
		f.transition("raise").FieldChanges = append(f.transition("raise").FieldChanges,
			models.TransitionFieldChange{FieldName: "approval", Label: "x"})
		_, err := f.run("raise", f.actor, models.PlatformTransitionInput{Values: map[string]any{
			"approval_authority": "H.E.",
			"approval":           map[string]any{"recorded_by": "forged", "authority": "forged"},
		}})
		if !errors.Is(err, ErrPlatformCapabilityConfig) || f.records.committed {
			t.Fatalf("err=%v committed=%v", err, f.records.committed)
		}
	})
	t.Run("the executing transition is checked even when the approval config does not list it", func(t *testing.T) {
		// The production path: the workflow's List result carries no
		// FieldChanges (the fake mirrors that), so only the executing
		// transition can reveal the exploit. "close" is not an approval
		// transition, so OnTransition would return early and the forged
		// stamp would be committed.
		f := platformApprovalTxFixture(t, `{"transitions":["raise"]}`)
		listed, _ := f.workflows.List(context.Background(), true)
		for _, tr := range listed[0].Transitions {
			if len(tr.FieldChanges) != 0 {
				t.Fatalf("the fake's List returns FieldChanges for %q; the real preload does not", tr.Code)
			}
		}
		f.transition("close").FieldChanges = append(f.transition("close").FieldChanges,
			models.TransitionFieldChange{FieldName: "approval", Label: "x"})
		_, err := f.run("close", f.actor, models.PlatformTransitionInput{Values: map[string]any{
			"approval": map[string]any{"recorded_by": "forged", "authority": "forged"},
		}})
		if !errors.Is(err, ErrPlatformCapabilityConfig) || f.records.committed {
			t.Fatalf("err=%v committed=%v", err, f.records.committed)
		}
	})
	t.Run("a field definition keyed like the stamp is refused on create and update", func(t *testing.T) {
		f := platformNewSvcFixture(t, platformSvcField("approval", models.PlatformRequiredNever))
		f.svc.(*platformRecordService).caps = func(*models.PlatformRecordType) ([]PlatformEnabledCapability, error) {
			return []PlatformEnabledCapability{{Capability: NewPlatformApprovalCapability(), Config: datatypes.JSON(`{"transitions":["x"]}`)}}, nil
		}
		_, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
			RecordTypeID: f.recordType.ID,
			Values:       map[string]any{"subject_ar": "x", "approval": map[string]any{"authority": "forged"}},
		}, f.actor)
		if !errors.Is(err, ErrPlatformCapabilityConfig) || len(f.records.created) != 0 {
			t.Fatalf("create: err=%v created=%d", err, len(f.records.created))
		}
		rec := platformSvcExisting(f, nil)
		_, err = f.svc.Update(context.Background(), rec.ID, &models.PlatformRecordUpdateRequest{
			RecordTypeID: rec.RecordTypeID, Values: map[string]any{"approval": map[string]any{"authority": "forged"}},
		}, f.actor)
		if !errors.Is(err, ErrPlatformCapabilityConfig) || len(f.records.updated) != 0 {
			t.Fatalf("update: err=%v updated=%d", err, len(f.records.updated))
		}
	})
}

func TestApprovalConfigNamingAMissingTransitionIsRefused(t *testing.T) {
	f := platformApprovalTxFixture(t, `{"transitions":["raize"]}`)
	_, err := f.run("raise", f.actor, models.PlatformTransitionInput{Values: map[string]any{"approval_authority": "H.E."}})
	if err == nil || f.records.committed {
		t.Fatalf("a typo'd transition code was accepted: err=%v committed=%v", err, f.records.committed)
	}
}

func TestApprovalSecondStampIsAUserReadableValidationError(t *testing.T) {
	f := platformApprovalTxFixture(t, `{"transitions":["raise"]}`)
	f.setValues(t, map[string]any{"approval": map[string]any{"authority": "H.E.", "recorded_by": "x"}, "approval_authority": "H.E."})
	_, err := f.run("raise", f.actor, models.PlatformTransitionInput{Values: map[string]any{"approval_authority": "H.E."}})
	if platformSvcFieldErrors(t, err)["approval_authority"] == "" || f.records.committed {
		t.Fatalf("err=%v committed=%v", err, f.records.committed)
	}
}

func TestApprovalValidateRefusesAMalformedStoredStamp(t *testing.T) {
	c, rec, _, ctx := platformApprovalFixture(t, map[string]any{"approval": "not an object"})
	if _, err := c.Validate(ctx, nil, rec, platformApprovalTestCfg); err == nil {
		t.Fatal("a present-but-malformed stamp was treated as absent")
	}
}

// The pipelines resolve through the REAL registry: a registered key resolves
// and stamps, so the unknown-key error cannot be "every key errors".
func TestPipelineResolvesAKnownCapabilityThroughTheRegistry(t *testing.T) {
	saved := platformDefaultCapabilities
	platformDefaultCapabilities = newPlatformCapabilityRegistry()
	defer func() { platformDefaultCapabilities = saved }()
	RegisterPlatformCapabilities()

	f := platformNewTxFixture(t)
	f.records.txTimers = &platformBridgeTimers{} // the bridge cancels on every transition
	f.types.defs = append(f.types.defs,
		platformTxField("approval_authority", models.PlatformKindText, models.PlatformRequiredNever, f.recordType.ID))
	f.transition("raise").FieldChanges = []models.TransitionFieldChange{{FieldName: "approval_authority", Label: "Authority"}}
	f.recordType.Capabilities = datatypes.JSON(`[{"key":"approval","config":{"transitions":["raise"]}}]`)

	got, err := f.run("raise", f.actor, models.PlatformTransitionInput{Values: map[string]any{"approval_authority": "H.E."}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := platformSvcValues(t, got.Values)["approval"]; !ok {
		t.Fatal("a registered capability resolved but did not run")
	}
}
