package middleware

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/automax/backend/pkg/constants"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

// ── fixtures ────────────────────────────────────────────────────────────────

type platformGateRecords struct {
	repository.PlatformRecordRepository
	byID map[uuid.UUID]*models.PlatformRecord
	err  error
}

func (f *platformGateRecords) GetAnyByID(_ context.Context, id uuid.UUID) (*models.PlatformRecord, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.byID[id], nil
}

type platformGateTypes struct {
	repository.PlatformRecordTypeRepository
	byID map[uuid.UUID]*models.PlatformRecordType
	err  error
}

func (f *platformGateTypes) GetByID(_ context.Context, id uuid.UUID) (*models.PlatformRecordType, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.byID[id], nil
}

// platformGateUser is a plain, non-super-admin caller holding exactly `codes`.
// The real middleware short-circuits on IsSuperAdmin, so a test driven by a
// super admin proves nothing about the gate (addendum §5).
func platformGateUser(codes ...string) *models.User {
	perms := make([]models.Permission, 0, len(codes))
	for _, c := range codes {
		perms = append(perms, models.Permission{Code: c, IsActive: true})
	}
	return &models.User{ID: uuid.New(), Roles: []models.Role{{IsActive: true, Permissions: perms}}}
}

// platformGateFixture builds the app the way the server does: the module-level
// permission middleware runs FIRST and leaves the loaded user in Locals, then
// the per-type gate, then the handler. It returns the app and the ids of a
// Directive and a Decision Record.
type platformGateFixture struct {
	app        *fiber.App
	directive  uuid.UUID // a record of type platform_directive
	decision   uuid.UUID // a record of type platform_decision_record
	directiveT uuid.UUID // the platform_directive type id
	decisionT  uuid.UUID // the platform_decision_record type id
	reached    bool      // did the handler run
}

func newPlatformGateFixture(t *testing.T, user *models.User, records *platformGateRecords, types *platformGateTypes) *platformGateFixture {
	t.Helper()
	f := &platformGateFixture{}
	f.directiveT, f.decisionT = uuid.New(), uuid.New()
	f.directive, f.decision = uuid.New(), uuid.New()

	if records == nil {
		records = &platformGateRecords{}
	}
	if records.byID == nil {
		records.byID = map[uuid.UUID]*models.PlatformRecord{
			f.directive: {ID: f.directive, RecordTypeID: f.directiveT},
			f.decision:  {ID: f.decision, RecordTypeID: f.decisionT},
		}
	}
	if types == nil {
		types = &platformGateTypes{}
	}
	if types.byID == nil {
		types.byID = map[uuid.UUID]*models.PlatformRecordType{
			f.directiveT: {ID: f.directiveT, Key: "platform_directive"},
			f.decisionT:  {ID: f.decisionT, Key: "platform_decision_record"},
		}
	}

	gate := NewPlatformTypePermission(records, types)
	app := fiber.New()
	// Stands in for RequirePermission: it leaves the loaded user in Locals,
	// which is the only thing the gate reads about who is calling.
	app.Use(func(c *fiber.Ctx) error {
		if user != nil {
			c.Locals(constants.ContextKeys.User, user)
		}
		return c.Next()
	})
	reached := func(c *fiber.Ctx) error {
		f.reached = true
		return c.SendStatus(fiber.StatusOK)
	}
	app.Get("/platform-records/:id", gate.RequirePlatformTypePermission(models.PlatformTypePermissionView), reached)
	app.Put("/platform-records/:id", gate.RequirePlatformTypePermission(models.PlatformTypePermissionUpdate), reached)
	app.Post("/platform-records", gate.RequirePlatformTypePermission(models.PlatformTypePermissionCreate), reached)
	f.app = app
	return f
}

func (f *platformGateFixture) do(t *testing.T, method, path, body string) int {
	t.Helper()
	f.reached = false
	var req = httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.app.Test(req)
	if err != nil {
		t.Fatalf("app.Test %s %s: %v", method, path, err)
	}
	return resp.StatusCode
}

