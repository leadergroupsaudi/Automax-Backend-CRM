package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"sort"
	"strings"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/automax/backend/internal/services"
	"github.com/automax/backend/pkg/constants"
	"github.com/automax/backend/pkg/i18n"
	"github.com/automax/backend/pkg/utils"
	"github.com/automax/backend/pkg/validation"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

// platformDefaultPageLimit and platformMaxPageLimit mirror the repository's own clamp
// (repository/platform_record_repository.go). The handler clamps a SECOND time
// because utils.PaginatedSuccessResponse divides the total by the limit it is
// handed, unguarded (pkg/utils/response.go:165): ?limit=0 reaching it is a
// division by zero, which is a panic, not a 400.
const (
	platformDefaultPageLimit = 20
	platformMaxPageLimit     = 100
)

// PlatformPermissionMiddleware builds the permission guard for one or more
// permission codes — in the server it is authMiddleware.RequirePermission.
// RegisterRoutes takes it as a parameter so the route SET and its ORDER live
// in one place that a test can register on a bare app, instead of being
// spelled out a second time in main.go where nothing checks it.
type PlatformPermissionMiddleware func(permissions ...string) fiber.Handler

// PlatformTypePermissionMiddleware builds §7.11's PER-TYPE guard for one action —
// in the server it is (*middleware.PlatformTypePermission).RequirePlatformTypePermission,
// which resolves the record type this request names and demands
// eo:<type_key>:<action>.
//
// It is a SECOND parameter rather than a wider PlatformPermissionMiddleware because
// the two compose and neither replaces the other: the module-level code says
// the caller may use the Platform module at all, and this says which of its eleven
// record types they may use it on. It is declared here, as a function type,
// so this package does not import internal/middleware — which imports the
// repositories this handler also holds.
type PlatformTypePermissionMiddleware func(action string) fiber.Handler

// PlatformRecordHandler is the HTTP surface of the Platform record engine.
//
// It holds the two services AND the two repositories: the register query
// (List), the ancestry read (Children) and the typed link write have no
// service of their own in Plan 1 — the save pipeline and the transition
// executor are the services, and everything else is a read the repository
// already answers.
type PlatformRecordHandler struct {
	records     repository.PlatformRecordRepository
	types       repository.PlatformRecordTypeRepository
	recordSvc   services.PlatformRecordService
	transitions services.PlatformTransitionService
	escalations repository.PlatformEscalatedRecordsReader
}

func NewPlatformRecordHandler(
	recordSvc services.PlatformRecordService,
	transitions services.PlatformTransitionService,
	records repository.PlatformRecordRepository,
	types repository.PlatformRecordTypeRepository,
) *PlatformRecordHandler {
	return &PlatformRecordHandler{
		recordSvc:   recordSvc,
		transitions: transitions,
		records:     records,
		types:       types,
	}
}

// RegisterRoutes registers the record routes on r.
//
// Fiber matches in REGISTRATION order, so every literal sub-path is registered
// before /:id. Registering GET /:id first would make /platform-records/my-assigned
// resolve to the by-id handler, which would answer 400 for an unparseable id.
//
// There is deliberately no DELETE: repository.PlatformRecordRepository has no Delete
// and the Platform register is a statutory audit trail — what deletion means there
// (soft or hard, across the partitions, with platform_record_links pointing both
// ways, with an issued reference that must never be reused) is a design
// question this plan does not settle.
//
// There is no stats aggregate HERE for the reason there was never one
// anywhere: a count query invented at the HTTP boundary would not respect
// §7.11 row-level visibility the way List does. That objection is about where
// the query is built, so the aggregate lives where the answer is yes -
// repository.ReportAggregate, built from applyPlatformRecordFilters, served
// at POST /admin/reports/aggregate.
func (h *PlatformRecordHandler) RegisterRoutes(r fiber.Router, perm PlatformPermissionMiddleware, typePerm PlatformTypePermissionMiddleware) {
	// THE MODULE-LEVEL CODE STAYS on every route. typePerm NARROWS it: it
	// runs second, reads the user the module-level guard has just loaded into
	// Locals, resolves the record type from the path id or the create body,
	// and refuses a caller who does not hold eo:<type_key>:<action>.
	//
	// The three list routes carry no per-type middleware because a 403 is the
	// wrong answer for a register: they are filtered instead, in the
	// repository (applyPlatformRecordTypePermissions), so a caller sees the types
	// they hold and no others rather than being refused the page.
	//
	// AvailableTransitions is gated too, although it is a read of the same
	// record Get serves. Leaving the one id-carrying read ungated is how a
	// gate ends up with a hole: it would still be covered by the register's
	// filter (it loads the record through platformLoadRecord, which asks List), but
	// that is a 404 where its siblings answer 403, for no reason a reader
	// could reconstruct.
	const (
		view   = models.PlatformTypePermissionView
		create = models.PlatformTypePermissionCreate
		update = models.PlatformTypePermissionUpdate
	)
	r.Post("/", perm("platform:create"), typePerm(create), h.Create)
	r.Get("/", perm("platform:view"), h.List)
	r.Get("/my-assigned", perm("platform:view"), h.MyAssigned)
	r.Get("/tracker", perm("platform:view"), h.TrackerList)
	// Search is the only list route that binds a BODY. It is a literal path
	// and registers before /:id for the same reason my-assigned does.
	r.Post("/search", perm("platform:view"), h.Search)
	r.Post("/names", perm("platform:view"), h.Names)
	r.Get("/directory", perm("platform:view"), h.Directory)
	r.Get("/workflow-states/:workflow_id", perm("platform:view"), h.WorkflowStates)
	r.Get("/:id", perm("platform:view"), typePerm(view), h.Get)
	r.Put("/:id", perm("platform:update"), typePerm(update), h.Update)
	r.Get("/:id/transitions", perm("platform:view"), typePerm(view), h.AvailableTransitions)
	// A transition is a WRITE to the record, so it asks for the type's update
	// code: §7.11 names three per-type actions (view, create, update) and the
	// seed writes exactly those three, so there is no eo:<type_key>:transition
	// to demand and inventing one would name a code no role has ever held.
	r.Post("/:id/transition", perm("platform:transition"), typePerm(update), h.Transition)
	r.Get("/:id/children", perm("platform:view"), typePerm(view), h.Children)
	r.Get("/:id/tree", perm("platform:view"), typePerm(view), h.Tree)
	r.Get("/:id/tracker", perm("platform:view"), typePerm(view), h.Tracker)
	// The audit trail is the record read in full, so it carries exactly the
	// guards GET /:id carries — and, inside the handler, the same
	// record-level gate: these two codes are TYPE-scoped and say nothing
	// about THIS record.
	r.Get("/:id/history", perm("platform:view"), typePerm(view), h.History)
	r.Get("/:id/revisions", perm("platform:view"), typePerm(view), h.Revisions)
	r.Get("/:id/comments", perm("platform:view"), typePerm(view), h.Comments)
	r.Post("/:id/comments", perm("platform:update"), typePerm(update), h.AddComment)
	r.Post("/:id/links", perm("platform:update"), typePerm(update), h.CreateLink)
}

