package services

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
)

var platformEscTestCfg = datatypes.JSON(`{"days":[3,7,14]}`)

type platformEscRecords struct {
	repository.PlatformRecordRepository
	rec     *models.PlatformRecord
	values  map[string]any
	history []models.PlatformRecordHistory
}

func (f *platformEscRecords) GetAnyByID(_ context.Context, _ uuid.UUID) (*models.PlatformRecord, error) {
	return f.rec, nil
}

func (f *platformEscRecords) UpdateValues(_ context.Context, _, _ uuid.UUID, v map[string]any) error {
	f.values = v
	return nil
}

func (f *platformEscRecords) CreateHistory(_ context.Context, h *models.PlatformRecordHistory) error {
	f.history = append(f.history, *h)
	return nil
}

type platformEscTypes struct {
	repository.PlatformRecordTypeRepository
	key string
}

func (f *platformEscTypes) GetByID(_ context.Context, id uuid.UUID) (*models.PlatformRecordType, error) {
	return &models.PlatformRecordType{ID: id, Key: f.key}, nil
}

// platformEscRoleID gives a role code the same id in every fake
func platformEscRoleID(code string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(code))
}

type platformEscUsers struct {
	repository.UserRepository
	byID    map[uuid.UUID]*models.User
	holders map[[2]uuid.UUID][]models.User // by department (uuid.Nil for any) and role
}

func (f *platformEscUsers) FindByID(_ context.Context, id uuid.UUID) (*models.User, error) {
	return f.byID[id], nil
}

func (f *platformEscUsers) FindByDepartmentAndRole(_ context.Context, dept, role *uuid.UUID) ([]models.User, error) {
	var k [2]uuid.UUID
	if dept != nil {
		k[0] = *dept
	}
	if role != nil {
		k[1] = *role
	}
	return f.holders[k], nil
}

type platformEscDepts struct {
	repository.DepartmentRepository
	byID map[uuid.UUID]*models.Department
}

func (f *platformEscDepts) FindByID(_ context.Context, id uuid.UUID) (*models.Department, error) {
	return f.byID[id], nil
}

type platformEscRoles struct {
	repository.RoleRepository
}

func (f *platformEscRoles) FindByCode(_ context.Context, code string) (*models.Role, error) {
	return &models.Role{ID: platformEscRoleID(code), Code: code}, nil
}

type platformEscSender struct {
	to []string
}

func (f *platformEscSender) SendNotification(_ context.Context, _ string, _ *string, _ string, to []string, _, _ []string, _, _ string, _ map[string]string, _ []models.AttachmentData, _ *uuid.UUID, _ *uuid.UUID) (*SendNotificationResult, error) {
	f.to = append(f.to, to...)
	return nil, nil
}

func (f *platformEscSender) SetArContentOnLogs(_ context.Context, _ []uuid.UUID, _, _ string) error {
	return nil
}

func platformEscDaysAgo(days int) *time.Time {
	t := platformSLAEpoch.Add(-time.Duration(days) * 24 * time.Hour)
	return &t
}

func TestDueEscalationTimers(t *testing.T) {
	platformSLAFreezeClock(t)
	due := platformEscDaysAgo(-10)
	day := platformEscalationDay(due)
	cases := []struct {
		name string
		rec  models.PlatformRecord
		want []int
	}{
		{"open, nothing sent yet", models.PlatformRecord{DueDate: due}, []int{3, 7, 14}},
		{"level 1 already sent", models.PlatformRecord{DueDate: due, Values: datatypes.JSON(`{"escalated_for":"` + day + `","escalated_level":1}`)}, []int{7, 14}},
		{"sent for an older due date", models.PlatformRecord{DueDate: due, Values: datatypes.JSON(`{"escalated_for":"2020-01-01","escalated_level":3}`)}, []int{3, 7, 14}},
		{"closed", models.PlatformRecord{DueDate: due, ClosedAt: platformEscDaysAgo(0)}, nil},
		{"no due date", models.PlatformRecord{}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewPlatformDueEscalationCapability().Timers(context.Background(), nil, &tc.rec, platformEscTestCfg)
			if err != nil {
				t.Fatal(err)
			}
			var days []int
			for _, tm := range got {
				days = append(days, int(tm.FireAt.Sub(*due).Hours()/24))
			}
			if !reflect.DeepEqual(days, tc.want) {
				t.Errorf("timers at %v days after due, want %v", days, tc.want)
			}
		})
	}
	for _, bad := range []string{``, `{}`, `{"days":[3,7]}`, `{"days":[7,3,14]}`, `{"days":[3,3,14]}`, `{"days":[-1,3,7]}`, `{"hours":[3,7,14]}`} {
		if _, err := NewPlatformDueEscalationCapability().Validate(context.Background(), nil, &models.PlatformRecord{}, datatypes.JSON(bad)); err == nil {
			t.Errorf("config %q was accepted", bad)
		}
	}
	if _, err := NewPlatformDueEscalationCapability().Validate(context.Background(), nil, &models.PlatformRecord{}, datatypes.JSON(`{"days":[0,7,14]}`)); err != nil {
		t.Errorf("level 1 on the due date itself was refused: %v", err)
	}
}