// ── the gate ────────────────────────────────────────────────────────────────

// TestRequirePlatformTypePermissionRefusesAForeignType is the control spec §7.11
// names and the branch has never had: a user granted Directives must not read
// a Decision Record.
func TestRequirePlatformTypePermissionRefusesAForeignType(t *testing.T) {
	user := platformGateUser("platform:view", "platform:update", models.PlatformTypePermissionCode("platform_directive", models.PlatformTypePermissionView))
	f := newPlatformGateFixture(t, user, nil, nil)

	if got := f.do(t, "GET", "/platform-records/"+f.decision.String(), ""); got != fiber.StatusForbidden {
		t.Errorf("GET a Decision Record as a Directive holder = %d, want 403", got)
	}
	if f.reached {
		t.Error("the handler ran: the gate let a foreign type through")
	}
	// 403, never 401 — the frontend's axios interceptor logs the user out on
	// a 401, so a permission refusal that returns one ends the session.
	if got := f.do(t, "GET", "/platform-records/"+f.decision.String(), ""); got == fiber.StatusUnauthorized {
		t.Error("the gate answered 401; a permission denial must be 403")
	}
}

// TestRequirePlatformTypePermissionAllowsTheGrantedType is the other half: the gate
// must not simply refuse everybody, which is how a mis-spelled code behaves.
func TestRequirePlatformTypePermissionAllowsTheGrantedType(t *testing.T) {
	user := platformGateUser(models.PlatformTypePermissionCode("platform_directive", models.PlatformTypePermissionView))
	f := newPlatformGateFixture(t, user, nil, nil)

	if got := f.do(t, "GET", "/platform-records/"+f.directive.String(), ""); got != fiber.StatusOK {
		t.Fatalf("GET a Directive as a Directive holder = %d, want 200", got)
	}
	if !f.reached {
		t.Error("the handler did not run for the granted type")
	}
}

// TestRequirePlatformTypePermissionIsPerAction: view does not grant update, and the
// gate on a write route asks for update.
func TestRequirePlatformTypePermissionIsPerAction(t *testing.T) {
	viewer := platformGateUser(models.PlatformTypePermissionCode("platform_directive", models.PlatformTypePermissionView))
	f := newPlatformGateFixture(t, viewer, nil, nil)
	if got := f.do(t, "PUT", "/platform-records/"+f.directive.String(), "{}"); got != fiber.StatusForbidden {
		t.Errorf("PUT as a view-only holder = %d, want 403", got)
	}

	writer := platformGateUser(models.PlatformTypePermissionCode("platform_directive", models.PlatformTypePermissionUpdate))
	g := newPlatformGateFixture(t, writer, nil, nil)
	if got := g.do(t, "PUT", "/platform-records/"+g.directive.String(), "{}"); got != fiber.StatusOK {
		t.Errorf("PUT as an update holder = %d, want 200", got)
	}
}

// TestRequirePlatformTypePermissionReadsTheCreateBody: POST /platform-records carries no
// record id, so the type comes from the body's record_type_id. Without this
// the create route is gated on nothing at all.
func TestRequirePlatformTypePermissionReadsTheCreateBody(t *testing.T) {
	user := platformGateUser(models.PlatformTypePermissionCode("platform_directive", models.PlatformTypePermissionCreate))
	f := newPlatformGateFixture(t, user, nil, nil)

	if got := f.do(t, "POST", "/platform-records", `{"record_type_id":"`+f.decision.String()+`"}`); got != fiber.StatusForbidden {
		// the id here is not even a type id; an unresolvable type is a refusal
		t.Errorf("POST naming an unknown type = %d, want 403", got)
	}
	if got := f.do(t, "POST", "/platform-records", `{"record_type_id":"`+f.decisionT.String()+`"}`); got != fiber.StatusForbidden {
		t.Errorf("POST naming a foreign type = %d, want 403", got)
	}
	if f.reached {
		t.Error("the handler ran for a type the caller may not create")
	}
	if got := f.do(t, "POST", "/platform-records", `{"record_type_id":"`+f.directiveT.String()+`"}`); got != fiber.StatusOK {
		t.Errorf("POST naming the granted type = %d, want 200", got)
	}
}

