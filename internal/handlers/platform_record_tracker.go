package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/services"
	"github.com/automax/backend/pkg/i18n"
	"github.com/automax/backend/pkg/utils"
	"github.com/automax/backend/pkg/validation"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

const (
	platformTrackerDepth    = 4
	platformTrackerMaxNodes = 1000

	platformTrackerPlanType       = "platform_execution_plan"
	platformTrackerStageType      = "platform_execution_plan_stage"
	platformTrackerAssignmentType = "platform_assignment"
	platformTrackerTaskType       = "platform_task"
	platformTrackerApprovedState  = "approved"
	platformTrackerClosedState    = "closed"
)

func (h *PlatformRecordHandler) Tracker(c *fiber.Ctx) error {
	user, ok, err := platformActor(c)
	if !ok {
		return err
	}
	id, ok, err := platformParamUUID(c, "id")
	if !ok {
		return err
	}
	root, loaded, loadErr := h.platformLoadRecord(c, id, user)
	if !loaded {
		return loadErr
	}
	tracker, err := h.buildTracker(c.UserContext(), root, user)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(c.UserContext(), "internal_server_error"))
	}
	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(c.UserContext(), "platform_tracker_loaded"), tracker)
}

type platformTrackerLookup struct {
	typeKey map[uuid.UUID]string
	codes   map[uuid.UUID]string
	states  map[uuid.UUID][2]string
	users   map[uuid.UUID]string
	bodies  map[uuid.UUID][2]string
	now     time.Time
}

