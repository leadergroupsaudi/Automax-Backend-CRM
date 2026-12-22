package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// platformCapFake embeds the interface and overrides only Key: the registry never
// calls anything else.
type platformCapFake struct {
	Capability
	key string
}

func (f platformCapFake) Key() string { return f.key }

func platformCapType(t *testing.T, caps any) *models.PlatformRecordType {
	t.Helper()
	b, err := json.Marshal(caps)
	if err != nil {
		t.Fatal(err)
	}
	return &models.PlatformRecordType{Key: "platform_cap_type", Capabilities: b}
}

func TestRegisterAndResolveCapabilities(t *testing.T) {
	reg := newPlatformCapabilityRegistry()
	reg.register(platformCapFake{key: "alpha"})
	reg.register(platformCapFake{key: "beta"})

	t.Run("resolves in the type's order with each config", func(t *testing.T) {
		got, err := reg.resolve(platformCapType(t, []map[string]any{
			{"key": "beta", "config": map[string]any{"n": 2}},
			{"key": "alpha"},
		}))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Key() != "beta" || got[1].Key() != "alpha" {
			t.Fatalf("order not preserved: %+v", got)
		}
		if string(got[0].Config) != `{"n":2}` {
			t.Fatalf("config not bound: %s", got[0].Config)
		}
	})
	t.Run("a type with no capabilities resolves to none", func(t *testing.T) {
		got, err := reg.resolve(&models.PlatformRecordType{})
		if err != nil || len(got) != 0 {
			t.Fatalf("got %v, %v", got, err)
		}
	})
	t.Run("an unknown key is an error, not a skip", func(t *testing.T) {
		got, err := reg.resolve(platformCapType(t, []map[string]any{{"key": "alpha"}, {"key": "nope"}}))
		if !errors.Is(err, ErrPlatformUnknownCapability) {
			t.Fatalf("want ErrPlatformUnknownCapability, got %v (%v)", err, got)
		}
	})
	t.Run("a malformed list is an error", func(t *testing.T) {
		for name, raw := range map[string]string{
			"not a list":    `{"key":"alpha"}`,
			"bare string":   `["alpha"]`,
			"unknown field": `[{"key":"alpha","cfg":{}}]`,
		} {
			_, err := reg.resolve(&models.PlatformRecordType{Capabilities: datatypes.JSON(raw)})
			if err == nil {
				t.Errorf("%s: want error", name)
			}
		}
	})
	t.Run("the same key twice is an error", func(t *testing.T) {
		if _, err := reg.resolve(platformCapType(t, []map[string]any{{"key": "alpha"}, {"key": "alpha"}})); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("registering a key twice panics", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("want panic")
			}
		}()
		reg.register(platformCapFake{key: "alpha"})
	})
	t.Run("the wiring call registers approval and is not an init", func(t *testing.T) {
		saved := platformDefaultCapabilities
		platformDefaultCapabilities = newPlatformCapabilityRegistry()
		defer func() { platformDefaultCapabilities = saved }()
		typ := platformCapType(t, []map[string]any{{"key": PlatformApprovalKey, "config": map[string]any{"transitions": []string{"x"}}}})
		if _, err := CapabilitiesFor(typ); !errors.Is(err, ErrPlatformUnknownCapability) {
			t.Fatalf("registered before wiring: %v", err)
		}
		RegisterPlatformCapabilities()
		got, err := CapabilitiesFor(typ)
		if err != nil || len(got) != 1 {
			t.Fatalf("got %v, %v", got, err)
		}
	})
}

var platformApprovalTestCfg = datatypes.JSON(`{"transitions":["approve"]}`)

func platformApprovalFixture(t *testing.T, values map[string]any) (Capability, *models.PlatformRecord, *models.User, context.Context) {
	t.Helper()
	b, _ := json.Marshal(values)
	c := &platformApprovalCapability{now: func() time.Time { return time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC) }}
	actor := &models.User{ID: uuid.New()}
	return c, &models.PlatformRecord{Reference: "EO-1", Values: b}, actor, WithPlatformActor(context.Background(), actor)
}