// ── shared plumbing ─────────────────────────────────────────────────────────

// The helpers below may ANSWER the request themselves. Each returns
// (value, ok, err): ok is false when it has written the response, and err is
// what that write returned — nil when it succeeded. The caller writes
//
//	v, ok, err := helper(c)
//	if !ok {
//		return err
//	}
//
// and never returns a non-nil marker to fiber, which would make the global
// error handler write a second response over the first.
//
// The bool is not decoration. utils.ErrorResponse returns NIL when the write
// succeeds, so a helper that handed its refusal back in an error slot alone
// would read as "no problem" at every call site and each handler would carry
// straight on past its own 401 — with, in platformActor's case, a nil actor.

// platformActor reads the authenticated user in the checked form. The engine records
// a creator on every record and resolves "who may run this transition" from
// the actor, so there is no anonymous path through any of these handlers.
func platformActor(c *fiber.Ctx) (*models.User, bool, error) {
	user, ok := c.Locals(constants.ContextKeys.User).(*models.User)
	if !ok || user == nil {
		return nil, false, utils.ErrorResponse(c, fiber.StatusUnauthorized, i18n.T(c.UserContext(), "platform_actor_required"))
	}
	return user, true, nil
}

// platformFieldErrors is the {"success":false,"errors":{field:message},"error":"…"}
// shape the Platform forms read. `errors` is a MAP, and it is the part a form
// needs; `error` is the same refusal as one line.
//
// IT CARRIES BOTH. The map is what a form needs: it puts each message under
// the input that caused it. But `errors` alone is unreadable to anything that
// is not that form, and the Platform client reads `message || error` for the text
// it shows — so a transition refused because an at-state-required field is
// empty (services.PlatformValidationError, raised on a route whose every OTHER
// refusal answers through utils.ErrorResponse and therefore carries `error`)
// showed the user a generic failure with the actual reason present in the
// body and unread. The pilot seeds at-state-required non-file fields, so
// that is reachable, not hypothetical.
//
// The summary is DERIVED from the same map rather than passed in, so the two
// cannot disagree, and it is sorted because Go map order is random and a
// message that changes between two identical requests is a bug report nobody
// can reproduce. It is capped: the point is to name the problem, not to
// re-render the form in a sentence.
func platformFieldErrors(c *fiber.Ctx, fields map[string]string) error {
	return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
		"success": false,
		"errors":  fields,
		"error":   platformFieldErrorSummary(c, fields),
	})
}

// platformFieldErrorSummary renders a field-error map as one human-readable line.
const platformFieldErrorSummaryMax = 3

func platformFieldErrorSummary(c *fiber.Ctx, fields map[string]string) string {
	if len(fields) == 0 {
		// Unreachable through the callers, which all raise at least one
		// field, and kept so the helper is total: a bare "Validation failed"
		// still tells the user what kind of refusal this was.
		return i18n.T(c.UserContext(), "validation_failed")
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, platformFieldErrorSummaryMax)
	for _, k := range keys {
		if len(parts) == platformFieldErrorSummaryMax {
			parts = append(parts, i18n.Tf(c.UserContext(), "platform_and_n_more_fields", len(keys)-platformFieldErrorSummaryMax))
			break
		}
		parts = append(parts, k+": "+fields[k])
	}
	return i18n.Tf(c.UserContext(), "validation_failed_detail", strings.Join(parts, "; "))
}

func platformDuplicateSummary(ctx context.Context, invalid *services.PlatformValidationError) string {
	dup := i18n.T(ctx, "platform_value_not_unique")
	for _, m := range invalid.Fields {
		if m != dup {
			return ""
		}
	}
	name := strings.TrimSpace(invalid.TypeName)
	if i18n.IsArabic(ctx) {
		if ar := strings.TrimSpace(invalid.TypeNameAr); ar != "" {
			name = ar
		}
		if name == "" {
			return i18n.T(ctx, "platform_record_duplicate")
		}
		return i18n.Tf(ctx, "platform_record_type_duplicate", name)
	}
	if name == "" {
		return i18n.T(ctx, "platform_record_duplicate")
	}
	return i18n.Tf(ctx, "platform_record_type_duplicate", strings.ToLower(name))
}

func platformLabelledFieldErrors(c *fiber.Ctx, invalid *services.PlatformValidationError) error {
	ctx := c.UserContext()
	name := func(k string) string {
		if i18n.IsArabic(ctx) {
			if l := strings.TrimSpace(invalid.LabelsAr[k]); l != "" {
				return l
			}
		}
		if l := strings.TrimSpace(invalid.Labels[k]); l != "" {
			return l
		}
		return k
	}
	if summary := platformDuplicateSummary(ctx, invalid); summary != "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"success": false,
			"errors":  invalid.Fields,
			"error":   summary,
		})
	}
	keys := make([]string, 0, len(invalid.Fields))
	for k := range invalid.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var messages []string
	groups := map[string][]string{}
	for _, k := range keys {
		m := invalid.Fields[k]
		if _, ok := groups[m]; !ok {
			messages = append(messages, m)
		}
		groups[m] = append(groups[m], name(k))
	}
	parts := make([]string, 0, platformFieldErrorSummaryMax)
	for i, m := range messages {
		if i == platformFieldErrorSummaryMax {
			parts = append(parts, i18n.Tf(ctx, "platform_and_n_more_fields", len(messages)-platformFieldErrorSummaryMax))
			break
		}
		names := groups[m]
		joined := names[len(names)-1]
		if len(names) > 1 {
			joined = strings.Join(names[:len(names)-1], ", ") + i18n.T(ctx, "platform_fields_and") + joined
		}
		parts = append(parts, joined+": "+m)
	}
	return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
		"success": false,
		"errors":  invalid.Fields,
		"error":   i18n.Tf(ctx, "platform_validation_summary", strings.Join(parts, " ")),
	})
}