func (h *PlatformRecordHandler) buildTracker(ctx context.Context, root *models.PlatformRecord, user *models.User) (*models.PlatformExecutionTracker, error) {
	records, _, truncated, err := h.collectDescendants(ctx, root, user, platformTrackerDepth, platformTrackerMaxNodes)
	if err != nil {
		return nil, err
	}
	types, err := h.types.List(ctx)
	if err != nil {
		return nil, err
	}
	lk := &platformTrackerLookup{typeKey: map[uuid.UUID]string{}, now: time.Now()}
	for _, t := range types {
		lk.typeKey[t.ID] = t.Key
	}

	values := make(map[uuid.UUID]map[string]any, len(records))
	var stateIDs, userIDs, bodyIDs []uuid.UUID
	for _, r := range records {
		v := map[string]any{}
		if len(r.Values) > 0 {
			_ = json.Unmarshal(r.Values, &v)
		}
		values[r.ID] = v
		if r.StateID != nil {
			stateIDs = append(stateIDs, *r.StateID)
		}
		if r.AssignedUserID != nil {
			userIDs = append(userIDs, *r.AssignedUserID)
		}
		if r.OwningBodyID != nil {
			bodyIDs = append(bodyIDs, *r.OwningBodyID)
		}
		for _, k := range []string{"assignment_owner", "owner", "approved_by"} {
			if id := platformTrackerUUID(v[k]); id != nil {
				userIDs = append(userIDs, *id)
			}
		}
		for _, k := range []string{"assigned_body", "body"} {
			if id := platformTrackerUUID(v[k]); id != nil {
				bodyIDs = append(bodyIDs, *id)
			}
		}
	}
	if lk.codes, err = h.records.StateCodes(ctx, stateIDs); err != nil {
		return nil, err
	}
	if lk.states, err = h.records.StateNames(ctx, stateIDs); err != nil {
		return nil, err
	}
	if lk.users, err = h.records.UserNames(ctx, userIDs); err != nil {
		return nil, err
	}
	if lk.bodies, err = h.records.BodyNames(ctx, bodyIDs); err != nil {
		return nil, err
	}

	byID := make(map[uuid.UUID]*models.PlatformRecord, len(records))
	for i := range records {
		byID[records[i].ID] = &records[i]
	}

	out := &models.PlatformExecutionTracker{
		Record:                  lk.item(root, values[root.ID]),
		Stages:                  []models.PlatformTrackerStage{},
		AssignmentsWithoutStage: []models.PlatformTrackerItem{},
		DirectTasks:             []models.PlatformTrackerItem{},
		Truncated:               truncated,
	}

	var plan *models.PlatformRecord
	if lk.typeKey[root.RecordTypeID] == platformTrackerPlanType {
		plan = root
	} else {
		for i := range records {
			r := &records[i]
			if lk.typeKey[r.RecordTypeID] != platformTrackerPlanType || r.ParentRecordID == nil || *r.ParentRecordID != root.ID {
				continue
			}
			if plan == nil || lk.code(r) == platformTrackerApprovedState {
				plan = r
			}
		}
	}

	stageIndex := map[uuid.UUID]int{}
	if plan != nil {
		pv := values[plan.ID]
		p := &models.PlatformTrackerPlan{
			ID:           plan.ID,
			Reference:    plan.Reference,
			StateCode:    lk.code(plan),
			Approved:     lk.code(plan) == platformTrackerApprovedState,
			PlanStart:    platformTrackerDate(pv["plan_start"]),
			PlanEnd:      platformTrackerDate(pv["plan_end"]),
			ApprovalDate: platformTrackerDate(pv["approval_date"]),
			ApprovedBy:   lk.person(platformTrackerUUID(pv["approved_by"])),
		}
		p.StateName, p.StateNameAr = lk.stateName(plan)
		out.Plan = p

		cursor := platformTrackerParseDate(p.PlanStart)
		for i := range records {
			r := &records[i]
			if lk.typeKey[r.RecordTypeID] != platformTrackerStageType || r.ParentRecordID == nil || *r.ParentRecordID != plan.ID {
				continue
			}
			sv := values[r.ID]
			st := models.PlatformTrackerStage{
				ID:          r.ID,
				Reference:   r.Reference,
				Order:       len(out.Stages) + 1,
				Stage:       platformTrackerString(sv["stage"]),
				Output:      platformTrackerString(sv["output"]),
				Body:        lk.body(platformTrackerUUID(sv["body"])),
				Assignments: []models.PlatformTrackerItem{},
			}
			if w, ok := platformTrackerNumber(sv["weeks"]); ok {
				st.Weeks = &w
				if cursor != nil {
					start := cursor.Format("2006-01-02")
					end := cursor.AddDate(0, 0, int(w*7)).Format("2006-01-02")
					st.StartDate, st.EndDate = &start, &end
					next := cursor.AddDate(0, 0, int(w*7))
					cursor = &next
				}
			} else {
				cursor = nil
			}
			stageIndex[r.ID] = len(out.Stages)
			out.Stages = append(out.Stages, st)
		}
	}

	assignmentItems := map[uuid.UUID]*models.PlatformTrackerItem{}
	var assignmentOrder []uuid.UUID
	for i := range records {
		r := &records[i]
		if lk.typeKey[r.RecordTypeID] != platformTrackerAssignmentType {
			continue
		}
		it := lk.item(r, values[r.ID])
		assignmentItems[r.ID] = &it
		assignmentOrder = append(assignmentOrder, r.ID)
	}
	for i := range records {
		r := &records[i]
		if lk.typeKey[r.RecordTypeID] != platformTrackerTaskType {
			continue
		}
		it := lk.item(r, values[r.ID])
		out.Summary.Tasks++
		if lk.code(r) == platformTrackerClosedState || r.ClosedAt != nil {
			out.Summary.ClosedTasks++
		}
		if it.Overdue {
			out.Summary.OverdueTasks++
		}
		if r.ParentRecordID != nil {
			if a, ok := assignmentItems[*r.ParentRecordID]; ok {
				a.Tasks = append(a.Tasks, it)
				continue
			}
			if p, ok := byID[*r.ParentRecordID]; ok && lk.typeKey[p.RecordTypeID] == platformTrackerTaskType {
				continue
			}
		}
		out.DirectTasks = append(out.DirectTasks, it)
	}
	for _, id := range assignmentOrder {
		it := assignmentItems[id]
		if it.Tasks == nil {
			it.Tasks = []models.PlatformTrackerItem{}
		}
		out.Summary.Assignments++
		if it.Overdue {
			out.Summary.OverdueAssignments++
		}
		if s := platformTrackerUUID(values[id]["from_stage"]); s != nil {
			if idx, ok := stageIndex[*s]; ok {
				out.Stages[idx].Assignments = append(out.Stages[idx].Assignments, *it)
				continue
			}
		}
		out.AssignmentsWithoutStage = append(out.AssignmentsWithoutStage, *it)
	}
	return out, nil
}

func (lk *platformTrackerLookup) code(r *models.PlatformRecord) string {
	if r.StateID == nil {
		return ""
	}
	return lk.codes[*r.StateID]
}

