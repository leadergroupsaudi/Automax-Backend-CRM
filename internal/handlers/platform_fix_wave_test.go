package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

// ── I3: §7.14's guard rails reach the whole subtree ─────────────────────────

// platformAncestorFixture builds the shape the guard rail was blind to: an ABSTRACT
// base type with no records of its own, and a concrete descendant that holds
// them.
type platformAncestorFixture struct {
	base    models.PlatformRecordType
	mid     models.PlatformRecordType
	leaf    models.PlatformRecordType
	types   *platformFakeTypeRepo
	records *platformFakeRecordRepo
}

func platformNewAncestorFixture(leafRecords int64) *platformAncestorFixture {
	base := models.PlatformRecordType{
		ID: uuid.New(), Key: "platform_base", Name: "Base", IsAbstract: true,
	}
	mid := models.PlatformRecordType{
		ID: uuid.New(), Key: "platform_correspondence", Name: "Correspondence", IsAbstract: true,
		ParentTypeID: &base.ID,
	}
	leaf := models.PlatformRecordType{
		ID: uuid.New(), Key: "platform_directive", Name: "Directive",
		ParentTypeID: &mid.ID, ReferencePrefix: "EO-DIR", ReferencePattern: "EO-DIR-YYYY-NNN",
	}
	return &platformAncestorFixture{
		base: base, mid: mid, leaf: leaf,
		types: &platformFakeTypeRepo{
			byID: &base,
			all:  []models.PlatformRecordType{base, mid, leaf},
			children: map[uuid.UUID][]models.PlatformRecordType{
				base.ID: {mid},
				mid.ID:  {leaf},
			},
		},
		// The abstract ancestors hold NOTHING of their own. That is the whole
		// point: the old guard counted exactly this and always saw zero.
		records: &platformFakeRecordRepo{totalByType: map[uuid.UUID]int64{leaf.ID: leafRecords}},
	}
}

// TestPlatformDestructiveEditOnAnAncestorWithPopulatedDescendants is the I3 field
// half. Remove a field from the ABSTRACT base type while a descendant holds
// records: §7.14 says no, and before the fix the base type's own record count
// was zero, so the guard could not fire.
//
// The single-line mutation that makes this fail: in platformTypeHasRecords, replace
// the DescendantIDs subtree with `ids := []string{typeID.String()}`.
func TestPlatformDestructiveEditOnAnAncestorWithPopulatedDescendants(t *testing.T) {
	fieldID := uuid.New()
	cases := []struct {
		name        string
		leafRecords int64
		wantStatus  int
		wantDeletes int
	}{
		{"a descendant holds records: the removal is refused", 3, fiber.StatusBadRequest, 0},
		{"nothing anywhere in the subtree: the removal is allowed", 0, fiber.StatusOK, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := platformNewAncestorFixture(tc.leafRecords)
			f.types.fieldDefs = []models.PlatformFieldDef{{
				ID: fieldID, RecordTypeID: f.base.ID, Key: "subject_ar",
				Label: "Subject", Kind: models.PlatformKindText,
			}}
			h := NewPlatformRecordTypeHandler(f.types, f.records)

			app := fiber.New()
			app.Use(platformTestActor(platformTestUser()))
			app.Delete("/platform-record-types/:id/fields/:field_id", h.DeleteField)

			resp, err := app.Test(httptest.NewRequest("DELETE",
				fmt.Sprintf("/platform-record-types/%s/fields/%s", f.base.ID, fieldID), nil))
			if err != nil {
				t.Fatalf("app.Test: %v", err)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			if f.types.deleteFieldCalls != tc.wantDeletes {
				t.Errorf("DeleteFieldDef calls = %d, want %d", f.types.deleteFieldCalls, tc.wantDeletes)
			}
			// The register must have been asked about the DESCENDANT, not
			// only about the type in the path.
			if f.records.listFilter == nil {
				t.Fatal("the register was never asked whether the subtree holds records")
			}
			asked := map[string]bool{}
			for _, id := range f.records.listFilter.RecordTypeID {
				asked[id] = true
			}
			if !asked[f.leaf.ID.String()] {
				t.Errorf("the record count asked about %v, which does not include the populated descendant %s",
					f.records.listFilter.RecordTypeID, f.leaf.ID)
			}
		})
	}
}

