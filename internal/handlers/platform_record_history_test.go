package handlers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/automax/backend/internal/middleware"
	"github.com/automax/backend/internal/models"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// ── fake ────────────────────────────────────────────────────────────────────

// platformHistoryRepo is platformFakeRecordRepo with the audit-trail read added. It is a
// SEPARATE type rather than three more fields on the shared fake so that a
// test which does not opt in keeps the embedded interface's nil method — a
// handler that reached History from a route with no business reading it would
// panic rather than quietly succeed.
//
// It pages its own backing slice, so a handler that computed the offset itself
// (or ignored page entirely) shows up in the BODY, not only in the arguments
// it passed down.
type platformHistoryRepo struct {
	platformFakeRecordRepo
	rows []models.PlatformRecordHistoryEntry
	err  error

	calls     int
	gotRecord uuid.UUID
	gotType   uuid.UUID
	gotPage   int
	gotLimit  int
}

func (f *platformHistoryRepo) History(_ context.Context, recordID, recordTypeID uuid.UUID, page, limit int) ([]models.PlatformRecordHistoryEntry, int64, error) {
	f.calls++
	f.gotRecord, f.gotType, f.gotPage, f.gotLimit = recordID, recordTypeID, page, limit
	if f.err != nil {
		return nil, 0, f.err
	}
	total := int64(len(f.rows))
	if page < 1 || limit < 1 {
		// The fake refuses to invent a clamp of its own: a handler that let an
		// unclamped page through must fail here rather than be rescued.
		return nil, total, nil
	}
	start := (page - 1) * limit
	if start >= len(f.rows) {
		return nil, total, nil
	}
	end := start + limit
	if end > len(f.rows) {
		end = len(f.rows)
	}
	return f.rows[start:end], total, nil
}

// ── helpers ─────────────────────────────────────────────────────────────────

const platformHistoryTypeKey = "platform_incoming_correspondence"

// platformHistoryRecord is the record every test here reads the history of.
func platformHistoryRecord() *models.PlatformRecord {
	return &models.PlatformRecord{ID: uuid.New(), RecordTypeID: uuid.New(), Reference: "EO-INC-2026-001"}
}

// platformHistoryRows are n entries NEWEST FIRST, the order the route must preserve.
func platformHistoryRows(rec *models.PlatformRecord, n int) []models.PlatformRecordHistoryEntry {
	out := make([]models.PlatformRecordHistoryEntry, 0, n)
	base := time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		// Built through models.PlatformHistoryEntryOf, the mapper the repository
		// uses, from a STORED row that carries both values diffs — so what
		// the route serves here is what it would serve in production, and
		// TestGetPlatformRecordHistoryDoesNotServeTheValuesDiffs is not asserting
		// against a fixture that simply never held them.
		entry := models.PlatformHistoryEntryOf(models.PlatformRecordHistory{
			ID:           uuid.New(),
			RecordID:     rec.ID,
			RecordTypeID: rec.RecordTypeID,
			Comment:      "entry",
			CreatedAt:    base.Add(-time.Duration(i) * time.Minute),
			OldValues:    datatypes.JSON([]byte(`{"state":"under_review","referral_tree":[{"reference":"IN-2026-0003-R2"}]}`)),
			NewValues:    datatypes.JSON([]byte(`{"state":"approved","referral_tree":[{"reference":"IN-2026-0003-R2"}]}`)),
		})
		entry.PerformedByName = "Officer " + strconv.Itoa(i)
		entry.FromStateName, entry.FromStateNameAr = "Under Review", "قيد المراجعة"
		entry.ToStateName, entry.ToStateNameAr = "Approved", "معتمد"
		out = append(out, entry)
	}
	return out
}