func (lk *platformTrackerLookup) stateName(r *models.PlatformRecord) (string, string) {
	if r.StateID == nil {
		return "", ""
	}
	s := lk.states[*r.StateID]
	return s[0], s[1]
}

func (lk *platformTrackerLookup) person(id *uuid.UUID) *models.PlatformTrackerPerson {
	if id == nil {
		return nil
	}
	return &models.PlatformTrackerPerson{ID: *id, Name: lk.users[*id]}
}

func (lk *platformTrackerLookup) body(id *uuid.UUID) *models.PlatformTrackerBody {
	if id == nil {
		return nil
	}
	n := lk.bodies[*id]
	return &models.PlatformTrackerBody{ID: *id, Name: n[0], NameAr: n[1]}
}

func (lk *platformTrackerLookup) item(r *models.PlatformRecord, v map[string]any) models.PlatformTrackerItem {
	key := lk.typeKey[r.RecordTypeID]
	it := models.PlatformTrackerItem{
		ID:            r.ID,
		Reference:     r.Reference,
		RecordTypeKey: key,
		SubjectAr:     r.SubjectAr,
		SubjectEn:     r.SubjectEn,
		StateID:       r.StateID,
		StateCode:     lk.code(r),
		StartDate:     platformTrackerDate(v["start_date"]),
		DueDate:       r.DueDate,
		ClosedAt:      r.ClosedAt,
	}
	it.StateName, it.StateNameAr = lk.stateName(r)

	bodyID, ownerID := r.OwningBodyID, r.AssignedUserID
	switch key {
	case platformTrackerAssignmentType:
		it.Description = platformTrackerString(v["scope"])
		if id := platformTrackerUUID(v["assigned_body"]); id != nil {
			bodyID = id
		}
		if id := platformTrackerUUID(v["assignment_owner"]); id != nil {
			ownerID = id
		}
	case platformTrackerTaskType:
		it.Description = platformTrackerString(v["task_text"])
		if id := platformTrackerUUID(v["owner"]); id != nil {
			ownerID = id
		}
	}
	it.Body = lk.body(bodyID)
	it.Responsible = lk.person(ownerID)
	if rate, ok := platformTrackerNumber(v["completion_rate"]); ok {
		it.CompletionRate = &rate
	}
	closed := r.ClosedAt != nil || it.StateCode == platformTrackerClosedState
	it.Overdue = !closed && r.DueDate != nil && r.DueDate.Before(lk.now)
	return it
}

func platformTrackerString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	default:
		return strings.TrimSpace(fmt.Sprint(x))
	}
}

func platformTrackerUUID(v any) *uuid.UUID {
	s := platformTrackerString(v)
	if s == "" {
		return nil
	}
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil {
		return nil
	}
	return &id
}

func platformTrackerNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	}
	return 0, false
}

func platformTrackerDate(v any) *string {
	t := platformTrackerParseDate(platformTrackerStringPtr(v))
	if t == nil {
		return nil
	}
	s := t.Format("2006-01-02")
	return &s
}

func platformTrackerStringPtr(v any) *string {
	s := platformTrackerString(v)
	if s == "" {
		return nil
	}
	return &s
}

func platformTrackerParseDate(s *string) *time.Time {
	if s == nil {
		return nil
	}
	for _, layout := range []string{"2006-01-02", time.RFC3339, time.RFC3339Nano} {
		if t, err := time.Parse(layout, *s); err == nil {
			d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
			return &d
		}
	}
	return nil
}

const (
	platformTrackerStatusNotStarted = "not_started"
	platformTrackerStatusInProgress = "in_progress"
	platformTrackerStatusOverdue    = "overdue"
	platformTrackerStatusDone       = "done"
	platformTrackerMaxAncestors     = 10
)