func platformApprovalStampOf(t *testing.T, rec *models.PlatformRecord) map[string]any {
	t.Helper()
	s, _ := platformDecodeValues(rec.Values)["approval"].(map[string]any)
	return s
}

func TestApprovalStampRecordsBothIdentities(t *testing.T) {
	c, rec, actor, ctx := platformApprovalFixture(t, map[string]any{
		"approval_authority":       "H.E. the Secretary",
		"approval_delegation_note": "by delegation of H.E., minute 4",
		"other":                    "kept",
	})
	if err := c.OnTransition(ctx, nil, rec, &models.WorkflowTransition{Code: "approve"}, platformApprovalTestCfg); err != nil {
		t.Fatal(err)
	}
	s := platformApprovalStampOf(t, rec)
	if s["recorded_by"] != actor.ID.String() {
		t.Errorf("recorded_by = %v, want the actor %s", s["recorded_by"], actor.ID)
	}
	if s["authority"] != "H.E. the Secretary" || s["authority"] == s["recorded_by"] {
		t.Errorf("authority = %v", s["authority"])
	}
	if s["delegation_note"] != "by delegation of H.E., minute 4" {
		t.Errorf("delegation_note = %v", s["delegation_note"])
	}
	if s["recorded_at"] != "2026-11-22T09:00:00Z" {
		t.Errorf("recorded_at = %v", s["recorded_at"])
	}
	if platformDecodeValues(rec.Values)["other"] != "kept" {
		t.Error("the stamp clobbered other values")
	}

	t.Run("a transition not listed does not stamp", func(t *testing.T) {
		c, rec, _, ctx := platformApprovalFixture(t, map[string]any{"approval_authority": "H.E."})
		if err := c.OnTransition(ctx, nil, rec, &models.WorkflowTransition{Code: "other"}, platformApprovalTestCfg); err != nil {
			t.Fatal(err)
		}
		if platformApprovalStampOf(t, rec) != nil {
			t.Error("stamped on an unlisted transition")
		}
	})
	t.Run("no acting user is an error", func(t *testing.T) {
		c, rec, _, _ := platformApprovalFixture(t, map[string]any{"approval_authority": "H.E."})
		if err := c.OnTransition(context.Background(), nil, rec, &models.WorkflowTransition{Code: "approve"}, platformApprovalTestCfg); err == nil {
			t.Fatal("want error")
		}
	})
}

func TestApprovalStampRejectsMissingAuthority(t *testing.T) {
	for name, values := range map[string]map[string]any{
		"absent":     {},
		"empty":      {"approval_authority": ""},
		"whitespace": {"approval_authority": "   "},
		"not text":   {"approval_authority": 7},
	} {
		t.Run(name, func(t *testing.T) {
			c, rec, _, ctx := platformApprovalFixture(t, values)
			before := string(rec.Values)
			err := c.OnTransition(ctx, nil, rec, &models.WorkflowTransition{Code: "approve"}, platformApprovalTestCfg)
			var ve *PlatformValidationError
			if !errors.As(err, &ve) || ve.Fields["approval_authority"] == "" {
				t.Fatalf("want a validation error on approval_authority, got %v", err)
			}
			if string(rec.Values) != before {
				t.Error("a stamp was written without an authority (defaulted to the actor?)")
			}
		})
	}
}