// platformHistoryUser builds a caller holding exactly the codes given, and nothing
// else. It is deliberately NOT a super admin: both gates short-circuit for
// one, which would make every assertion below vacuous.
func platformHistoryUser(codes ...string) *models.User {
	perms := make([]models.Permission, 0, len(codes))
	for _, code := range codes {
		perms = append(perms, models.Permission{Code: code, IsActive: true})
	}
	return &models.User{ID: uuid.New(), Email: "officer@eo.gov", Roles: []models.Role{{Permissions: perms}}}
}

// platformHistoryEnvelope is the paginated envelope, with the raw body beside it so
// a failure prints what the route actually said.
type platformHistoryEnvelope struct {
	Success    bool             `json:"success"`
	Data       []map[string]any `json:"data"`
	Page       int              `json:"page"`
	Limit      int              `json:"limit"`
	TotalItems int64            `json:"total_items"`
	TotalPages int              `json:"total_pages"`

	raw     string
	decoded map[string]json.RawMessage
}

func platformHistoryRead(t *testing.T, resp *http.Response) (string, int) {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(raw), resp.StatusCode
}

func platformHistoryBody(t *testing.T, raw string) platformHistoryEnvelope {
	t.Helper()
	var out platformHistoryEnvelope
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	out.raw = raw
	if err := json.Unmarshal([]byte(raw), &out.decoded); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	return out
}

// platformHistoryApp registers the REAL route set with the REAL per-type gate and a
// module-level guard that grants exactly `granted`.
func platformHistoryApp(repo *platformHistoryRepo, types *platformFakeTypeRepo, user *models.User, granted ...string) *fiber.App {
	gate := middleware.NewPlatformTypePermission(repo, types)
	app := fiber.New()
	app.Use(platformTestActor(user))
	NewPlatformRecordHandler(&platformFakeRecordService{}, nil, repo, types).
		RegisterRoutes(app.Group("/platform-records"), platformPermFor(granted...), gate.RequirePlatformTypePermission)
	return app
}

// ── tests ───────────────────────────────────────────────────────────────────

// TestGetPlatformRecordHistoryRequiresViewCodes drives the REAL guards on the REAL
// route. The audit trail is the record read in full — every state change,
// every actor, every timestamp — so it asks for exactly what
// GET /platform-records/:id asks for: the module code eo:view AND the type's own
// eo:<type_key>:view.
//
// 403 and never 401: the frontend's axios interceptor logs the user out on a
// 401, so a permission refusal answering 401 would end the session.
func TestGetPlatformRecordHistoryRequiresViewCodes(t *testing.T) {
	platformInitValidator(t)
	rec := platformHistoryRecord()
	typeView := models.PlatformTypePermissionCode(platformHistoryTypeKey, models.PlatformTypePermissionView)

	newApp := func(user *models.User, granted ...string) (*fiber.App, *platformHistoryRepo) {
		repo := &platformHistoryRepo{
			platformFakeRecordRepo: platformFakeRecordRepo{
				byID:       map[uuid.UUID]*models.PlatformRecord{rec.ID: rec},
				visibleIDs: map[uuid.UUID]bool{rec.ID: true},
			},
			rows: platformHistoryRows(rec, 3),
		}
		types := &platformFakeTypeRepo{byID: &models.PlatformRecordType{ID: rec.RecordTypeID, Key: platformHistoryTypeKey}}
		return platformHistoryApp(repo, types, user, granted...), repo
	}

	get := func(app *fiber.App) (string, int) {
		t.Helper()
		resp, err := app.Test(httptest.NewRequest("GET", "/platform-records/"+rec.ID.String()+"/history", nil))
		if err != nil {
			t.Fatalf("app.Test: %v", err)
		}
		return platformHistoryRead(t, resp)
	}

	t.Run("refused without the module code eo:view", func(t *testing.T) {
		// The near miss: the caller holds the TYPE's view code, so a route
		// leaning on the per-type gate alone would wave this through.
		user := platformHistoryUser(typeView)
		app, repo := newApp(user, "platform:update", "platform:create")
		body, status := get(app)
		if status != fiber.StatusForbidden {
			t.Fatalf("status = %d, want 403: %s", status, body)
		}
		if repo.calls != 0 {
			t.Errorf("the audit trail was read %d times for a refused caller", repo.calls)
		}
	})

	t.Run("refused without the type's view code", func(t *testing.T) {
		// The other near miss: eo:view plus VIEW on a DIFFERENT register.
		user := platformHistoryUser("platform:view", models.PlatformTypePermissionCode("platform_directive", models.PlatformTypePermissionView))
		app, repo := newApp(user, "platform:view")
		body, status := get(app)
		if status != fiber.StatusForbidden {
			t.Fatalf("status = %d, want 403: %s", status, body)
		}
		if repo.calls != 0 {
			t.Errorf("the audit trail was read %d times for a refused caller", repo.calls)
		}
	})

	t.Run("allowed with both", func(t *testing.T) {
		user := platformHistoryUser("platform:view", typeView)
		app, repo := newApp(user, "platform:view")
		body, status := get(app)
		if status != fiber.StatusOK {
			t.Fatalf("status = %d, want 200 for a caller holding both codes: %s", status, body)
		}
		if repo.calls != 1 {
			t.Errorf("the audit trail was read %d times, want 1", repo.calls)
		}
		if repo.gotRecord != rec.ID || repo.gotType != rec.RecordTypeID {
			t.Errorf("history read for (%s, %s), want (%s, %s)", repo.gotRecord, repo.gotType, rec.ID, rec.RecordTypeID)
		}
	})
}