// TestPlatformTypeUpdateOnAnAncestorWithPopulatedDescendants is the same blindness
// on the four identity edits §7.14 added on 2026-11-22. Re-keying an abstract
// ancestor breaks reference-prefix uniqueness for references its descendants
// have already issued.
func TestPlatformTypeUpdateOnAnAncestorWithPopulatedDescendants(t *testing.T) {
	f := platformNewAncestorFixture(1)
	h := NewPlatformRecordTypeHandler(f.types, f.records)

	app := fiber.New()
	app.Use(platformTestActor(platformTestUser()))
	app.Put("/platform-record-types/:id", h.Update)

	body, _ := json.Marshal(map[string]any{
		"key": "platform_base_renamed", "name": "Base", "is_abstract": true,
	})
	req := httptest.NewRequest("PUT", "/platform-record-types/"+f.base.ID.String(), bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	if resp.StatusCode != fiber.StatusBadRequest {
		t.Errorf("status = %d, want 400: re-keying an ancestor whose descendants hold records is destructive", resp.StatusCode)
	}
	if f.types.updateCalls != 0 {
		t.Errorf("repository Update calls = %d, want 0", f.types.updateCalls)
	}
}

// TestDeletePlatformRecordTypeRefusesATypeWithChildren covers the second half of I3.
// A soft-deleted parent is invisible to GetByID, so Ancestors answers "parent
// … not found" and every create, update and transition of every descendant
// fails until the row is un-deleted in SQL.
//
// The single-line mutation that makes this fail: delete the `if
// len(children) > 0` refusal from Delete.
func TestDeletePlatformRecordTypeRefusesATypeWithChildren(t *testing.T) {
	t.Run("a type with children is refused even with no records anywhere", func(t *testing.T) {
		f := platformNewAncestorFixture(0)
		h := NewPlatformRecordTypeHandler(f.types, f.records)

		app := fiber.New()
		app.Use(platformTestActor(platformTestUser()))
		app.Delete("/platform-record-types/:id", h.Delete)

		resp, err := app.Test(httptest.NewRequest("DELETE", "/platform-record-types/"+f.base.ID.String(), nil))
		if err != nil {
			t.Fatalf("app.Test: %v", err)
		}
		if resp.StatusCode != fiber.StatusConflict {
			t.Errorf("status = %d, want 409", resp.StatusCode)
		}
		if f.types.deleteCalls != 0 {
			t.Errorf("repository Delete calls = %d, want 0", f.types.deleteCalls)
		}
		var out struct {
			Error string `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		// The message names the child, so the operator knows what to move.
		if want := f.mid.Key; !bytes.Contains([]byte(out.Error), []byte(want)) {
			t.Errorf("error = %q, want it to name the child type %q", out.Error, want)
		}
	})

	t.Run("a childless, record-free leaf is deletable", func(t *testing.T) {
		f := platformNewAncestorFixture(0)
		f.types.byID = &f.leaf
		h := NewPlatformRecordTypeHandler(f.types, f.records)

		app := fiber.New()
		app.Use(platformTestActor(platformTestUser()))
		app.Delete("/platform-record-types/:id", h.Delete)

		resp, err := app.Test(httptest.NewRequest("DELETE", "/platform-record-types/"+f.leaf.ID.String(), nil))
		if err != nil {
			t.Fatalf("app.Test: %v", err)
		}
		if resp.StatusCode != fiber.StatusOK {
			t.Errorf("status = %d, want 200", resp.StatusCode)
		}
		if f.types.deleteCalls != 1 {
			t.Errorf("repository Delete calls = %d, want 1", f.types.deleteCalls)
		}
	})

	t.Run("a childless leaf that holds records is still refused", func(t *testing.T) {
		f := platformNewAncestorFixture(2)
		f.types.byID = &f.leaf
		h := NewPlatformRecordTypeHandler(f.types, f.records)

		app := fiber.New()
		app.Use(platformTestActor(platformTestUser()))
		app.Delete("/platform-record-types/:id", h.Delete)

		resp, err := app.Test(httptest.NewRequest("DELETE", "/platform-record-types/"+f.leaf.ID.String(), nil))
		if err != nil {
			t.Fatalf("app.Test: %v", err)
		}
		if resp.StatusCode != fiber.StatusConflict {
			t.Errorf("status = %d, want 409", resp.StatusCode)
		}
		if f.types.deleteCalls != 0 {
			t.Errorf("repository Delete calls = %d, want 0", f.types.deleteCalls)
		}
	})
}

// ── I2a: the field kind is validated ────────────────────────────────────────

// TestCreatePlatformFieldDefValidatesTheKind. The single-line mutation that makes it
// fail: drop the `case !models.IsPlatformFieldKind(f.Kind)` arm from
// platformValidateFieldShape.
func TestCreatePlatformFieldDefValidatesTheKind(t *testing.T) {
	typeID := uuid.New()
	stored := models.PlatformRecordType{ID: typeID, Key: "platform_directive", Name: "Directive"}

	post := func(t *testing.T, kind string) (int, *platformFakeTypeRepo) {
		t.Helper()
		types := &platformFakeTypeRepo{byID: &stored, all: []models.PlatformRecordType{stored}}
		h := NewPlatformRecordTypeHandler(types, &platformFakeRecordRepo{})

		app := fiber.New()
		app.Use(platformTestActor(platformTestUser()))
		app.Post("/platform-record-types/:id/fields", h.CreateField)

		body, _ := json.Marshal(map[string]any{"key": "k", "label": "L", "kind": kind})
		req := httptest.NewRequest("POST", "/platform-record-types/"+typeID.String()+"/fields", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test: %v", err)
		}
		return resp.StatusCode, types
	}

	t.Run("an unknown kind is refused with the field-error map", func(t *testing.T) {
		types := &platformFakeTypeRepo{byID: &stored, all: []models.PlatformRecordType{stored}}
		h := NewPlatformRecordTypeHandler(types, &platformFakeRecordRepo{})

		app := fiber.New()
		app.Use(platformTestActor(platformTestUser()))
		app.Post("/platform-record-types/:id/fields", h.CreateField)

		body, _ := json.Marshal(map[string]any{"key": "k", "label": "L", "kind": "drop_down"})
		req := httptest.NewRequest("POST", "/platform-record-types/"+typeID.String()+"/fields", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test: %v", err)
		}
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status = %d, want 400", resp.StatusCode)
		}
		var out struct {
			Success bool              `json:"success"`
			Errors  map[string]string `json:"errors"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if out.Success {
			t.Error("success = true, want false")
		}
		if out.Errors["kind"] == "" {
			t.Errorf("errors = %v, want a message against the kind key", out.Errors)
		}
		if types.createFieldCalls != 0 {
			t.Errorf("CreateFieldDef calls = %d, want 0", types.createFieldCalls)
		}
	})

	t.Run("every one of the configured kinds is accepted", func(t *testing.T) {
		if len(models.PlatformFieldKinds) != 27 {
			t.Fatalf("models.PlatformFieldKinds has %d entries, want the 27 kinds of spec §7.3", len(models.PlatformFieldKinds))
		}
		for _, kind := range models.PlatformFieldKinds {
			status, types := post(t, kind)
			if status != fiber.StatusCreated {
				t.Errorf("kind %q: status = %d, want 201", kind, status)
			}
			if types.createFieldCalls != 1 {
				t.Errorf("kind %q: CreateFieldDef calls = %d, want 1", kind, types.createFieldCalls)
			}
		}
	})

	t.Run("an empty kind is still refused", func(t *testing.T) {
		if status, _ := post(t, ""); status != fiber.StatusBadRequest {
			t.Errorf("status = %d, want 400", status)
		}
	})
}

// ── I6: a parent_record_id the caller may not see is a 404 ──────────────────

// TestCreatePlatformRecordChecksParentVisibility. The single-line mutation that
// makes it fail: delete the `if req.ParentRecordID != nil { … platformLoadRecord …}`
// block from Create.
func TestCreatePlatformRecordChecksParentVisibility(t *testing.T) {
	user := &models.User{ID: uuid.New()} // NOT a super admin: visibility applies
	parent := &models.PlatformRecord{ID: uuid.New(), RecordTypeID: uuid.New(), Reference: "EO-DIR-2026-001"}

	run := func(t *testing.T, visible bool) (int, *platformFakeRecordService) {
		t.Helper()
		visibleIDs := map[uuid.UUID]bool{}
		if visible {
			visibleIDs[parent.ID] = true
		}
		repo := &platformFakeRecordRepo{
			byID:       map[uuid.UUID]*models.PlatformRecord{parent.ID: parent},
			visibleIDs: visibleIDs,
		}
		svc := &platformFakeRecordService{created: &models.PlatformRecord{ID: uuid.New(), Reference: "EO-DIR-2026-002"}}
		h := NewPlatformRecordHandler(svc, nil, repo, &platformFakeTypeRepo{})

		app := fiber.New()
		app.Use(platformTestActor(user))
		app.Post("/platform-records", h.Create)

		body, _ := json.Marshal(models.PlatformRecordCreateRequest{
			RecordTypeID:      uuid.New(),
			ParentRecordID:    &parent.ID,
			ParentLinkTypeKey: "spawned_task",
		})
		req := httptest.NewRequest("POST", "/platform-records", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test: %v", err)
		}
		return resp.StatusCode, svc
	}

	t.Run("a parent the caller cannot see is 404 and the service is never reached", func(t *testing.T) {
		status, svc := run(t, false)
		if status != fiber.StatusNotFound {
			t.Errorf("status = %d, want 404: invisible and absent must be indistinguishable", status)
		}
		if svc.createCalls != 0 {
			t.Errorf("service Create calls = %d, want 0: the record must not be numbered under a parent the caller may not read", svc.createCalls)
		}
	})

	t.Run("a visible parent still creates", func(t *testing.T) {
		status, svc := run(t, true)
		if status != fiber.StatusCreated {
			t.Errorf("status = %d, want 201", status)
		}
		if svc.createCalls != 1 {
			t.Errorf("service Create calls = %d, want 1", svc.createCalls)
		}
	})

	t.Run("no parent at all is unaffected", func(t *testing.T) {
		repo := &platformFakeRecordRepo{visibleIDs: map[uuid.UUID]bool{}}
		svc := &platformFakeRecordService{created: &models.PlatformRecord{ID: uuid.New()}}
		h := NewPlatformRecordHandler(svc, nil, repo, &platformFakeTypeRepo{})

		app := fiber.New()
		app.Use(platformTestActor(user))
		app.Post("/platform-records", h.Create)

		body, _ := json.Marshal(models.PlatformRecordCreateRequest{RecordTypeID: uuid.New()})
		req := httptest.NewRequest("POST", "/platform-records", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test: %v", err)
		}
		if resp.StatusCode != fiber.StatusCreated {
			t.Errorf("status = %d, want 201", resp.StatusCode)
		}
		if svc.createCalls != 1 {
			t.Errorf("service Create calls = %d, want 1", svc.createCalls)
		}
	})
}

// ── I1: the jsonb and date-range filters are reachable ──────────────────────

// TestSearchPlatformRecordsReachesTheBodyOnlyFilters. The single-line mutation that
// makes it fail: remove `r.Post("/search", …)` from RegisterRoutes.
func TestSearchPlatformRecordsReachesTheBodyOnlyFilters(t *testing.T) {
	platformInitValidator(t)
	user := platformTestUser()

	search := func(t *testing.T, body map[string]any, actor *models.User) (int, *platformFakeRecordRepo) {
		t.Helper()
		repo := &platformFakeRecordRepo{listOut: []models.PlatformRecord{}}
		h := NewPlatformRecordHandler(&platformFakeRecordService{}, nil, repo, &platformFakeTypeRepo{})

		app := fiber.New()
		app.Use(platformTestActor(actor))
		// Registered through RegisterRoutes, not hand-mounted: the route's
		// EXISTENCE and its position before /:id are part of what is covered.
		h.RegisterRoutes(app.Group("/platform-records"), platformNoPerm, platformNoTypePerm)

		raw, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", "/platform-records/search", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test: %v", err)
		}
		return resp.StatusCode, repo
	}

	t.Run("a jsonb values filter reaches the repository", func(t *testing.T) {
		status, repo := search(t, map[string]any{
			"values": map[string]any{"committee": "audit", "cycle": float64(3)},
		}, user)
		if status != fiber.StatusOK {
			t.Fatalf("status = %d, want 200: the /:id route matched first, or the route is absent", status)
		}
		if repo.listFilter == nil {
			t.Fatal("the register was never queried")
		}
		if got := repo.listFilter.Values["committee"]; got != "audit" {
			t.Errorf("filter.Values[committee] = %v, want \"audit\": the body-only jsonb filter did not reach the repository", got)
		}
		if got := repo.listFilter.Values["cycle"]; got != float64(3) {
			t.Errorf("filter.Values[cycle] = %v, want 3", got)
		}
	})

	t.Run("a date range reaches the repository", func(t *testing.T) {
		from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		to := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
		status, repo := search(t, map[string]any{
			"created_from": from.Format(time.RFC3339),
			"created_to":   to.Format(time.RFC3339),
			"due_from":     from.Format(time.RFC3339),
			"due_to":       to.Format(time.RFC3339),
		}, user)
		if status != fiber.StatusOK {
			t.Fatalf("status = %d, want 200", status)
		}
		f := repo.listFilter
		if f == nil {
			t.Fatal("the register was never queried")
		}
		for name, got := range map[string]*time.Time{
			"created_from": f.CreatedFrom, "created_to": f.CreatedTo,
			"due_from": f.DueFrom, "due_to": f.DueTo,
		} {
			if got == nil {
				t.Errorf("filter.%s is nil: the body-only date filter did not reach the repository", name)
			}
		}
		if f.CreatedFrom != nil && !f.CreatedFrom.Equal(from) {
			t.Errorf("filter.CreatedFrom = %v, want %v", f.CreatedFrom, from)
		}
	})

	t.Run("the scope fields cannot be set from the body", func(t *testing.T) {
		// A body that tries every server-filled field by its Go name AND by
		// the json name it would have if the json:"-" tag were ever dropped.
		forged := uuid.New()
		status, repo := search(t, map[string]any{
			"IsAdmin": true, "is_admin": true,
			"UserID": forged.String(), "user_id": forged.String(),
			"VisibleToDepartmentIDs":    []string{forged.String()},
			"visible_to_department_ids": []string{forged.String()},
			"RecordID":                  forged.String(), "record_id": forged.String(),
		}, user)
		if status != fiber.StatusOK {
			t.Fatalf("status = %d, want 200", status)
		}
		f := repo.listFilter
		if f == nil {
			t.Fatal("the register was never queried")
		}
		if f.IsAdmin != user.IsSuperAdmin {
			t.Errorf("filter.IsAdmin = %v, want %v (the session's answer, not the body's)", f.IsAdmin, user.IsSuperAdmin)
		}
		if f.UserID != user.ID {
			t.Errorf("filter.UserID = %v, want the authenticated user %v", f.UserID, user.ID)
		}
		if len(f.VisibleToDepartmentIDs) != 0 {
			t.Errorf("filter.VisibleToDepartmentIDs = %v, want the session's (empty) set", f.VisibleToDepartmentIDs)
		}
		if f.RecordID != nil {
			t.Errorf("filter.RecordID = %v, want nil: it is the single-record probe's, not a caller's", f.RecordID)
		}
	})

	t.Run("search clamps the limit like every other list route", func(t *testing.T) {
		status, repo := search(t, map[string]any{"limit": 0}, user)
		if status != fiber.StatusOK {
			t.Fatalf("status = %d, want 200", status)
		}
		if repo.listFilter.Limit < 1 {
			t.Errorf("filter.Limit = %d, want >= 1", repo.listFilter.Limit)
		}
	})
}