func TestDueEscalationHandler(t *testing.T) {
	platformSLAFreezeClock(t)
	user := func(email string) *models.User { return &models.User{ID: uuid.New(), Email: email, IsActive: true} }
	manager, supervisor, aboveManager, owner := user("manager@example.test"), user("supervisor@example.test"), user("above@example.test"), user("owner@example.test")
	// people with the Department Manager role, in Legal Affairs and in the department above
	roleManager, roleManagerAbove := user("rolemanager@example.test"), user("rolemanager.above@example.test")
	office := []models.User{*user("office1@example.test"), *user("office2@example.test")}
	above := &models.Department{ID: uuid.New(), Name: "Executive Office", ManagerID: &aboveManager.ID}
	legal := &models.Department{ID: uuid.New(), Name: "Legal Affairs", ManagerID: &manager.ID, SupervisorID: &supervisor.ID, ParentID: &above.ID}
	owner.DepartmentID = &legal.ID

	usersByID := map[uuid.UUID]*models.User{manager.ID: manager, supervisor.ID: supervisor, aboveManager.ID: aboveManager, owner.ID: owner,
		roleManager.ID: roleManager, roleManagerAbove.ID: roleManagerAbove}
	for i := range office {
		usersByID[office[i].ID] = &office[i]
	}

	type setup struct {
		typeKey       string
		values        string
		daysLate      int
		closed        bool
		level         int
		dept          func(d *models.Department)
		above         func(d *models.Department)
		noRoleManager bool
		columns       func(r *models.PlatformRecord)
	}
	run := func(t *testing.T, s setup) (*platformEscRecords, *platformSLATimers, *platformEscSender) {
		if s.typeKey == "" {
			s.typeKey = "platform_assignment"
		}
		if s.values == "" {
			s.values = `{"assigned_body":"` + legal.ID.String() + `","assignment_owner":"` + owner.ID.String() + `"}`
		}
		d, a := *legal, *above
		if s.dept != nil {
			s.dept(&d)
		}
		if s.above != nil {
			s.above(&a)
		}
		managerRole := platformEscRoleID(platformDepartmentManagerRole)
		holders := map[[2]uuid.UUID][]models.User{
			{uuid.Nil, platformEscRoleID(platformExecutiveOfficeRole)}: office,
			{above.ID, managerRole}:                        {*roleManagerAbove},
		}
		if !s.noRoleManager {
			holders[[2]uuid.UUID{legal.ID, managerRole}] = []models.User{*roleManager}
		}
		rec := &models.PlatformRecord{ID: uuid.New(), RecordTypeID: uuid.New(), Reference: "EO-DIR-2026-001-A1", DueDate: platformEscDaysAgo(s.daysLate), Values: datatypes.JSON(s.values)}
		if s.closed {
			rec.ClosedAt = platformEscDaysAgo(0)
		}
		if s.columns != nil {
			s.columns(rec)
		}
		records, timers, sender := &platformEscRecords{rec: rec}, &platformSLATimers{}, &platformEscSender{}
		h := NewPlatformDueEscalationHandler(records, &platformEscTypes{key: s.typeKey}, timers,
			&platformEscUsers{byID: usersByID, holders: holders},
			&platformEscDepts{byID: map[uuid.UUID]*models.Department{legal.ID: &d, above.ID: &a}},
			&platformEscRoles{}, sender)
		payload := datatypes.JSON(fmt.Sprintf(`{"level":%d,"days":[3,7,14]}`, s.level))
		if err := h(context.Background(), models.PlatformTimer{ID: uuid.New(), RecordID: rec.ID, CapabilityKey: PlatformDueEscalationKey, Payload: payload}); err != nil {
			t.Fatal(err)
		}
		sort.Strings(sender.to)
		return records, timers, sender
	}
	officeEmails := []string{"office1@example.test", "office2@example.test"}

	cases := []struct {
		name    string
		s       setup
		want    []string
		history string
	}{
		{"level 1 goes to the department's manager", setup{daysLate: 4, level: 1}, []string{"manager@example.test"}, "Escalation level 1 sent to the direct manager, 4 day(s) late"},
		{"level 1 with no manager saved goes to the Department Manager role", setup{daysLate: 4, level: 1, dept: func(d *models.Department) { d.ManagerID = nil }},
			[]string{"rolemanager@example.test"}, "Escalation level 1 sent to the direct manager, 4 day(s) late"},
		{"level 1 with no manager at all goes to the Executive Office", setup{daysLate: 4, level: 1, dept: func(d *models.Department) { d.ManagerID = nil }, noRoleManager: true},
			officeEmails, "sent to the Executive Office (nobody found for the direct manager)"},
		{"level 2 goes to the department's supervisor", setup{daysLate: 8, level: 2}, []string{"supervisor@example.test"}, "Escalation level 2 sent to the grade above, 8 day(s) late"},
		{"level 2 with no supervisor goes to the manager above", setup{daysLate: 8, level: 2, dept: func(d *models.Department) { d.SupervisorID = nil }}, []string{"above@example.test"}, "sent to the grade above"},
		{"level 2 with no supervisor and no manager saved above goes to the Department Manager role above", setup{daysLate: 8, level: 2,
			dept: func(d *models.Department) { d.SupervisorID = nil }, above: func(d *models.Department) { d.ManagerID = nil }},
			[]string{"rolemanager.above@example.test"}, "sent to the grade above"},
		{"level 2 with nobody above goes to the Executive Office", setup{daysLate: 8, level: 2, dept: func(d *models.Department) { d.SupervisorID, d.ParentID = nil, nil }}, officeEmails, "sent to the Executive Office (nobody found for the grade above)"},
		{"level 3 goes to the Executive Office", setup{daysLate: 15, level: 3}, officeEmails, "Escalation level 3 sent to the Executive Office, 15 day(s) late"},
		{"a task with no department uses its owner's department", setup{typeKey: "platform_task", values: `{"owner":"` + owner.ID.String() + `"}`, daysLate: 4, level: 1}, []string{"manager@example.test"}, "sent to the direct manager"},
		{"a decision goes to its unit's manager", setup{typeKey: "platform_directive", values: `{"record_kind":"decision"}`, daysLate: 4, level: 1,
			columns: func(r *models.PlatformRecord) { r.OwningBodyID, r.AssignedUserID = &legal.ID, &owner.ID }}, []string{"manager@example.test"}, "sent to the direct manager"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			records, _, sender := run(t, tc.s)
			if !reflect.DeepEqual(sender.to, tc.want) {
				t.Errorf("sent to %v, want %v", sender.to, tc.want)
			}
			if records.values[platformEscalatedLevelKey] != tc.s.level || len(records.history) != 1 || !strings.Contains(records.history[0].Comment, tc.history) {
				t.Errorf("values %v history %v", records.values, records.history)
			}
		})
	}

	quiet := []struct {
		name string
		s    setup
	}{
		{"closed first, no escalation", setup{daysLate: 4, level: 1, closed: true}},
		{"level 1 already sent for this due date", setup{daysLate: 4, level: 1, values: `{"assigned_body":"` + legal.ID.String() + `","escalated_for":"` + platformEscalationDay(platformEscDaysAgo(4)) + `","escalated_level":1}`}},
		{"a higher level is due too, so level 1 stays quiet", setup{daysLate: 8, level: 1}},
	}
	for _, tc := range quiet {
		t.Run(tc.name, func(t *testing.T) {
			records, _, sender := run(t, tc.s)
			if len(sender.to) != 0 || records.values != nil || len(records.history) != 0 {
				t.Errorf("sent to %v, values %v, history %v", sender.to, records.values, records.history)
			}
		})
	}

	t.Run("due date moved later, the level waits", func(t *testing.T) {
		records, timers, sender := run(t, setup{daysLate: -1, level: 1})
		if len(sender.to) != 0 || records.values != nil || len(timers.scheduled) != 1 || !timers.scheduled[0].FireAt.Equal(platformEscDaysAgo(-1).AddDate(0, 0, 3)) {
			t.Errorf("sent to %v, scheduled %v", sender.to, timers.scheduled)
		}
	})
}