// platformServiceError maps a service refusal to its status explicitly. A validation
// failure is never a 500, and a configuration failure is never a 400: a record
// type naming an unregistered capability (services.ErrPlatformUnknownCapability)
// comes back here, is logged by InternalErrorResponse and is answered 500 —
// it is NOT swallowed into an empty list or a success.
func platformServiceError(c *fiber.Ctx, err error) error {
	var invalid *services.PlatformValidationError
	switch {
	case errors.As(err, &invalid):
		if len(invalid.Labels) > 0 {
			return platformLabelledFieldErrors(c, invalid)
		}
		return platformFieldErrors(c, invalid.Fields)
	case errors.Is(err, services.ErrPlatformRecordNotFound):
		return utils.ErrorResponse(c, fiber.StatusNotFound, i18n.T(c.UserContext(), "platform_record_not_found"))
	case errors.Is(err, services.ErrPlatformTransitionNotAvailable):
		return utils.ErrorResponse(c, fiber.StatusConflict, i18n.T(c.UserContext(), "platform_transition_not_available"))
	case errors.Is(err, services.ErrPlatformTransitionBlocked):
		return utils.ErrorResponse(c, fiber.StatusConflict, i18n.T(c.UserContext(), "platform_transition_blocked"))
	case errors.Is(err, services.ErrPlatformTransitionNotPermitted):
		return utils.ErrorResponse(c, fiber.StatusForbidden, i18n.T(c.UserContext(), "platform_transition_not_permitted"))
	case errors.Is(err, services.ErrPlatformUnknownCapability), errors.Is(err, services.ErrPlatformCapabilityConfig):
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "platform_configuration_invalid"))
	default:
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}
}

// platformScopeFilter fills the fields the client must never set: §7.11 row-level
// visibility is decided from the session, not the query string. PlatformRecordFilter
// tags them query:"-" so ?IsAdmin=true cannot reach them, and they are
// assigned here unconditionally so an absent tag could not open them either.
//
// RecordID is zeroed for the SAME reason, so that the block is uniform and no
// server-filled field depends on a struct tag to stay out of a caller's reach.
// It carries json:"-", but POST /platform-records/search is the one route that binds
// a BODY, and Fiber's BodyParser decodes a form-encoded body with the `form`
// tag and falls back to the Go FIELD NAME when there is none — so
// `RecordID=<uuid>` in an x-www-form-urlencoded body did reach it. That is
// hardening rather than a hole (RecordID can only narrow a result set, and
// applyPlatformRecordVisibility still runs over whatever it narrows to), but "the
// three server-filled fields are overwritten and the fourth is not" is the
// kind of asymmetry that becomes a hole when a field is added.
//
// Callers that legitimately set RecordID — platformVisibleScoped's single-record probe —
// must therefore set it AFTER calling this.
func platformScopeFilter(filter *models.PlatformRecordFilter, user *models.User) {
	filter.UserID = user.ID
	filter.IsAdmin = user.IsSuperAdmin
	filter.VisibleToDepartmentIDs = platformUserBodies(user)
	// §7.11's per-type gate, register side. The repository restricts the
	// query to the types these codes grant eo:<type_key>:view on; the route
	// gate (middleware.PlatformTypePermission) answers 403 for a single record and
	// cannot narrow a result set. The codes are set HERE, with the other
	// server-filled fields, so every route that lists — List, Search,
	// MyAssigned, Children and the single-record visibility probe — carries
	// them without each remembering to.
	filter.PermissionCodes = user.PermissionCodes()
	// The oversight grant, derived from the same codes and nowhere else: it
	// lifts the body restriction only; the per-type gate above still applies.
	filter.ViewAllBodies = models.PlatformCanViewAllBodies(filter.PermissionCodes)
	filter.ViewAllClassifications = models.PlatformCanViewAllClassifications(filter.PermissionCodes)
	filter.RecordID = nil
}