// TestPlatformTypePermissionSuperAdminBypasses, as everywhere else in this codebase.
func TestPlatformTypePermissionSuperAdminBypasses(t *testing.T) {
	admin := &models.User{ID: uuid.New(), IsSuperAdmin: true}
	f := newPlatformGateFixture(t, admin, nil, nil)

	if got := f.do(t, "GET", "/platform-records/"+f.decision.String(), ""); got != fiber.StatusOK {
		t.Errorf("GET as super admin = %d, want 200", got)
	}
	if got := f.do(t, "POST", "/platform-records", `{"record_type_id":"`+f.decisionT.String()+`"}`); got != fiber.StatusOK {
		t.Errorf("POST as super admin = %d, want 200", got)
	}
}

// TestPlatformTypePermissionFailsClosed covers the three ways the gate can be asked
// a question it cannot answer. Each must refuse, and none may answer 401.
func TestPlatformTypePermissionFailsClosed(t *testing.T) {
	t.Run("no authenticated user in Locals", func(t *testing.T) {
		f := newPlatformGateFixture(t, nil, nil, nil)
		if got := f.do(t, "GET", "/platform-records/"+f.directive.String(), ""); got != fiber.StatusForbidden {
			t.Errorf("status = %d, want 403: the gate must not run open when it cannot see who is calling", got)
		}
		if f.reached {
			t.Error("the handler ran with no user")
		}
	})

	t.Run("the record's type is not in the catalogue", func(t *testing.T) {
		user := platformGateUser(models.PlatformTypePermissionCode("platform_directive", models.PlatformTypePermissionView))
		f := newPlatformGateFixture(t, user, nil, &platformGateTypes{byID: map[uuid.UUID]*models.PlatformRecordType{}})
		if got := f.do(t, "GET", "/platform-records/"+f.directive.String(), ""); got != fiber.StatusForbidden {
			t.Errorf("status = %d, want 403 for a type that cannot be resolved", got)
		}
	})

	t.Run("the register is down", func(t *testing.T) {
		user := platformGateUser(models.PlatformTypePermissionCode("platform_directive", models.PlatformTypePermissionView))
		f := newPlatformGateFixture(t, user, &platformGateRecords{err: errors.New("boom")}, nil)
		got := f.do(t, "GET", "/platform-records/"+f.directive.String(), "")
		if got != fiber.StatusInternalServerError {
			t.Errorf("status = %d, want 500: a failed lookup is an outage, not an answer", got)
		}
		if f.reached {
			t.Error("the handler ran after the lookup failed")
		}
	})
}

// TestPlatformTypePermissionPassesThroughWhatTheHandlerAnswers: the gate must not
// turn a missing record or an unparseable id into its own answer, or the
// endpoint's 404/400 contract changes shape.
func TestPlatformTypePermissionPassesThroughWhatTheHandlerAnswers(t *testing.T) {
	user := platformGateUser(models.PlatformTypePermissionCode("platform_directive", models.PlatformTypePermissionView))
	f := newPlatformGateFixture(t, user, nil, nil)

	if got := f.do(t, "GET", "/platform-records/"+uuid.New().String(), ""); got != fiber.StatusNotFound {
		t.Errorf("GET an unknown id = %d, want 404", got)
	}
	if f.reached {
		t.Error("the handler ran for a record that does not exist")
	}
	// An unparseable id is the HANDLER's 400 (invalid_id); the gate has no
	// type to check and must not mask it.
	if got := f.do(t, "GET", "/platform-records/not-a-uuid", ""); got != fiber.StatusOK {
		t.Errorf("GET an unparseable id reached the handler with %d; the gate must leave the 400 to it", got)
	}
	// A create body with no record_type_id is likewise the handler's 400.
	if got := f.do(t, "POST", "/platform-records", `{}`); got != fiber.StatusOK {
		t.Errorf("POST with no record_type_id = %d; the gate must leave the field error to the handler", got)
	}
}