// TestGetPlatformRecordHistoryIsPagedNewestFirst pins the route's paging to the
// REGISTER'S OWN shape: the parameters are page and limit, the default page is
// platformDefaultPageLimit and the maximum platformMaxPageLimit, the answer is
// utils.PaginatedSuccessResponse's envelope (page, limit, total_items,
// total_pages), and a limit above the maximum is the caller's mistake rather
// than something clamped silently.
//
// A client that can page GET /platform-records must be able to page this without
// learning a second convention.
func TestGetPlatformRecordHistoryIsPagedNewestFirst(t *testing.T) {
	platformInitValidator(t)
	rec := platformHistoryRecord()
	rows := platformHistoryRows(rec, 5)
	typeView := models.PlatformTypePermissionCode(platformHistoryTypeKey, models.PlatformTypePermissionView)

	newApp := func() (*fiber.App, *platformHistoryRepo) {
		repo := &platformHistoryRepo{
			platformFakeRecordRepo: platformFakeRecordRepo{
				byID:       map[uuid.UUID]*models.PlatformRecord{rec.ID: rec},
				visibleIDs: map[uuid.UUID]bool{rec.ID: true},
			},
			rows: rows,
		}
		types := &platformFakeTypeRepo{byID: &models.PlatformRecordType{ID: rec.RecordTypeID, Key: platformHistoryTypeKey}}
		return platformHistoryApp(repo, types, platformHistoryUser("platform:view", typeView), "platform:view"), repo
	}

	get := func(app *fiber.App, query string) (string, int) {
		t.Helper()
		resp, err := app.Test(httptest.NewRequest("GET", "/platform-records/"+rec.ID.String()+"/history"+query, nil))
		if err != nil {
			t.Fatalf("app.Test: %v", err)
		}
		return platformHistoryRead(t, resp)
	}

	t.Run("the default page is the register's", func(t *testing.T) {
		app, repo := newApp()
		body, status := get(app, "")
		if status != fiber.StatusOK {
			t.Fatalf("status = %d, want 200: %s", status, body)
		}
		out := platformHistoryBody(t, body)
		if out.Page != 1 || out.Limit != platformDefaultPageLimit {
			t.Errorf("page/limit = %d/%d, want 1/%d", out.Page, out.Limit, platformDefaultPageLimit)
		}
		if out.TotalItems != 5 || out.TotalPages != 1 {
			t.Errorf("total_items/total_pages = %d/%d, want 5/1", out.TotalItems, out.TotalPages)
		}
		if repo.gotPage != 1 || repo.gotLimit != platformDefaultPageLimit {
			t.Errorf("the repository was asked for page %d limit %d, want 1/%d", repo.gotPage, repo.gotLimit, platformDefaultPageLimit)
		}
		// NEWEST FIRST, in the order the repository handed them over.
		if len(out.Data) != 5 {
			t.Fatalf("data has %d entries, want 5: %s", len(out.Data), out.raw)
		}
		for i := range rows {
			if got, _ := out.Data[i]["id"].(string); got != rows[i].ID.String() {
				t.Fatalf("data[%d].id = %s, want %s — the route must not re-order the trail: %s", i, got, rows[i].ID, out.raw)
			}
		}
	})

	t.Run("page and limit name the same things the register's do", func(t *testing.T) {
		app, repo := newApp()
		body, status := get(app, "?page=2&limit=2")
		if status != fiber.StatusOK {
			t.Fatalf("status = %d, want 200: %s", status, body)
		}
		out := platformHistoryBody(t, body)
		if out.Page != 2 || out.Limit != 2 {
			t.Errorf("page/limit = %d/%d, want 2/2", out.Page, out.Limit)
		}
		if out.TotalItems != 5 || out.TotalPages != 3 {
			t.Errorf("total_items/total_pages = %d/%d, want 5/3", out.TotalItems, out.TotalPages)
		}
		if repo.gotPage != 2 || repo.gotLimit != 2 {
			t.Errorf("the repository was asked for page %d limit %d, want 2/2", repo.gotPage, repo.gotLimit)
		}
		if len(out.Data) != 2 {
			t.Fatalf("data has %d entries, want 2: %s", len(out.Data), out.raw)
		}
		for i, want := range rows[2:4] {
			if got, _ := out.Data[i]["id"].(string); got != want.ID.String() {
				t.Errorf("page 2 data[%d].id = %s, want %s: %s", i, got, want.ID, out.raw)
			}
		}
	})

	t.Run("page=0 and limit=0 are clamped, as the register clamps them", func(t *testing.T) {
		app, repo := newApp()
		body, status := get(app, "?page=0&limit=0")
		if status != fiber.StatusOK {
			t.Fatalf("status = %d, want 200: %s", status, body)
		}
		out := platformHistoryBody(t, body)
		if out.Page != 1 || out.Limit != platformDefaultPageLimit {
			t.Errorf("page/limit = %d/%d, want 1/%d", out.Page, out.Limit, platformDefaultPageLimit)
		}
		if repo.gotLimit < 1 {
			t.Errorf("the repository was asked for limit %d: a zero limit is a division by zero in the envelope", repo.gotLimit)
		}
	})

	// The BOUNDARY, not a number far above it: a declared maximum that drifts
	// from platformMaxPageLimit would still refuse ?limit=5000 while quietly
	// accepting everything between the two, which is the whole of the drift.
	t.Run("a limit above the maximum is refused, not clamped", func(t *testing.T) {
		for _, limit := range []string{strconv.Itoa(platformMaxPageLimit + 1), "5000"} {
			app, repo := newApp()
			body, status := get(app, "?limit="+limit)
			if status != fiber.StatusBadRequest {
				t.Errorf("limit=%s status = %d, want 400 — the declared maximum must be platformMaxPageLimit (%d), the register's own: %s",
					limit, status, platformMaxPageLimit, body)
			}
			if repo.calls != 0 {
				t.Errorf("limit=%s: the audit trail was read %d times for a rejected limit", limit, repo.calls)
			}
		}
	})

	t.Run("the maximum itself is accepted", func(t *testing.T) {
		app, repo := newApp()
		body, status := get(app, "?limit="+strconv.Itoa(platformMaxPageLimit))
		if status != fiber.StatusOK {
			t.Fatalf("limit=%d status = %d, want 200: the route's declared maximum must match the register's: %s",
				platformMaxPageLimit, status, body)
		}
		if repo.gotLimit != platformMaxPageLimit {
			t.Errorf("the repository was asked for limit %d, want %d", repo.gotLimit, platformMaxPageLimit)
		}
	})
}