func TestApprovalStampIsImmutableOnceSet(t *testing.T) {
	c, rec, _, ctx := platformApprovalFixture(t, map[string]any{"approval_authority": "H.E."})
	tr := &models.WorkflowTransition{Code: "approve"}
	if err := c.OnTransition(ctx, nil, rec, tr, platformApprovalTestCfg); err != nil {
		t.Fatal(err)
	}
	sealed := string(rec.Values)

	if err := c.OnTransition(ctx, nil, rec, tr, platformApprovalTestCfg); err == nil {
		t.Error("a second stamp replaced the first")
	}
	if string(rec.Values) != sealed {
		t.Error("the sealed stamp changed")
	}

	t.Run("unchanged inputs validate", func(t *testing.T) {
		errs, err := c.Validate(ctx, nil, rec, platformApprovalTestCfg)
		if err != nil || len(errs) != 0 {
			t.Fatalf("%v %v", errs, err)
		}
	})
	t.Run("an edited authority is rejected", func(t *testing.T) {
		bag := platformDecodeValues(rec.Values)
		bag["approval_authority"] = "Head of Office"
		rec.Values, _ = json.Marshal(bag)
		errs, err := c.Validate(ctx, nil, rec, platformApprovalTestCfg)
		if err != nil || errs["approval_authority"] == "" {
			t.Fatalf("%v %v", errs, err)
		}
	})
	t.Run("an edited delegation note is rejected", func(t *testing.T) {
		bag := platformDecodeValues(rec.Values)
		bag["approval_authority"] = "H.E."
		bag["approval_delegation_note"] = "added later"
		rec.Values, _ = json.Marshal(bag)
		errs, _ := c.Validate(ctx, nil, rec, platformApprovalTestCfg)
		if errs["approval_delegation_note"] == "" {
			t.Fatalf("%v", errs)
		}
	})
}