// platformTypeRepoAssertion keeps the compiler honest: the fake must still satisfy
// the interface it embeds after the two new methods were added to it.
var _ = func() bool {
	var f platformFakeTypeRepo
	_, _ = f.ChildTypes(context.Background(), uuid.Nil)
	return true
}

// ── closure item 3: RecordID is server-filled too ───────────────────────────

// TestSearchPlatformRecordsCannotSetRecordIDFromAFormBody covers the one
// server-filled field platformScopeFilter did not re-zero.
//
// PlatformRecordFilter.RecordID carries json:"-", so the JSON path above could never
// set it — but POST /platform-records/search is the branch's only body-binding route
// and Fiber's BodyParser decodes an x-www-form-urlencoded body with the `form`
// tag, falling back to the Go FIELD NAME when there is none. `RecordID=<uuid>`
// in a form body therefore did reach the filter. It can only narrow a result
// set and applyPlatformRecordVisibility still runs over whatever it narrows to, so
// this is hardening, not a hole — but a block where three of four fields are
// overwritten is the asymmetry that becomes one.
//
// The single-line mutation that makes this fail: remove
// `filter.RecordID = nil` from platformScopeFilter.
func TestSearchPlatformRecordsCannotSetRecordIDFromAFormBody(t *testing.T) {
	platformInitValidator(t)
	user := &models.User{ID: uuid.New()} // not a super admin
	forged := uuid.New()

	repo := &platformFakeRecordRepo{listOut: []models.PlatformRecord{}}
	h := NewPlatformRecordHandler(&platformFakeRecordService{}, nil, repo, &platformFakeTypeRepo{})

	app := fiber.New()
	app.Use(platformTestActor(user))
	h.RegisterRoutes(app.Group("/platform-records"), platformNoPerm, platformNoTypePerm)

	// The server-filled fields a form body CAN carry, by their Go field name,
	// which is what BodyParser falls back to when there is no `form` tag.
	// VisibleToDepartmentIDs is deliberately absent: it is a []uuid.UUID and
	// BodyParser cannot decode a form value into one at all — such a body is
	// refused outright with 400, so there is nothing to defend there.
	form := url.Values{}
	form.Set("RecordID", forged.String())
	form.Set("IsAdmin", "true")
	form.Set("UserID", forged.String())

	req := httptest.NewRequest("POST", "/platform-records/search", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	f := repo.listFilter
	if f == nil {
		t.Fatal("the register was never queried")
	}
	if f.RecordID != nil {
		t.Errorf("filter.RecordID = %v, want nil: it is the single-record probe's field, not a caller's", f.RecordID)
	}
	if f.IsAdmin {
		t.Error("filter.IsAdmin = true, want false (the session's answer)")
	}
	if f.UserID != user.ID {
		t.Errorf("filter.UserID = %v, want the authenticated user %v", f.UserID, user.ID)
	}
	if len(f.VisibleToDepartmentIDs) != 0 {
		t.Errorf("filter.VisibleToDepartmentIDs = %v, want the session's (empty) set", f.VisibleToDepartmentIDs)
	}
}

// TestPlatformVisibilityProbeStillNarrowsToTheOneRecord is the other half of the
// same change. platformScopeFilter now zeroes RecordID, so platformVisible has to set it
// AFTER that call — and if it ever stops setting it, the probe silently
// becomes "can this caller see ANY record of this type", which is true for
// almost everyone and turns the §7.11 gate into a pass.
//
// The existing visibility tests catch the ordering mistake in the
// can't-see-what-I-should direction; this one asserts the narrowing itself, so
// a probe that drops RecordID is caught positively rather than by inference.
func TestPlatformVisibilityProbeStillNarrowsToTheOneRecord(t *testing.T) {
	user := &models.User{ID: uuid.New()} // not a super admin
	rec := &models.PlatformRecord{ID: uuid.New(), RecordTypeID: uuid.New(), Reference: "EO-DIR-2026-050"}

	repo := &platformFakeRecordRepo{
		byID:       map[uuid.UUID]*models.PlatformRecord{rec.ID: rec},
		visibleIDs: map[uuid.UUID]bool{rec.ID: true},
	}
	h := NewPlatformRecordHandler(&platformFakeRecordService{}, nil, repo, &platformFakeTypeRepo{})

	app := fiber.New()
	app.Use(platformTestActor(user))
	app.Get("/platform-records/:id", h.Get)

	resp, err := app.Test(httptest.NewRequest("GET", "/platform-records/"+rec.ID.String(), nil))
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	f := repo.listFilter
	if f == nil {
		t.Fatal("the visibility probe never reached the register")
	}
	if f.RecordID == nil {
		t.Fatal("the probe carried no RecordID: it asked whether the caller can see ANY record of this type, not this one")
	}
	if *f.RecordID != rec.ID {
		t.Errorf("probe RecordID = %v, want %v", *f.RecordID, rec.ID)
	}
	// And the scope is still the session's, not a default.
	if f.UserID != user.ID {
		t.Errorf("probe UserID = %v, want %v", f.UserID, user.ID)
	}
}