// platformIsTrackerItem says whether a record type's records belong in the
// cross-register follow-up list.
//
// It asks the TYPE, through the tracker_item capability, rather than matching
// the two type keys this handler used to name. Those keys are an EO pilot's
// vocabulary; a deployment that seeds any other register — this CRM seeds
// eleven — had a "Follow-ups" page in its navigation that answered zero
// records and said nothing about why.
//
// The two legacy keys are still accepted so that an EO database which has not
// yet been marked keeps the list it already had. Marking them is what the
// seed does; this is what covers the gap between deploying and seeding.
func platformIsTrackerItem(t models.PlatformRecordType) bool {
	if t.IsAbstract {
		return false
	}
	if t.Key == platformTrackerAssignmentType || t.Key == platformTrackerTaskType {
		return true
	}
	caps, err := services.CapabilitiesFor(&t)
	if err != nil {
		// A malformed or unknown capability is refused loudly everywhere it
		// matters (saving a record, starting up). Here it must not take the
		// whole follow-up list down with it: the type is left out, and the
		// list still answers for every other register.
		log.Printf("tracker list: reading capabilities of %q failed: %v", t.Key, err)
		return false
	}
	for _, c := range caps {
		if c.Capability.Key() == services.PlatformTrackerItemKey {
			return true
		}
	}
	return false
}

func (h *PlatformRecordHandler) TrackerList(c *fiber.Ctx) error {
	user, ok, err := platformActor(c)
	if !ok {
		return err
	}
	ctx := c.UserContext()
	page, limit := 1, 50
	if raw := c.Query("page"); raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil && n > 0 {
			page = n
		}
	}
	if raw := c.Query("limit"); raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil && n > 0 && n <= platformMaxPageLimit {
			limit = n
		}
	}
	var tf models.PlatformTrackerFilter
	if err := c.QueryParser(&tf); err != nil {
		return utils.ErrorResponse(c, fiber.StatusBadRequest, i18n.T(ctx, "invalid_request_body"))
	}
	if fieldErrs := validation.ValidateStruct(ctx, &tf); len(fieldErrs) > 0 {
		return platformFieldErrors(c, fieldErrs)
	}

	types, err := h.types.List(ctx)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(ctx, "internal_server_error"))
	}
	typeByID := make(map[uuid.UUID]models.PlatformRecordType, len(types))
	var itemTypes []string
	var stageTypeID *uuid.UUID
	for _, t := range types {
		typeByID[t.ID] = t
		if t.Key == platformTrackerStageType {
			id := t.ID
			stageTypeID = &id
		}
		if !platformIsTrackerItem(t) {
			continue
		}
		if len(tf.RecordTypeKey) == 0 || slices.Contains(tf.RecordTypeKey, t.Key) {
			itemTypes = append(itemTypes, t.ID.String())
		}
	}
	if len(itemTypes) == 0 {
		return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(ctx, "platform_tracker_loaded"), fiber.Map{"items": []models.PlatformTrackerRow{}, "total": 0, "page": page, "limit": limit})
	}

	f := models.PlatformRecordFilter{RecordTypeID: itemTypes, Search: c.Query("search"), Page: page, Limit: limit, SortBy: "due_date", SortDir: "asc"}
	f.TrackerStatus = tf.Status
	f.TrackerBody = tf.BodyID
	f.TrackerResponsible = tf.ResponsibleID
	f.DueFrom = platformTrackerParseDate(platformTrackerStringPtr(tf.DueFrom))
	if to := platformTrackerParseDate(platformTrackerStringPtr(tf.DueTo)); to != nil {
		// due_to includes the whole day
		end := to.AddDate(0, 0, 1).Add(-time.Microsecond)
		f.DueTo = &end
	}
	platformScopeFilter(&f, user)
	rows, total, err := h.records.List(ctx, &f)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(ctx, "internal_server_error"))
	}
	items, err := h.trackerRows(ctx, rows, typeByID, stageTypeID)
	if err != nil {
		return utils.InternalErrorResponse(c, err, i18n.T(ctx, "internal_server_error"))
	}
	return utils.SuccessResponse(c, fiber.StatusOK, i18n.T(ctx, "platform_tracker_loaded"), fiber.Map{
		"items": items,
		"total": total,
		"page":  page,
		"limit": limit,
	})
}