// TestGetPlatformRecordHistoryServesDisplayNamesBesideTheIDs.
//
// The consumer cannot resolve `performed_by_id`, `from_state_id` or
// `to_state_id` itself: no route turns a user id into a name, so a history tab
// reading this payload alone would render "user 3f2a… moved 9b1c… → 7d4e…".
// The names therefore travel with the rows — and BESIDE the ids, never in
// place of them, because a consumer may legitimately key on an id and an audit
// payload must not lose one.
//
// The state names are bilingual, the convention WorkflowState and PlatformRecordType
// already use (`name` + `name_ar`). The actor's is not: models.User has no
// Arabic name column.
func TestGetPlatformRecordHistoryServesDisplayNamesBesideTheIDs(t *testing.T) {
	platformInitValidator(t)
	rec := platformHistoryRecord()
	rows := platformHistoryRows(rec, 2)
	actor, fromState, toState := uuid.New(), uuid.New(), uuid.New()
	for i := range rows {
		rows[i].PerformedByID = &actor
		rows[i].FromStateID = &fromState
		rows[i].ToStateID = &toState
	}
	repo := &platformHistoryRepo{
		platformFakeRecordRepo: platformFakeRecordRepo{
			byID:       map[uuid.UUID]*models.PlatformRecord{rec.ID: rec},
			visibleIDs: map[uuid.UUID]bool{rec.ID: true},
		},
		rows: rows,
	}
	types := &platformFakeTypeRepo{byID: &models.PlatformRecordType{ID: rec.RecordTypeID, Key: platformHistoryTypeKey}}
	app := platformHistoryApp(repo, types,
		platformHistoryUser("platform:view", models.PlatformTypePermissionCode(platformHistoryTypeKey, models.PlatformTypePermissionView)), "platform:view")

	resp, err := app.Test(httptest.NewRequest("GET", "/platform-records/"+rec.ID.String()+"/history", nil))
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	body, status := platformHistoryRead(t, resp)
	if status != fiber.StatusOK {
		t.Fatalf("status = %d, want 200: %s", status, body)
	}
	out := platformHistoryBody(t, body)
	if len(out.Data) != 2 {
		t.Fatalf("data has %d entries, want 2: %s", len(out.Data), out.raw)
	}
	first := out.Data[0]

	for _, tc := range []struct{ key, want string }{
		{"performed_by_name", rows[0].PerformedByName},
		{"from_state_name", "Under Review"},
		{"from_state_name_ar", "قيد المراجعة"},
		{"to_state_name", "Approved"},
		{"to_state_name_ar", "معتمد"},
	} {
		got, _ := first[tc.key].(string)
		if got != tc.want {
			t.Errorf("data[0].%s = %q, want %q — a history tab has no other way to resolve it: %s",
				tc.key, got, tc.want, out.raw)
		}
	}

	// THE IDS SURVIVE. Replacing them with names would be a lossy change to an
	// audit payload.
	for _, tc := range []struct {
		key  string
		want uuid.UUID
	}{
		{"performed_by_id", actor},
		{"from_state_id", fromState},
		{"to_state_id", toState},
		{"record_id", rec.ID},
	} {
		got, _ := first[tc.key].(string)
		if got != tc.want.String() {
			t.Errorf("data[0].%s = %q, want %q — the names are added beside the ids, not instead of them",
				tc.key, got, tc.want)
		}
	}

	// No Arabic actor name is invented: models.User has no column for one, and
	// a key standing for data that does not exist is a third convention.
	if _, ok := first["performed_by_name_ar"]; ok {
		t.Errorf("performed_by_name_ar is present: models.User has no Arabic name column to fill it from: %s", out.raw)
	}
}