// platformUserBodies is every body the user belongs to: the primary department and
// the many-to-many memberships, de-duplicated.
func platformUserBodies(user *models.User) []uuid.UUID {
	seen := map[uuid.UUID]bool{}
	out := []uuid.UUID{}
	add := func(id uuid.UUID) {
		if id == uuid.Nil || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	if user.DepartmentID != nil {
		add(*user.DepartmentID)
	}
	for _, d := range user.Departments {
		add(d.ID)
	}
	return out
}

// platformClampPaging resolves page and limit the way the repository does, and
// returns the values the paginated envelope must be built from. A limit of
// zero never leaves this function.
func platformClampPaging(page, limit int) (int, int) {
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > platformMaxPageLimit {
		limit = platformDefaultPageLimit
	}
	return page, limit
}

// platformParamUUID reads a uuid path parameter, answering 400 rather than letting
// uuid.Nil reach a query.
func platformParamUUID(c *fiber.Ctx, name string) (uuid.UUID, bool, error) {
	id, err := uuid.Parse(c.Params(name))
	if err != nil {
		return uuid.Nil, false, utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_id"))
	}
	return id, true, nil
}

// platformLoadRecord reads a record by id alone and applies §7.11 visibility to the
// single-record read: GetAnyByID crosses every partition and knows nothing
// about who is asking, so a record restricted to a body it does not belong to
// must come back as "not found" here — exactly as List would have hidden it.
// Absence and invisibility deliberately give the same answer, so the endpoint
// cannot be used to probe for references.
func (h *PlatformRecordHandler) platformLoadRecord(c *fiber.Ctx, id uuid.UUID, user *models.User) (*models.PlatformRecord, bool, error) {
	return platformLoadRecordScoped(c, h.records, id, user)
}

// platformLoadRecordScoped is platformLoadRecord with the repository passed in, so a
// handler that is NOT the record handler — the file upload route, which
// writes into a record's own Documenta folder — reaches a record by exactly
// the same rule instead of growing a second, kinder one. The method above is
// kept so this handler's own call sites read unchanged.
func platformLoadRecordScoped(c *fiber.Ctx, records repository.PlatformRecordRepository, id uuid.UUID, user *models.User) (*models.PlatformRecord, bool, error) {
	rec, err := records.GetAnyByID(c.UserContext(), id)
	if err != nil {
		return nil, false, utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}
	if rec == nil {
		return nil, false, utils.ErrorResponse(c, fiber.StatusNotFound, i18n.T(c.UserContext(), "platform_record_not_found"))
	}
	visible, err := platformVisibleScoped(c, records, rec, user)
	if err != nil {
		// A failed visibility probe is an OUTAGE, not an answer. Reporting it
		// as 404 would be safe in direction and badly wrong in meaning: it
		// tells an operator a record was deleted, logs nothing, and makes a
		// database incident look like a data incident.
		return nil, false, utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}
	if !visible {
		return nil, false, utils.ErrorResponse(c, fiber.StatusNotFound, i18n.T(c.UserContext(), "platform_record_not_found"))
	}
	return rec, true, nil
}

// platformVisibleScoped re-asks the register for this one record under the caller's
// scope.
// The visibility rule lives in the repository's WHERE clause and exists in one
// place (applyPlatformRecordVisibility); re-implementing it here against the values
// bag would be a second copy that drifts.
//
// It returns the repository's error rather than folding it into false: "the
// caller may not see this" and "the database did not answer" are different
// facts and must not share a status code.
func platformVisibleScoped(c *fiber.Ctx, records repository.PlatformRecordRepository, rec *models.PlatformRecord, user *models.User) (bool, error) {
	filter := &models.PlatformRecordFilter{
		RecordTypeID: []string{rec.RecordTypeID.String()},
		Limit:        1,
	}
	// Scope FIRST, record id second. platformScopeFilter zeroes RecordID along with
	// the other server-filled fields, so a probe that set it before the call
	// would ask "can this caller see ANY record of this type" — which is true
	// for almost everyone, and would turn this gate into a pass. The order
	// here is load-bearing, which is why it is stated rather than implied.
	platformScopeFilter(filter, user)
	if filter.IsAdmin {
		return true, nil
	}
	filter.RecordID = &rec.ID
	rows, _, err := records.List(c.UserContext(), filter)
	if err != nil {
		return false, err
	}
	return len(rows) > 0, nil
}

func (h *PlatformRecordHandler) WithEscalationFlag(escalations repository.PlatformEscalatedRecordsReader) *PlatformRecordHandler {
	h.escalations = escalations
	return h
}

func (h *PlatformRecordHandler) markEscalated(ctx context.Context, recs ...*models.PlatformRecord) {
	if len(recs) == 0 {
		return
	}
	escalated := map[uuid.UUID]bool{}
	if h.escalations != nil {
		ids := make([]uuid.UUID, 0, len(recs))
		for _, r := range recs {
			if r != nil {
				ids = append(ids, r.ID)
			}
		}
		found, err := h.escalations.EscalatedRecordIDs(ctx, ids)
		if err != nil {
			log.Printf("[EO] reading which records are escalated: %v", err)
		} else {
			escalated = found
		}
	}
	for _, r := range recs {
		if r != nil {
			r.Escalated = escalated[r.ID] || services.PlatformRecordLateEscalated(r)
			r.Late = services.PlatformRecordLate(r)
		}
	}
}

var platformEscalationOnlyKeys = []string{"change_reason", "delay_reason"}

func platformEscalationOnlyErrors(ctx context.Context, values map[string]any) map[string]string {
	errs := map[string]string{}
	for _, key := range platformEscalationOnlyKeys {
		v, ok := values[key]
		if !ok || v == nil {
			continue
		}
		if s, isString := v.(string); isString && strings.TrimSpace(s) == "" {
			continue
		}
		errs[key] = i18n.T(ctx, "platform_"+key+"_not_at_create")
	}
	return errs
}

func (h *PlatformRecordHandler) escalationOnlyErrors(ctx context.Context, typeID uuid.UUID, values map[string]any) map[string]string {
	errs := platformEscalationOnlyErrors(ctx, values)
	if len(errs) == 0 || h.types == nil {
		return errs
	}
	t, err := h.types.GetByID(ctx, typeID)
	if err != nil || t == nil {
		return errs
	}
	fields, err := services.PlatformEffectiveFieldsOf(ctx, h.types, t)
	if err != nil {
		log.Printf("[EO] reading the fields of %s: %v", t.Key, err)
		return errs
	}
	for _, f := range fields {
		if _, refused := errs[f.Key]; refused && f.RecordTypeID == t.ID {
			delete(errs, f.Key)
		}
	}
	return errs
}

func (h *PlatformRecordHandler) Create(c *fiber.Ctx) error {
	user, ok, err := platformActor(c)
	if !ok {
		return err
	}
	var req models.PlatformRecordCreateRequest
	if err := c.BodyParser(&req); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}
	if req.RecordTypeID == uuid.Nil {
		return platformFieldErrors(c, map[string]string{"record_type_id": i18n.T(c.UserContext(), "platform_record_type_required")})
	}
	if errs := h.escalationOnlyErrors(c.UserContext(), req.RecordTypeID, req.Values); len(errs) > 0 {
		return platformFieldErrors(c, errs)
	}
	// A parent_record_id is a READ of that record, and §7.11 applies to it.
	// The service loads the parent with GetAnyByID, which crosses every
	// partition and knows nothing about who is asking — so without this a
	// caller holding eo:create who merely KNOWS an id could parent a record
	// under one that GET /platform-records/:id correctly answers 404 for. Three
	// things follow from that: hierarchical numbering renders the parent's
	// reference INSIDE the child's, disclosing a reference the caller may not
	// read; the child appears in the restricted record's Children; and if the
	// link type sets blocks_parent_closure, an outsider's child blocks another
	// body's record from closing.
	//
	// CreateLink — the sibling write — already resolves both of its endpoints
	// through platformLoadRecord. This is the same check, and deliberately returns
	// the same 404: absence and invisibility stay indistinguishable, as
	// platformLoadRecord's own doc comment requires.
	if req.ParentRecordID != nil {
		if _, visible, loadErr := h.platformLoadRecord(c, *req.ParentRecordID, user); !visible {
			return loadErr
		}
	}
	rec, err := h.recordSvc.Create(c.UserContext(), &req, user)
	if err != nil {
		return platformServiceError(c, err)
	}
	return utils.SuccessResponse(c, fiber.StatusCreated, i18n.T(c.UserContext(), "platform_record_created"), rec)
}