func (h *PlatformRecordHandler) trackerRows(ctx context.Context, rows []models.PlatformRecord, typeByID map[uuid.UUID]models.PlatformRecordType, stageTypeID *uuid.UUID) ([]models.PlatformTrackerRow, error) {
	lk := &platformTrackerLookup{typeKey: map[uuid.UUID]string{}, now: time.Now()}
	for id, t := range typeByID {
		lk.typeKey[id] = t.Key
	}
	values := make(map[uuid.UUID]map[string]any, len(rows))
	var stateIDs, userIDs, bodyIDs []uuid.UUID
	for _, r := range rows {
		v := map[string]any{}
		if len(r.Values) > 0 {
			_ = json.Unmarshal(r.Values, &v)
		}
		values[r.ID] = v
		if r.StateID != nil {
			stateIDs = append(stateIDs, *r.StateID)
		}
		if r.AssignedUserID != nil {
			userIDs = append(userIDs, *r.AssignedUserID)
		}
		if r.OwningBodyID != nil {
			bodyIDs = append(bodyIDs, *r.OwningBodyID)
		}
		for _, k := range []string{"assignment_owner", "owner"} {
			if id := platformTrackerUUID(v[k]); id != nil {
				userIDs = append(userIDs, *id)
			}
		}
		if id := platformTrackerUUID(v["assigned_body"]); id != nil {
			bodyIDs = append(bodyIDs, *id)
		}
	}
	var err error
	if lk.codes, err = h.records.StateCodes(ctx, stateIDs); err != nil {
		return nil, err
	}
	if lk.states, err = h.records.StateNames(ctx, stateIDs); err != nil {
		return nil, err
	}
	kinds, err := h.records.StateTypes(ctx, stateIDs)
	if err != nil {
		return nil, err
	}
	if lk.users, err = h.records.UserNames(ctx, userIDs); err != nil {
		return nil, err
	}
	if lk.bodies, err = h.records.BodyNames(ctx, bodyIDs); err != nil {
		return nil, err
	}

	cache := map[uuid.UUID]*models.PlatformRecord{}
	load := func(id uuid.UUID) (*models.PlatformRecord, error) {
		if r, ok := cache[id]; ok {
			return r, nil
		}
		r, err := h.records.GetAnyByID(ctx, id)
		if err != nil {
			return nil, err
		}
		cache[id] = r
		return r, nil
	}
	stageOrder := map[uuid.UUID]int{}

	out := make([]models.PlatformTrackerRow, 0, len(rows))
	for i := range rows {
		r := &rows[i]
		cache[r.ID] = r
		t := typeByID[r.RecordTypeID]
		row := models.PlatformTrackerRow{
			PlatformTrackerItem:    lk.item(r, values[r.ID]),
			RecordTypeName:   t.Name,
			RecordTypeNameAr: t.NameAr,
		}

		root := r
		for n := 0; n < platformTrackerMaxAncestors && root.ParentRecordID != nil; n++ {
			p, err := load(*root.ParentRecordID)
			if err != nil {
				return nil, err
			}
			if p == nil {
				break
			}
			root = p
		}
		rt := typeByID[root.RecordTypeID]
		row.ComesFrom = &models.PlatformTrackerSource{RecordID: root.ID, Reference: root.Reference, TypeKey: rt.Key, TypeName: rt.Name, TypeNameAr: rt.NameAr}

		if sid := platformTrackerUUID(values[r.ID]["from_stage"]); sid != nil && stageTypeID != nil {
			st, err := load(*sid)
			if err != nil {
				return nil, err
			}
			if st != nil {
				if _, ok := stageOrder[st.ID]; !ok && st.ParentRecordID != nil {
					siblings, err := h.records.Children(ctx, *st.ParentRecordID, stageTypeID)
					if err != nil {
						return nil, err
					}
					sort.SliceStable(siblings, func(a, b int) bool { return siblings[a].CreatedAt.Before(siblings[b].CreatedAt) })
					for n, s := range siblings {
						stageOrder[s.ID] = n + 1
					}
				}
				sv := map[string]any{}
				if len(st.Values) > 0 {
					_ = json.Unmarshal(st.Values, &sv)
				}
				row.Stage = &models.PlatformTrackerStageRef{ID: st.ID, Order: stageOrder[st.ID], Name: platformTrackerString(sv["stage"])}
			}
		}

		switch {
		case r.ClosedAt != nil || (r.StateID != nil && kinds[*r.StateID] == "terminal"):
			row.Status = platformTrackerStatusDone
			row.Overdue = false
		case row.Overdue:
			row.Status = platformTrackerStatusOverdue
		case r.StateID == nil || kinds[*r.StateID] == "initial":
			row.Status = platformTrackerStatusNotStarted
		default:
			row.Status = platformTrackerStatusInProgress
		}
		out = append(out, row)
	}
	return out, nil
}