// TestGetPlatformRecordHistoryOnARecordWithNone — Review Focus 3. A record whose
// trail is empty is a record, not a missing one: an empty LIST and a zero
// total, never a 404. The frontend's history tab renders "nothing yet"; a 404
// would render as an error, and would also contradict the 404 this route gives
// for a record the caller may not see.
func TestGetPlatformRecordHistoryOnARecordWithNone(t *testing.T) {
	platformInitValidator(t)
	rec := platformHistoryRecord()
	repo := &platformHistoryRepo{
		platformFakeRecordRepo: platformFakeRecordRepo{
			byID:       map[uuid.UUID]*models.PlatformRecord{rec.ID: rec},
			visibleIDs: map[uuid.UUID]bool{rec.ID: true},
		},
		rows: nil, // the trail is empty
	}
	types := &platformFakeTypeRepo{byID: &models.PlatformRecordType{ID: rec.RecordTypeID, Key: platformHistoryTypeKey}}
	app := platformHistoryApp(repo, types,
		platformHistoryUser("platform:view", models.PlatformTypePermissionCode(platformHistoryTypeKey, models.PlatformTypePermissionView)), "platform:view")

	resp, err := app.Test(httptest.NewRequest("GET", "/platform-records/"+rec.ID.String()+"/history", nil))
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	body, status := platformHistoryRead(t, resp)
	if status != fiber.StatusOK {
		t.Fatalf("status = %d, want 200 — an empty trail is not a missing record: %s", status, body)
	}
	out := platformHistoryBody(t, body)
	if !out.Success {
		t.Errorf("success = false, want true: %s", out.raw)
	}
	if out.TotalItems != 0 || out.TotalPages != 0 {
		t.Errorf("total_items/total_pages = %d/%d, want 0/0", out.TotalItems, out.TotalPages)
	}
	if len(out.Data) != 0 {
		t.Errorf("data = %v, want empty", out.Data)
	}
	// An EMPTY ARRAY, not null: the tab maps over it.
	if raw, ok := out.decoded["data"]; !ok || string(raw) != "[]" {
		t.Errorf("data encoded as %s, want []: a null is a crash in a client that maps over it", raw)
	}
}