func (h *PlatformRecordHandler) List(c *fiber.Ctx) error {
	user, ok, err := platformActor(c)
	if !ok {
		return err
	}
	var filter models.PlatformRecordFilter
	if err := c.QueryParser(&filter); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}
	return h.list(c, &filter, user)
}

// Search is List with the filter in the REQUEST BODY instead of the query
// string.
//
// It exists because five of PlatformRecordFilter's fields — Values, CreatedFrom,
// CreatedTo, DueFrom, DueTo — are tagged query:"-" and documented "request
// body only", and until this route no Platform endpoint bound a body into an
// PlatformRecordFilter at all: List, MyAssigned and Children all use QueryParser. So
// the repository's jsonb containment predicate (platform_records."values" @> ?::jsonb)
// and its four date predicates could never run, and idx_platform_records_values_gin
// existed to serve a filter nothing could express.
//
// A body, not a longer query string, because a jsonb containment filter is a
// nested object: ?values[a][b]=c has no agreed encoding, and a URL has a
// length limit a saved register view would eventually meet.
//
// It goes through the SAME h.list as the other list routes, so scope filling,
// the limit clamp, sort validation and the response envelope stay in one
// place — including platformScopeFilter, which overwrites the three server-filled
// fields AFTER binding, exactly as it does everywhere else.
func (h *PlatformRecordHandler) Search(c *fiber.Ctx) error {
	user, ok, err := platformActor(c)
	if !ok {
		return err
	}
	var filter models.PlatformRecordFilter
	if err := c.BodyParser(&filter); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}
	return h.list(c, &filter, user)
}

// MyAssigned is List with the actor's id in the assignee filter. It is a
// literal path, so it is registered before /:id.
func (h *PlatformRecordHandler) MyAssigned(c *fiber.Ctx) error {
	user, ok, err := platformActor(c)
	if !ok {
		return err
	}
	var filter models.PlatformRecordFilter
	if err := c.QueryParser(&filter); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}
	// Assigned to ME, whatever the query string said: the route is the
	// statement, not a default the caller may widen.
	filter.AssignedUser = []string{user.ID.String()}
	return h.list(c, &filter, user)
}

func (h *PlatformRecordHandler) list(c *fiber.Ctx, filter *models.PlatformRecordFilter, user *models.User) error {
	if fieldErrs := validation.ValidateStruct(c.UserContext(), filter); len(fieldErrs) > 0 {
		return platformFieldErrors(c, fieldErrs)
	}
	page, limit := platformClampPaging(filter.Page, filter.Limit)
	filter.Page, filter.Limit = page, limit
	platformScopeFilter(filter, user)

	rows, total, err := h.records.List(c.UserContext(), filter)
	if err != nil {
		// An unknown sort_by or sort_dir is the caller's mistake, not the
		// server's: the repository raises it from its allow-list before any
		// query runs. It is matched on the sentinel, because duplicating
		// platformSortColumns here would be a second copy to keep in step. Without
		// this branch, ?sort_by=bogus answers 500 and writes an "internal
		// error" line to the log for somebody's typo.
		if errors.Is(err, repository.ErrPlatformUnsupportedSort) {
			return platformFieldErrors(c, map[string]string{
				"sort_by": i18n.Tf(c.UserContext(), "platform_sort_by_unsupported", strings.Join(repository.PlatformSortKeys(), ", ")),
			})
		}
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}
	if rows == nil {
		rows = []models.PlatformRecord{}
	}
	ptrs := make([]*models.PlatformRecord, len(rows))
	for i := range rows {
		ptrs[i] = &rows[i]
	}
	h.markEscalated(c.UserContext(), ptrs...)
	return utils.PaginatedSuccessResponse(c, rows, page, limit, total)
}

func (h *PlatformRecordHandler) Get(c *fiber.Ctx) error {
	user, ok, err := platformActor(c)
	if !ok {
		return err
	}
	id, ok, err := platformParamUUID(c, "id")
	if !ok {
		return err
	}
	rec, ok, err := h.platformLoadRecord(c, id, user)
	if !ok {
		return err
	}
	h.markEscalated(c.UserContext(), rec)
	if root, err := services.PlatformArchivedBy(c.UserContext(), h.records, h.types, rec); err != nil {
		log.Printf("[EO] reading whether %s is archived: %v", rec.Reference, err)
	} else {
		rec.Archived = root != nil
	}
	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(c.UserContext(), "platform_record_retrieved"), rec)
}