func TestApprovalConfigMalformedIsAnErrorNotAPanic(t *testing.T) {
	for name, cfg := range map[string]string{
		"empty":          ``,
		"not json":       `{`,
		"wrong type":     `{"transitions":"approve"}`,
		"unknown key":    `{"transitions":["a"],"stampkey":"x"}`,
		"no transitions": `{"stamp_key":"approval"}`,
		"json null":      `null`,
		"array":          `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			c, rec, _, ctx := platformApprovalFixture(t, map[string]any{"approval_authority": "H.E."})
			tr := &models.WorkflowTransition{Code: "approve"}
			if err := c.OnTransition(ctx, nil, rec, tr, datatypes.JSON(cfg)); err == nil {
				t.Error("OnTransition: want error")
			}
			if _, err := c.Validate(ctx, nil, rec, datatypes.JSON(cfg)); err == nil {
				t.Error("Validate: want error")
			}
		})
	}
}

// ── the capability read seam (Task B1) ──────────────────────────────────────

// platformReadCapKey is the registry key of the probe capability below.
const platformReadCapKey = "platform_read_probe"

// platformReadCap is a capability whose every record-facing hook reaches for ANOTHER
// record through the reader the engine hands it. It is the shape Tasks B2 and
// B3 have: decisions_base reads standing records of a type other than the
// draft's, referral_tree reads a letter's referrals — in ONE call, because
// every referral is a record child of the letter.
//
// It deliberately does NOT embed Capability, and so departs from the
// convention of the three fakes above it (platformCapFake, platformWireCap, platformBridgeCap).
// That convention exists so a fake cannot become more capable than the thing
// it stands in for — a repository concern, and the repository fakes in this
// file and the next all still follow it. A CAPABILITY fake is the other way
// round: its method set is fixed by the interface, embedding buys nothing but
// a run-time panic when the interface grows, and here the two no-op bases are
// themselves production code under test. Completing the set from them means a
// method added to Capability breaks this build instead of panicking at run
// time, and it exercises the bases the way a real §7.9 capability will use
// them. Same reasoning for platformMergeCap below.
type platformReadCap struct {
	platformReservesNoKeys
	platformConstrainsNoWorkflow

	// childTypeKey is the record type whose children the probe reads.
	childTypeKey string
	// otherID is a record of another type, read by id.
	otherID uuid.UUID

	// readsBy is hook name -> children seen. A hook missing from it never
	// read, so an assertion about it would prove nothing.
	readsBy map[string]int
	// failures names hooks the engine handed no reader at all — a seam that
	// compiles and cannot be reached from the pipeline.
	failures []string
}

func (c *platformReadCap) Key() string { return platformReadCapKey }

// reach exercises EVERY reader method, so every one of them is proved against
// the handle the engine chose. Keep it total: a method added to
// PlatformCapabilityReader and not called here is a method whose binding nothing
// checks on any pipeline — which is what happened when Task B2 added
// RecordsOfType and this comment went on claiming four.
func (c *platformReadCap) reach(ctx context.Context, hook string, read PlatformCapabilityReader, rec *models.PlatformRecord) (int, error) {
	if c.readsBy == nil {
		c.readsBy = map[string]int{}
	}
	if read == nil {
		c.failures = append(c.failures, hook)
		return 0, fmt.Errorf("%s: the engine handed this capability no reader", hook)
	}
	kids, err := read.Children(ctx, rec.ID, c.childTypeKey)
	if err != nil {
		return 0, err
	}
	if c.otherID != uuid.Nil {
		if _, err := read.Record(ctx, c.otherID); err != nil {
			return 0, err
		}
	}
	if _, err := read.RecordType(ctx, c.childTypeKey); err != nil {
		return 0, err
	}
	if _, err := read.RecordsOfType(ctx, c.childTypeKey); err != nil {
		return 0, err
	}
	c.readsBy[hook] = len(kids)
	return len(kids), nil
}

func (c *platformReadCap) Validate(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, _ datatypes.JSON) (map[string]string, error) {
	_, err := c.reach(ctx, "Validate", read, rec)
	return nil, err
}

func (c *platformReadCap) Derive(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, _ datatypes.JSON) (map[string]any, error) {
	n, err := c.reach(ctx, "Derive", read, rec)
	if err != nil {
		return nil, err
	}
	return map[string]any{"platform_read_probe_children": n}, nil
}

func (c *platformReadCap) OnTransition(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, _ *models.WorkflowTransition, _ datatypes.JSON) error {
	_, err := c.reach(ctx, "OnTransition", read, rec)
	return err
}

func (c *platformReadCap) Timers(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, _ datatypes.JSON) ([]models.PlatformTimer, error) {
	_, err := c.reach(ctx, "Timers", read, rec)
	return nil, err
}

// platformReadCapRan asserts the probe reached every hook the path runs, so an
// emptiness assertion elsewhere cannot pass because nothing happened.
func platformReadCapRan(t *testing.T, c *platformReadCap, hooks ...string) {
	t.Helper()
	if len(c.failures) != 0 {
		t.Fatalf("hooks run with no reader at all: %v", c.failures)
	}
	for _, h := range hooks {
		if _, ok := c.readsBy[h]; !ok {
			t.Errorf("%s never read, so this test proves nothing for it", h)
		}
	}
}

// ── the save pipeline's repositories, told apart ────────────────────────────
//
// The transition fixture already distinguishes the transaction's handles from
// the pooled ones (platformInTxRecords/platformInTxTypes). These do the same for the save
// pipeline, whose fake hands its closure the fake itself unless told otherwise.

type platformReadPooledRecords struct {
	*platformSvcRecordRepo
	open *bool
	inTx *[]string
}

func (r platformReadPooledRecords) note(name string) {
	if *r.open {
		*r.inTx = append(*r.inTx, name)
	}
}

func (r platformReadPooledRecords) Children(ctx context.Context, parentID uuid.UUID, recordTypeID *uuid.UUID) ([]models.PlatformRecord, error) {
	r.note("Children")
	return r.platformSvcRecordRepo.Children(ctx, parentID, recordTypeID)
}

func (r platformReadPooledRecords) GetAnyByID(ctx context.Context, id uuid.UUID) (*models.PlatformRecord, error) {
	r.note("GetAnyByID")
	return r.platformSvcRecordRepo.GetAnyByID(ctx, id)
}

func (r platformReadPooledRecords) RecordsOfType(ctx context.Context, recordTypeID uuid.UUID) ([]models.PlatformRecord, error) {
	r.note("RecordsOfType")
	return r.platformSvcRecordRepo.RecordsOfType(ctx, recordTypeID)
}

func (r platformReadPooledRecords) LinksFrom(ctx context.Context, recordID uuid.UUID) ([]models.PlatformRecordLink, error) {
	r.note("LinksFrom")
	return r.platformSvcRecordRepo.LinksFrom(ctx, recordID)
}

func (r platformReadPooledRecords) Transaction(ctx context.Context, fn func(repository.PlatformRecordRepository, repository.PlatformRecordTypeRepository, repository.PlatformTimerRepository) error) error {
	*r.open = true
	defer func() { *r.open = false }()
	return r.platformSvcRecordRepo.Transaction(ctx, fn)
}

type platformReadPooledTypes struct {
	*platformSvcTypeRepo
	open *bool
	inTx *[]string
}

func (r platformReadPooledTypes) GetByKey(ctx context.Context, key string) (*models.PlatformRecordType, error) {
	if *r.open {
		*r.inTx = append(*r.inTx, "GetByKey")
	}
	return r.platformSvcTypeRepo.GetByKey(ctx, key)
}

// platformReadBoundRecords / platformReadBoundTypes are what Transaction hands its
// closure: the same store, a DISTINCT object, so a read that reaches the
// pooled wrapper above can be told apart from one taken through the
// transaction.
type platformReadBoundRecords struct{ *platformSvcRecordRepo }

type platformReadBoundTypes struct{ *platformSvcTypeRepo }

// platformReadSvcFixture rebuilds a save-pipeline fixture whose pooled and
// transaction-bound handles are distinguishable, and returns the list of
// pooled reads taken while a transaction was open. That list must stay empty:
// every entry in it is a second connection taken while the transaction holds
// its own plus a FOR UPDATE row lock.
func platformReadSvcFixture(t *testing.T, c *platformReadCap, defs ...models.PlatformFieldDef) (*platformSvcFixture, *[]string) {
	t.Helper()
	f := platformNewSvcFixture(t, defs...)
	f.records.children = map[uuid.UUID][]models.PlatformRecord{}
	f.records.txRecords = platformReadBoundRecords{f.records}
	f.records.txTypes = platformReadBoundTypes{f.types}

	open := false
	inTx := &[]string{}
	f.svc = NewPlatformRecordService(
		platformReadPooledRecords{platformSvcRecordRepo: f.records, open: &open, inTx: inTx},
		platformReadPooledTypes{platformSvcTypeRepo: f.types, open: &open, inTx: inTx},
		f.sequences, f.workflows)
	f.svc.(*platformRecordService).caps = platformWireResolver(c)
	return f, inTx
}

// TestCapabilityReadsGoThroughTheTransactionBoundHandle is Plan 1's pooled-read
// probe extended to the capability hooks. Plan 1 proved it for the effective
// fields, the capability list and the derived roll-ups; this proves it for the
// read path Task B1 opens, on all three pipelines, through the real services —
// never through a hand-built hook call.
//
// The failure it exists to catch: a hook handed a POOLED repository while the
// transaction holds its own connection plus a FOR UPDATE row lock. database/sql
// then waits for a free connection forever on a capped pool — no timeout, no
// error, a hung request.
func TestCapabilityReadsGoThroughTheTransactionBoundHandle(t *testing.T) {
	t.Run("transition: every hook reads through the transaction's handles", func(t *testing.T) {
		f := platformNewTxFixture(t)
		f.records.txTimers = &platformBridgeTimers{}
		stage := &models.PlatformRecordType{ID: uuid.New(), Key: "platform_stage", Name: "Stage", IsActive: true}
		f.types.types[stage.ID] = stage
		f.types.linkTypes["note_on"] = &models.PlatformLinkType{Key: "note_on"}
		f.addChild("note_on", false)
		f.records.children[f.rec.ID][0].RecordTypeID = stage.ID
		other := &models.PlatformRecord{ID: uuid.New(), RecordTypeID: stage.ID, Reference: "EO-STG-2026-001"}
		f.records.stored[other.ID] = other

		c := &platformReadCap{childTypeKey: "platform_stage", otherID: other.ID}
		open := false
		var inTx []string
		svc := NewPlatformTransitionService(
			platformInTxRecords{f.records, &open},
			platformInTxTypes{platformTxTypeRepo: f.types, open: &open, inTx: &inTx},
			f.workflows, f.actions)
		svc.(*platformTransitionService).caps = platformWireResolver(c)

		got, err := svc.Execute(context.Background(), f.rec, f.transition("raise").ID, f.actor, models.PlatformTransitionInput{})
		if err != nil {
			t.Fatalf("raise: %v", err)
		}
		platformReadCapRan(t, c, "Validate", "OnTransition", "Derive", "Timers")
		if platformSvcValues(t, got.Values)["platform_read_probe_children"] != 1.0 {
			t.Fatalf("the capability's read never reached the record: %s", got.Values)
		}
		if len(inTx) != 0 {
			t.Errorf("pooled type reads inside the transaction: %v", inTx)
		}
		if f.records.childrenTotal == 0 || f.records.getAnyTotal == 0 || f.records.linksTotal == 0 {
			t.Fatalf("children=%d ancestors=%d links=%d; the probe read nothing",
				f.records.childrenTotal, f.records.getAnyTotal, f.records.linksTotal)
		}
		if f.records.childrenInTx != f.records.childrenTotal {
			t.Errorf("child reads: %d of %d went through the transaction — the rest took a second pooled connection while this one holds a row lock",
				f.records.childrenInTx, f.records.childrenTotal)
		}
		if f.records.getAnyInTx != f.records.getAnyTotal {
			t.Errorf("record-by-id reads: %d of %d went through the transaction",
				f.records.getAnyInTx, f.records.getAnyTotal)
		}
		if f.records.linksInTx != f.records.linksTotal {
			t.Errorf("link reads: %d of %d went through the transaction",
				f.records.linksInTx, f.records.linksTotal)
		}
		if f.records.recordsOfTypeTotal == 0 {
			t.Error("the probe never took the type-scoped read, so nothing here proves where it would have gone")
		}
		if f.records.recordsOfTypeInTx != f.records.recordsOfTypeTotal {
			t.Errorf("type-scoped reads: %d of %d went through the transaction — the rest loaded a whole record type on a second pooled connection while this one holds a row lock",
				f.records.recordsOfTypeInTx, f.records.recordsOfTypeTotal)
		}
	})

	t.Run("update: the hooks run inside the transaction and read through its handles", func(t *testing.T) {
		c := &platformReadCap{childTypeKey: "platform_stage"}
		f, inTx := platformReadSvcFixture(t, c, platformSvcField("note", models.PlatformRequiredNever))
		stage := f.types.add(&models.PlatformRecordType{Key: "platform_stage", Name: "Stage", IsActive: true})
		rec := platformSvcExisting(f, nil)
		f.records.children[rec.ID] = []models.PlatformRecord{{ID: uuid.New(), RecordTypeID: stage.ID}}
		c.otherID = rec.ID

		got, err := f.svc.Update(context.Background(), rec.ID, &models.PlatformRecordUpdateRequest{
			RecordTypeID: rec.RecordTypeID, Values: map[string]any{"note": "edited"},
		}, f.actor)
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		platformReadCapRan(t, c, "Validate", "Derive")
		if platformSvcValues(t, got.Values)["platform_read_probe_children"] != 1.0 {
			t.Fatalf("the capability's read never reached the record: %s", got.Values)
		}
		if len(*inTx) != 0 {
			t.Errorf("pooled reads inside the transaction: %v", *inTx)
		}
	})

	t.Run("create: the record hooks read before the transaction and the timer hook through it", func(t *testing.T) {
		c := &platformReadCap{childTypeKey: "platform_stage"}
		f, inTx := platformReadSvcFixture(t, c)
		f.types.add(&models.PlatformRecordType{Key: "platform_stage", Name: "Stage", IsActive: true})

		got, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
			RecordTypeID: f.recordType.ID, Values: map[string]any{"subject_ar": "توجيه"},
		}, f.actor)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		// Validate and Derive run before the transaction opens, so a pooled
		// read there is the SAFE one; Timers runs inside it and must not be.
		platformReadCapRan(t, c, "Validate", "Derive", "Timers")
		if _, ok := platformSvcValues(t, got.Values)["platform_read_probe_children"]; !ok {
			t.Fatalf("the capability's read never reached the record: %s", got.Values)
		}
		if len(*inTx) != 0 {
			t.Errorf("pooled reads inside the transaction: %v", *inTx)
		}
	})
}

// TestCapabilityRegistrationRunsBeforeTheDatabaseExists pins the premise the
// whole design rests on. A capability that needs to read other records is
// registered where registration happens today — at cmd/server/main.go, BEFORE
// database.Connect — and still resolves and reads, because the read path is
// handed to it per call by the engine rather than built into it at
// construction. Nothing is "repository-backed"; that is the point, and the
// second and third subtests are what keep it that way.
//
// (The task brief named this TestRegistrationOrderAllowsARepositoryBackedCapability,
// for the design option where a capability is constructed with a repository.
// That option was not taken, so the brief's name would describe something the
// code deliberately forbids.)
func TestCapabilityRegistrationRunsBeforeTheDatabaseExists(t *testing.T) {
	t.Run("a capability that reads other records resolves and runs with no database at registration", func(t *testing.T) {
		saved := platformDefaultCapabilities
		platformDefaultCapabilities = newPlatformCapabilityRegistry()
		defer func() { platformDefaultCapabilities = saved }()
		// Registered the way main does it: inside the one wiring call, with
		// no *gorm.DB in scope. RegisterPlatformCapabilities seals the registry on
		// the way out, so the probe goes in first.
		c := &platformReadCap{childTypeKey: "platform_stage"}
		RegisterCapability(c)
		RegisterPlatformCapabilities()

		f := platformNewTxFixture(t)
		f.records.txTimers = &platformBridgeTimers{}
		stage := &models.PlatformRecordType{ID: uuid.New(), Key: "platform_stage", Name: "Stage", IsActive: true}
		f.types.types[stage.ID] = stage
		f.types.linkTypes["note_on"] = &models.PlatformLinkType{Key: "note_on"}
		f.addChild("note_on", false)
		f.records.children[f.rec.ID][0].RecordTypeID = stage.ID
		// No caps override: the pipeline resolves through the real registry.
		f.recordType.Capabilities = datatypes.JSON(`[{"key":"` + platformReadCapKey + `"}]`)

		got, err := f.run("raise", f.actor, models.PlatformTransitionInput{})
		if err != nil {
			t.Fatalf("raise: %v", err)
		}
		platformReadCapRan(t, c, "Validate", "OnTransition", "Derive", "Timers")
		if platformSvcValues(t, got.Values)["platform_read_probe_children"] != 1.0 {
			t.Fatalf("a registered, data-needing capability resolved but read nothing: %s", got.Values)
		}
	})

	// A source-level test, in the shape of database.TestMigrateReturnsThePlatformEngineMigrationError.
	// The ordering is the guard: at main.go:42 there is no *gorm.DB and no
	// repository in scope, so a capability CANNOT be constructed with a pooled
	// one. Move registration after the connect and that guard is gone — which
	// is precisely the single-line change that makes this fail.
	t.Run("registration runs before the database connect in main", func(t *testing.T) {
		const src = "../../cmd/server/main.go"
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, src, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", src, err)
		}
		var body []ast.Stmt
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "main" && fn.Recv == nil {
				body = fn.Body.List
			}
		}
		if body == nil {
			t.Fatalf("%s has no func main", src)
		}
		at := func(pkg, name string) int {
			for i, stmt := range body {
				found := false
				ast.Inspect(stmt, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != name {
						return true
					}
					if id, ok := sel.X.(*ast.Ident); ok && id.Name == pkg {
						found = true
					}
					return true
				})
				if found {
					return i
				}
			}
			return -1
		}
		register, connect := at("services", "RegisterPlatformCapabilities"), at("database", "Connect")
		if register < 0 || connect < 0 {
			t.Fatalf("main.go: RegisterPlatformCapabilities at %d, database.Connect at %d; both must be top-level statements of main", register, connect)
		}
		if register > connect {
			t.Errorf("services.RegisterPlatformCapabilities() runs AFTER database.Connect(). A capability can now be constructed with a pooled repository, which is the deadlock this task exists to prevent; capability reads go through the reader the engine hands each hook instead.")
		}
	})

	// Being out of scope at main.go:52 is only a convention: RegisterCapability
	// is exported and the registry is mutable, so the natural place to wire a
	// repository-backed capability is the Platform block of main, several hundred
	// lines below, where platformRecordRepo and platformTypeRepo are in scope. The subtest
	// above would stay green through exactly that mistake. The seal is what
	// makes the convention a property of the code.
	t.Run("the registry is sealed once wiring has run, so nothing can register after the database exists", func(t *testing.T) {
		saved := platformDefaultCapabilities
		platformDefaultCapabilities = newPlatformCapabilityRegistry()
		defer func() { platformDefaultCapabilities = saved }()
		RegisterPlatformCapabilities()

		defer func() {
			r := recover()
			if r == nil {
				t.Error("a capability registered after the wiring call was accepted; it could have been built with a pooled repository, and nothing would have said so")
				return
			}
			msg, ok := r.(string)
			if !ok || !strings.Contains(msg, "sealed the registry") {
				t.Errorf("panic = %v, want one that says the registry is sealed and why", r)
			}
		}()
		// What a later author would write in main's Platform wiring block.
		RegisterCapability(&platformReadCap{childTypeKey: "platform_stage"})
	})
}

// platformMergeCap reports one message on one field key and does nothing else. The
// two no-op bases supply ReservedKeys and ValidateWorkflow.
type platformMergeCap struct {
	platformReservesNoKeys
	platformConstrainsNoWorkflow
	key, field, msg string
}

func (c *platformMergeCap) Key() string { return c.key }

func (c *platformMergeCap) Validate(context.Context, PlatformCapabilityReader, *models.PlatformRecord, datatypes.JSON) (map[string]string, error) {
	return map[string]string{c.field: c.msg}, nil
}

func (c *platformMergeCap) Derive(context.Context, PlatformCapabilityReader, *models.PlatformRecord, datatypes.JSON) (map[string]any, error) {
	return nil, nil
}

func (c *platformMergeCap) OnTransition(context.Context, PlatformCapabilityReader, *models.PlatformRecord, *models.WorkflowTransition, datatypes.JSON) error {
	return nil
}

func (c *platformMergeCap) Timers(context.Context, PlatformCapabilityReader, *models.PlatformRecord, datatypes.JSON) ([]models.PlatformTimer, error) {
	return nil, nil
}

// TestTwoCapabilitiesOnOneFieldKeyMergeFirstWins is Review Focus 5. Field
// errors merge with "first explanation wins", so two capabilities reporting on
// one key makes an order load-bearing. The order that decides must be the one
// the RECORD TYPE lists — not map iteration, and not registration order.
//
// Registration order is held constant across both cases and only the type's
// list is reversed, so registration order cannot be what produces the
// difference; the registry resolves a list, not a map, so iteration order
// cannot either.
func TestTwoCapabilitiesOnOneFieldKeyMergeFirstWins(t *testing.T) {
	for _, tc := range []struct {
		name   string
		listed string
		want   string
	}{
		{"the type lists alpha first", `[{"key":"platform_merge_alpha"},{"key":"platform_merge_beta"}]`, "alpha explains it"},
		{"the type lists beta first", `[{"key":"platform_merge_beta"},{"key":"platform_merge_alpha"}]`, "beta explains it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := platformDefaultCapabilities
			platformDefaultCapabilities = newPlatformCapabilityRegistry()
			defer func() { platformDefaultCapabilities = saved }()
			// Alpha is always registered first, in both cases.
			RegisterCapability(&platformMergeCap{key: "platform_merge_alpha", field: "subject_ar", msg: "alpha explains it"})
			RegisterCapability(&platformMergeCap{key: "platform_merge_beta", field: "subject_ar", msg: "beta explains it"})

			f := platformNewSvcFixture(t)
			// No caps override: resolution goes through the real registry, in
			// the order the record type lists.
			f.recordType.Capabilities = datatypes.JSON(tc.listed)
			_, err := f.svc.Create(context.Background(), &models.PlatformRecordCreateRequest{
				RecordTypeID: f.recordType.ID, Values: map[string]any{"subject_ar": "توجيه"},
			}, f.actor)
			if got := platformSvcFieldErrors(t, err)["subject_ar"]; got != tc.want {
				t.Errorf("subject_ar = %q, want %q — the type's listed order must decide which explanation the user sees", got, tc.want)
			}
			if len(f.records.created) != 0 {
				t.Errorf("records created = %d, want none", len(f.records.created))
			}
		})
	}
}