// TestGetPlatformRecordHistoryHonoursRowLevelVisibility is the disclosure this route
// would otherwise open.
//
// eo:view and the type's view code are TYPE-scoped: they say the caller may
// see records of this register, not that it may see THIS record. §7.11 narrows
// further — a record restricted with visible_to is shown only to an admin, its
// creator or a member of a matching body. A caller holding both codes but
// belonging to another body is refused the record itself and cannot find it in
// the register, so serving it that record's entire audit trail would disclose
// exactly what §7.11 conceals: every state change, every actor, every
// timestamp, and the fact that the record exists at all.
//
// The gate is the register's own rule, asked through platformLoadRecord — not a
// second copy of it.
func TestGetPlatformRecordHistoryHonoursRowLevelVisibility(t *testing.T) {
	platformInitValidator(t)
	concealed := platformHistoryRecord()
	missing := uuid.New()
	typeView := models.PlatformTypePermissionCode(platformHistoryTypeKey, models.PlatformTypePermissionView)

	newApp := func(visible bool) (*fiber.App, *platformHistoryRepo) {
		seen := map[uuid.UUID]bool{}
		if visible {
			seen[concealed.ID] = true
		}
		repo := &platformHistoryRepo{
			platformFakeRecordRepo: platformFakeRecordRepo{
				byID:       map[uuid.UUID]*models.PlatformRecord{concealed.ID: concealed},
				visibleIDs: seen,
			},
			rows: platformHistoryRows(concealed, 3),
		}
		types := &platformFakeTypeRepo{byID: &models.PlatformRecordType{ID: concealed.RecordTypeID, Key: platformHistoryTypeKey}}
		return platformHistoryApp(repo, types, platformHistoryUser("platform:view", typeView), "platform:view"), repo
	}

	get := func(app *fiber.App, id string) (string, int) {
		t.Helper()
		resp, err := app.Test(httptest.NewRequest("GET", "/platform-records/"+id+"/history", nil))
		if err != nil {
			t.Fatalf("app.Test: %v", err)
		}
		return platformHistoryRead(t, resp)
	}

	t.Run("a record the caller may not see yields no history", func(t *testing.T) {
		app, repo := newApp(false)
		body, status := get(app, concealed.ID.String())
		if status == fiber.StatusOK {
			t.Fatalf("status = 200 for a record §7.11 conceals: the audit trail leaked: %s", body)
		}
		if repo.calls != 0 {
			t.Errorf("the audit trail was read %d times for a record the caller may not see", repo.calls)
		}
		for _, row := range repo.rows {
			if strings.Contains(body, row.ID.String()) {
				t.Errorf("a history row id reached a caller who may not see the record: %s", body)
			}
		}
	})

	// THE STATUS MUST NOT ITSELF DISCLOSE. A concealed record and one that was
	// never issued answer identically — status AND body — or the route becomes
	// an oracle for which ids exist. It is 404 for both, which is what
	// platformLoadRecord already answers for GET /platform-records/:id and what the file
	// routes answer: a 403 here would differ from the record's own read and
	// confirm the id to anyone who compared the two.
	t.Run("a concealed record is indistinguishable from one that does not exist", func(t *testing.T) {
		app, _ := newApp(false)
		concealedBody, concealedStatus := get(app, concealed.ID.String())
		missingBody, missingStatus := get(app, missing.String())
		if concealedStatus != missingStatus {
			t.Fatalf("concealed = %d, non-existent = %d: the status tells an attacker which ids exist",
				concealedStatus, missingStatus)
		}
		if concealedStatus != fiber.StatusNotFound {
			t.Errorf("status = %d, want 404 — the answer GET /platform-records/:id already gives for both", concealedStatus)
		}
		if concealedBody != missingBody {
			t.Errorf("concealed body %s differs from non-existent body %s: the body tells an attacker which ids exist",
				concealedBody, missingBody)
		}
	})

	// The other half, and a real failure if it breaks: a gate written so tight
	// that an officer cannot read the history of a record they CAN open.
	t.Run("a record the caller may see yields its history", func(t *testing.T) {
		app, repo := newApp(true)
		body, status := get(app, concealed.ID.String())
		if status != fiber.StatusOK {
			t.Fatalf("status = %d, want 200 for a record the caller may open: %s", status, body)
		}
		out := platformHistoryBody(t, body)
		if out.TotalItems != 3 || len(out.Data) != 3 {
			t.Errorf("total_items = %d, data = %d entries, want 3 and 3: %s", out.TotalItems, len(out.Data), out.raw)
		}
		if repo.calls != 1 {
			t.Errorf("the audit trail was read %d times, want 1", repo.calls)
		}
	})
}