func (h *PlatformRecordHandler) Update(c *fiber.Ctx) error {
	user, ok, err := platformActor(c)
	if !ok {
		return err
	}
	id, ok, err := platformParamUUID(c, "id")
	if !ok {
		return err
	}
	var req models.PlatformRecordUpdateRequest
	if err := c.BodyParser(&req); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}
	// The record is loaded under the CALLER'S SCOPE unconditionally, before
	// anything else. It is not enough to do this only when the body omits
	// record_type_id: that made the visibility gate optional, because the
	// caller chooses whether to supply the field that skips it. Anyone who
	// knew (or guessed) an id and its type could then update a record that
	// GET /platform-records/:id would correctly answer 404 for.
	stored, loaded, loadErr := h.platformLoadRecord(c, id, user)
	if !loaded {
		return loadErr
	}
	// A supplied type that does not match the stored one gets the SAME answer
	// as a record that is not there: a 400 saying "wrong record_type_id"
	// would confirm the record exists and that the guess was close, which is
	// exactly the probing oracle platformLoadRecord's 404 avoids.
	if req.RecordTypeID != uuid.Nil && req.RecordTypeID != stored.RecordTypeID {
		return utils.ErrorResponse(c, fiber.StatusNotFound, i18n.T(c.UserContext(), "platform_record_not_found"))
	}
	// The primary key is composite; the service reads the record with it. It
	// comes from the stored record, never from the request.
	req.RecordTypeID = stored.RecordTypeID

	rec, err := h.recordSvc.Update(c.UserContext(), id, &req, user)
	if err != nil {
		return platformServiceError(c, err)
	}
	h.markEscalated(c.UserContext(), rec)
	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(c.UserContext(), "platform_record_updated"), rec)
}

func (h *PlatformRecordHandler) AvailableTransitions(c *fiber.Ctx) error {
	user, ok, err := platformActor(c)
	if !ok {
		return err
	}
	id, ok, err := platformParamUUID(c, "id")
	if !ok {
		return err
	}
	rec, ok, err := h.platformLoadRecord(c, id, user)
	if !ok {
		return err
	}
	out, err := h.transitions.AvailableTransitions(c.UserContext(), rec, user)
	if err != nil {
		return platformServiceError(c, err)
	}
	if out == nil {
		out = []models.WorkflowTransition{}
	}
	// A blocked move is offered WITH its reason, but the reason is filtered by
	// what this caller may see. Several transitions share the same blockers, so
	// each blocker is probed once.
	probe := platformBlockerProbe{h: h, c: c, user: user, seen: map[platformBlockerKey]bool{}}
	for i := range out {
		if len(out[i].BlockedBy) == 0 {
			continue
		}
		refs, hidden, err := probe.split(out[i].BlockedBy)
		if err != nil {
			return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
		}
		out[i].BlockingReferences, out[i].BlockingHiddenCount = refs, hidden
	}
	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(c.UserContext(), "platform_transitions_retrieved"), out)
}

// platformBlockerKey identifies one blocking child for the probe's cache.
//
// IT IS THE COMPOSITE KEY, both halves, because an Platform record id alone is NOT
// unique: platform_records is partitioned by record_type_id, Postgres requires the
// partition key in every unique constraint, so the primary key is
// (id, record_type_id) and two records in two registers may legitimately
// share an id. (repository.TestPlatformRecordHistoryIsScopedToOneRecord constructs
// exactly that pair on purpose.) Keyed on the bare id, two blockers of one
// parent sharing an id across registers would share ONE cached verdict, and
// whichever was probed first would decide for both — naming a child the
// caller may not see, or counting one it may. Every other composite-key site
// in this package spells both halves out; so does this one.
type platformBlockerKey struct {
	ID     uuid.UUID
	TypeID uuid.UUID
}

// platformBlockerProbe splits blocking children into the ones the caller may open and
// the ones it may not, asking the register's own visibility rule
// (platformVisibleScoped) rather than a copy of it.
type platformBlockerProbe struct {
	h    *PlatformRecordHandler
	c    *fiber.Ctx
	user *models.User
	seen map[platformBlockerKey]bool
}

// split returns the references of the blockers the caller can see, and a COUNT
// of the rest. A blocker the caller cannot see is counted, never named. When
// the caller sees some and not others, it is shown the visible references and
// the count of the remainder, so the total always adds up and nothing hidden
// is identifiable from THIS payload.
//
// THIS IS DEFENCE IN DEPTH, NOT A CONFIDENTIALITY BOUNDARY, and the difference
// matters to anyone relying on it. GET /platform-records/:id serves
// `values.referral_tree`, which names outstanding referral branches by
// reference AND id to any caller entitled to the parent — including branches
// that are §7.11-restricted to a body the caller does not belong to, and
// including the very children counted here (a referral link type carries
// blocks_parent_closure, so an unanswered branch IS a blocker). The record
// detail page loads that payload beside this one. So a caller who is refused a
// name here can, today, read the same reference out of the sibling payload.
//
// The split is still correct in its own layer and is kept: this route must not
// be the one that discloses. But do not read the hidden count as proof that
// the child is concealed from this caller — it is not, on that page, until the
// referral tree is settled. That question is with the client (see
// services/platform_capability_referral_tree.go); until it is answered, treat
// `values.referral_tree` as the disclosure and this count as a second line.
func (p *platformBlockerProbe) split(blocked []models.PlatformRecord) ([]string, int, error) {
	refs := []string{}
	hidden := 0
	for i := range blocked {
		b := &blocked[i]
		key := platformBlockerKey{ID: b.ID, TypeID: b.RecordTypeID}
		visible, known := p.seen[key]
		if !known {
			v, err := platformVisibleScoped(p.c, p.h.records, b, p.user)
			if err != nil {
				return nil, 0, err
			}
			visible = v
			p.seen[key] = v
		}
		if visible {
			refs = append(refs, b.Reference)
		} else {
			hidden++
		}
	}
	return refs, hidden, nil
}

// platformBlockedRefusal is the 409 body of a blocked transition: the fixed sentence
// exactly as before (success, error), with the blockers added BESIDE it.
type platformBlockedRefusal struct {
	Success             bool     `json:"success"`
	Error               string   `json:"error"`
	BlockingReferences  []string `json:"blocking_references"`
	BlockingHiddenCount int      `json:"blocking_hidden_count"`
}

func (h *PlatformRecordHandler) platformBlockedResponse(c *fiber.Ctx, user *models.User, blocked *services.PlatformTransitionBlockedError) error {
	probe := platformBlockerProbe{h: h, c: c, user: user, seen: map[platformBlockerKey]bool{}}
	refs, hidden, err := probe.split(blocked.Blocked)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}
	message := i18n.T(c.UserContext(), "platform_transition_blocked")
	c.Locals(utils.LocalErrorMessage, message)
	return c.Status(fiber.StatusConflict).JSON(platformBlockedRefusal{
		Error: message, BlockingReferences: refs, BlockingHiddenCount: hidden,
	})
}

// platformTransitionRequest is the transition modal's payload: which transition, and
// the comment, attachments and field values its requirements ask for.
type platformTransitionRequest struct {
	TransitionID uuid.UUID `json:"transition_id"`
	models.PlatformTransitionInput
}

func (h *PlatformRecordHandler) Transition(c *fiber.Ctx) error {
	user, ok, err := platformActor(c)
	if !ok {
		return err
	}
	id, ok, err := platformParamUUID(c, "id")
	if !ok {
		return err
	}
	var req platformTransitionRequest
	if err := c.BodyParser(&req); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}
	if req.TransitionID == uuid.Nil {
		return platformFieldErrors(c, map[string]string{"transition_id": i18n.T(c.UserContext(), "platform_transition_required")})
	}
	rec, ok, err := h.platformLoadRecord(c, id, user)
	if !ok {
		return err
	}
	out, err := h.transitions.Execute(c.UserContext(), rec, req.TransitionID, user, req.PlatformTransitionInput)
	if err != nil {
		var blocked *services.PlatformTransitionBlockedError
		if errors.As(err, &blocked) {
			return h.platformBlockedResponse(c, user, blocked)
		}
		return platformServiceError(c, err)
	}
	h.markEscalated(c.UserContext(), out)
	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(c.UserContext(), "platform_transition_executed"), out)
}

// Children lists the direct children of the record in the path.
//
// It goes through List with a parent_record_id filter, NOT through
// repository.PlatformRecordRepository.Children. Children takes no actor and has no
// visibility clause, so serving it raw would mean that seeing a parent yields
// every record beneath it — including the ones §7.11 restricts to a body the
// caller does not belong to. In a register where sensitivity CASCADES down
// the tree, the children are precisely the rows the rule is protecting.
//
// Both queries select on parent_record_id, so this is the same set of records,
// minus the ones the caller may not see.
//
// IT IS PAGINATED, because List is, AND IT SAYS SO. The default page is
// platformDefaultPageLimit (20) and the maximum is platformMaxPageLimit (100), the same
// clamp every other register route carries — so a Directive with 30 Tasks
// answers with 20 of them. That is not a silent truncation: the answer is
// utils.PaginatedSuccessResponse's envelope, which states page, limit,
// total_items and total_pages, so a client is told there are 30 and can ask
// for ?page=2 (or ?limit=100). A bare array here would be the silent one,
// and the cheap-looking "return them all" is worse: the tree is the pilot's
// own fan-out — one Directive spawns a Task per department — and an
// unbounded child list is an unbounded response on a route any register row
// can reach. Pinned by TestPlatformChildrenReportTheFullCountWhenTruncated.
func (h *PlatformRecordHandler) Children(c *fiber.Ctx) error {
	user, ok, err := platformActor(c)
	if !ok {
		return err
	}
	id, ok, err := platformParamUUID(c, "id")
	if !ok {
		return err
	}
	// The parent itself must be visible: the children of a record the caller
	// may not see are not the caller's to enumerate either.
	if _, loaded, loadErr := h.platformLoadRecord(c, id, user); !loaded {
		return loadErr
	}
	var filter models.PlatformRecordFilter
	if err := c.QueryParser(&filter); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}
	// The parent is the route, not a default the caller may widen.
	parentID := id.String()
	filter.ParentID = &parentID
	// h.list validates, clamps page and limit, applies the caller's scope and
	// answers with the paginated envelope — the one place all of that lives.
	return h.list(c, &filter, user)
}

// platformHistoryQuery is the history route's paging.
//
// It is the REGISTER'S shape, not a second convention: the parameters are
// `page` and `limit`, with the same bounds PlatformRecordFilter declares — min 1,
// max platformMaxPageLimit — so a limit above the maximum is the caller's mistake
// answered with a field error, and an absent or zero one falls back to
// platformDefaultPageLimit. The answer is utils.PaginatedSuccessResponse's envelope
// (page, limit, total_items, total_pages), the same one GET /platform-records
// returns. A client that can page the register can page this unchanged.
//
// It is NOT an PlatformRecordFilter: the trail is selected by the record in the
// path and by nothing else, and binding the register's filter here would
// advertise a dozen query parameters that silently do nothing.
// THE `max=100` BELOW IS A LITERAL AND THE STRUCT TAG CANNOT REFERENCE
// platformMaxPageLimit, so nothing in this file links the two. What keeps them
// together is a test, and only that test: TestGetPlatformRecordHistoryIsPagedNewestFirst
// drives the route at platformMaxPageLimit (which must be accepted and passed down)
// and at platformMaxPageLimit+1 (which must be a 400), so changing the constant
// without changing this tag fails one of those two cases. If that test is ever
// weakened to a hard-coded 100 or 101, the link is gone and the tag will drift
// silently — keep it written against the constant.
type platformHistoryQuery struct {
	Page  int `query:"page" json:"page" validate:"omitempty,min=1"`
	Limit int `query:"limit" json:"limit" validate:"omitempty,min=1,max=100"`
}