// TestGetPlatformRecordHistoryDoesNotServeTheValuesDiffs pins what the audit route
// does NOT carry.
//
// platform_record_history stores old_values and new_values — the full jsonb snapshot
// either side of a change. The route serving models.PlatformRecordHistoryEntry once
// embedded the stored row whole, so it shipped both. Nobody asked for them:
// this route's brief is the trail of who moved the record, when, from where to
// where and why, and its one consumer renders exactly that. They are also by
// far the widest thing on the payload (a referral_tree snapshot alone is about
// a kilobyte, twice a row, up to platformMaxPageLimit rows a page) and a second path
// by which a §7.11-restricted record's reference reaches a caller — including
// values the record no longer shows.
//
// So the entry lists its fields instead of embedding the row, and this asserts
// the result at the route: neither KEY appears, and neither does the content
// the fixture puts in them. The rest of the payload is unaffected, which the
// second half checks — an entry stripped of its ids would pass a leak test and
// still be useless.
func TestGetPlatformRecordHistoryDoesNotServeTheValuesDiffs(t *testing.T) {
	platformInitValidator(t)
	rec := platformHistoryRecord()
	repo := &platformHistoryRepo{
		platformFakeRecordRepo: platformFakeRecordRepo{
			byID:       map[uuid.UUID]*models.PlatformRecord{rec.ID: rec},
			visibleIDs: map[uuid.UUID]bool{rec.ID: true},
		},
		rows: platformHistoryRows(rec, 2),
	}
	types := &platformFakeTypeRepo{byID: &models.PlatformRecordType{ID: rec.RecordTypeID, Key: platformHistoryTypeKey}}
	app := platformHistoryApp(repo, types,
		platformHistoryUser("platform:view", models.PlatformTypePermissionCode(platformHistoryTypeKey, models.PlatformTypePermissionView)), "platform:view")

	resp, err := app.Test(httptest.NewRequest("GET", "/platform-records/"+rec.ID.String()+"/history", nil))
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	body, status := platformHistoryRead(t, resp)
	if status != fiber.StatusOK {
		t.Fatalf("status = %d, want 200: %s", status, body)
	}
	out := platformHistoryBody(t, body)
	if len(out.Data) != 2 {
		t.Fatalf("data has %d entries, want 2: %s", len(out.Data), out.raw)
	}
	for i, entry := range out.Data {
		for _, key := range []string{"old_values", "new_values"} {
			if _, present := entry[key]; present {
				t.Errorf("entry %d serves %q: the audit route must carry what the audit view needs and no more (%s)",
					i, key, out.raw)
			}
		}
	}
	// The keys could be renamed rather than dropped, so pin the CONTENT the
	// fixture puts in them too — the reference is the disclosure that matters.
	for _, leaked := range []string{"IN-2026-0003-R2", "referral_tree", "under_review"} {
		if strings.Contains(out.raw, leaked) {
			t.Errorf("the response carries %q out of the stored values diff: %s", leaked, out.raw)
		}
	}
	// And the trail is still a trail: every served key is PRESENT, and the
	// ones the fixture gives a value to CARRY it. Presence alone would pass a
	// mapper (models.PlatformHistoryEntryOf) that declared a field and forgot to
	// copy it, which is the failure mode a by-name copy introduces.
	first := out.Data[0]
	for _, key := range []string{"id", "record_id", "record_type_id", "transition_id",
		"from_state_id", "to_state_id", "performed_by_id", "comment", "is_system_action",
		"created_at", "performed_by_name", "from_state_name", "from_state_name_ar",
		"to_state_name", "to_state_name_ar"} {
		if _, present := first[key]; !present {
			t.Errorf("entry is missing %q: dropping the values diffs must not cost the trail itself (%s)", key, out.raw)
		}
	}
	for key, want := range map[string]any{
		"record_id":        rec.ID.String(),
		"record_type_id":   rec.RecordTypeID.String(),
		"comment":          "entry",
		"is_system_action": false,
		"from_state_name":  "Under Review",
		"to_state_name":    "Approved",
	} {
		if first[key] != want {
			t.Errorf("%s = %v, want %v: the served entry must carry the stored row's value, not a zero one (%s)",
				key, first[key], want, out.raw)
		}
	}
	if id, _ := first["id"].(string); id == "" || id == uuid.Nil.String() {
		t.Errorf("id = %q, want the stored row's: %s", id, out.raw)
	}
	if ts, _ := first["created_at"].(string); !strings.HasPrefix(ts, "2026-11-25T09:00:00") {
		t.Errorf("created_at = %q, want the stored row's timestamp: %s", ts, out.raw)
	}
}