// History serves one record's audit trail (spec §7.9), newest first.
//
// THE RECORD IS LOADED UNDER THE CALLER'S SCOPE FIRST, and that is the whole
// gate. The route's two permission codes — eo:view and the type's
// eo:<type_key>:view — are TYPE-scoped: they say the caller may see records
// of this register, not that it may see THIS record. §7.11 narrows further,
// and a caller holding both codes but belonging to another body is refused
// the record itself and cannot find it in the register. Serving that caller
// the trail would disclose precisely what §7.11 conceals — every state
// change, every actor, every timestamp, and the record's existence with them.
//
// platformLoadRecord is that rule, asked rather than re-derived: it re-queries the
// register (List under the caller's scope) for this one record, so the
// clause lives in one place. It answers 404 for a record the caller may not
// see AND for one that does not exist, deliberately: a 403 for the first
// would make this route an oracle for which ids exist, and would disagree
// with the 404 GET /platform-records/:id already gives for the same record.
//
// An EMPTY trail is a 200 with an empty list and a zero total. A record with
// no history is a record, not a missing one.
//
// The rows are models.PlatformRecordHistoryEntry: the stored row plus the display
// names its actor and state ids stand for. The consumer cannot resolve them
// itself — no route turns a user id into a name — and the repository batches
// the lookups, so this handler neither resolves nor paginates them a second
// time.
func (h *PlatformRecordHandler) History(c *fiber.Ctx) error {
	user, ok, err := platformActor(c)
	if !ok {
		return err
	}
	id, ok, err := platformParamUUID(c, "id")
	if !ok {
		return err
	}
	// The record first, as Children does: the trail of a record the caller
	// may not see is not the caller's to read either.
	rec, ok, err := h.platformLoadRecord(c, id, user)
	if !ok {
		return err
	}
	var q platformHistoryQuery
	if err := c.QueryParser(&q); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}
	if fieldErrs := validation.ValidateStruct(c.UserContext(), &q); len(fieldErrs) > 0 {
		return platformFieldErrors(c, fieldErrs)
	}
	// Clamped a SECOND time, for the same reason h.list clamps: a limit of
	// zero reaching utils.PaginatedSuccessResponse is a division by zero.
	page, limit := platformClampPaging(q.Page, q.Limit)
	rows, total, err := h.records.History(c.UserContext(), rec.ID, rec.RecordTypeID, page, limit)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}
	if rows == nil {
		// An empty ARRAY, never null: the history tab maps over it.
		rows = []models.PlatformRecordHistoryEntry{}
	}
	h.platformHistoryChanges(c.UserContext(), rec.RecordTypeID, rows)
	return utils.PaginatedSuccessResponse(c, rows, page, limit, total)
}

var platformHistorySkippedKinds = map[string]bool{
	models.PlatformKindAutoNumber:      true,
	models.PlatformKindWorkflowState:   true,
	models.PlatformKindUserDate:        true,
	models.PlatformKindMultiUserStatus: true,
	models.PlatformKindMultiUserAck:    true,
}

func (h *PlatformRecordHandler) platformHistoryChanges(ctx context.Context, typeID uuid.UUID, rows []models.PlatformRecordHistoryEntry) {
	if h.types == nil || len(rows) == 0 {
		return
	}
	t, err := h.types.GetByID(ctx, typeID)
	if err != nil || t == nil {
		return
	}
	fields, err := services.PlatformEffectiveFieldsOf(ctx, h.types, t)
	if err != nil {
		log.Printf("[EO] reading the fields of %s for its history: %v", t.Key, err)
		return
	}
	for i := range rows {
		var before, after map[string]any
		_ = json.Unmarshal(rows[i].OldValues, &before)
		_ = json.Unmarshal(rows[i].NewValues, &after)
		if len(before) == 0 && len(after) == 0 {
			continue
		}
		for _, f := range fields {
			if platformHistorySkippedKinds[f.Kind] || f.Key == "change_reason" {
				continue
			}
			oldV, inOld := before[f.Key]
			newV, inNew := after[f.Key]
			if !inOld && !inNew {
				continue
			}
			rows[i].Changes = append(rows[i].Changes, models.PlatformHistoryChange{
				Key: f.Key, Label: f.Label, LabelAr: f.LabelAr, Kind: f.Kind, Old: oldV, New: newV,
			})
		}
	}
}

// platformLinkRequest asks for one typed link from the record in the path to another
// record.
type platformLinkRequest struct {
	ToRecordID  uuid.UUID `json:"to_record_id"`
	LinkTypeKey string    `json:"link_type_key"`
}

// CreateLink writes a typed link between two existing records (spec §7.6).
//
// It does NOT apply the link type's deadline derivation or sensitivity
// cascade: those are rules of a record's BIRTH under a parent, applied by the
// save pipeline inside the create transaction, and re-applying them to an
// already-numbered record would silently rewrite its due date long after the
// SLA clock on it started. A link added here is a relationship, not a
// re-parenting. What it does enforce is services.ValidateLink — the endpoints'
// types, the cardinality and the duplicate check.
func (h *PlatformRecordHandler) CreateLink(c *fiber.Ctx) error {
	user, ok, err := platformActor(c)
	if !ok {
		return err
	}
	id, ok, err := platformParamUUID(c, "id")
	if !ok {
		return err
	}
	var req platformLinkRequest
	if err := c.BodyParser(&req); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(c.UserContext(), "invalid_request_body"))
	}
	fieldErrs := map[string]string{}
	if req.ToRecordID == uuid.Nil {
		fieldErrs["to_record_id"] = i18n.T(c.UserContext(), "invalid_id")
	}
	if req.LinkTypeKey == "" {
		fieldErrs["link_type_key"] = i18n.T(c.UserContext(), "platform_link_type_required")
	}
	if len(fieldErrs) > 0 {
		return platformFieldErrors(c, fieldErrs)
	}

	from, ok, err := h.platformLoadRecord(c, id, user)
	if !ok {
		return err
	}
	to, ok, err := h.platformLoadRecord(c, req.ToRecordID, user)
	if !ok {
		return err
	}
	lt, err := h.types.GetLinkTypeByKey(c.UserContext(), req.LinkTypeKey)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}
	if lt == nil {
		return platformFieldErrors(c, map[string]string{"link_type_key": i18n.T(c.UserContext(), "platform_link_type_unknown")})
	}
	existing, err := h.records.LinksFrom(c.UserContext(), from.ID)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}
	if err := services.ValidateLink(lt, from, to, existing); err != nil {
		// ValidateLink's refusals are configuration-level statements about
		// this pair ("already linked", "cardinality one"), so they are
		// returned verbatim against the field that caused them.
		return platformFieldErrors(c, map[string]string{"link_type_key": err.Error()})
	}
	link := &models.PlatformRecordLink{
		ID:               uuid.New(),
		FromRecordID:     from.ID,
		FromRecordTypeID: from.RecordTypeID,
		ToRecordID:       to.ID,
		ToRecordTypeID:   to.RecordTypeID,
		LinkTypeKey:      lt.Key,
		CreatedByID:      &user.ID,
	}
	if err := h.records.CreateLink(c.UserContext(), link); err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}
	return utils.SuccessResponse(c, fiber.StatusCreated, i18n.T(c.UserContext(), "platform_link_created"), link)
}
