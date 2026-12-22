package services

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"

	"github.com/automax/backend/internal/config"
	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
)

type platformLadderRecords struct {
	repository.PlatformRecordRepository
	values  map[string]any
	updated *models.PlatformRecord
	history []models.PlatformRecordHistory
}

func (f *platformLadderRecords) UpdateValues(_ context.Context, _, _ uuid.UUID, v map[string]any) error {
	f.values = v
	return nil
}

func (f *platformLadderRecords) Transaction(_ context.Context, fn func(repository.PlatformRecordRepository, repository.PlatformRecordTypeRepository, repository.PlatformTimerRepository) error) error {
	return fn(f, nil, nil)
}

func (f *platformLadderRecords) LockForUpdate(_ context.Context, id, typeID uuid.UUID) (*models.PlatformRecord, error) {
	return &models.PlatformRecord{ID: id, RecordTypeID: typeID}, nil
}

func (f *platformLadderRecords) Update(_ context.Context, rec *models.PlatformRecord) error {
	f.updated = rec
	return nil
}

func (f *platformLadderRecords) CreateHistory(_ context.Context, h *models.PlatformRecordHistory) error {
	f.history = append(f.history, *h)
	return nil
}

type platformLadderDepts struct {
	repository.DepartmentRepository
	byID map[uuid.UUID]*models.Department
}

func (f *platformLadderDepts) FindByID(_ context.Context, id uuid.UUID) (*models.Department, error) {
	return f.byID[id], nil
}

type platformLadderTypes struct {
	repository.PlatformRecordTypeRepository
	known map[uuid.UUID]bool
}

func (f *platformLadderTypes) GetByID(_ context.Context, id uuid.UUID) (*models.PlatformRecordType, error) {
	if !f.known[id] {
		return nil, nil
	}
	return &models.PlatformRecordType{ID: id}, nil
}

func TestMoveLateRecordUpTheLadder(t *testing.T) {
	platformSLAFreezeClock(t)
	day := 24 * time.Hour
	legal := &models.Department{ID: uuid.New(), Name: "Legal Affairs"}
	eo := &models.Department{ID: uuid.New(), Name: "Executive Office"}
	sec := &models.Department{ID: uuid.New(), Name: "HE Secretaries"}
	he := &models.Department{ID: uuid.New(), Name: "H.E."}
	ladder := []*models.Department{eo, sec, he}
	days := []int{3, 7, 14}
	depts := &platformLadderDepts{byID: map[uuid.UUID]*models.Department{legal.ID: legal, eo.ID: eo, sec.ID: sec, he.ID: he}}

	due := func(daysLate int) *time.Time {
		d := platformSLAEpoch.Add(-time.Duration(daysLate) * day)
		return &d
	}
	withBody := func(id uuid.UUID) datatypes.JSON {
		return datatypes.JSON(`{"assigned_body":"` + id.String() + `"}`)
	}

	cases := []struct {
		name      string
		rec       models.PlatformRecord
		wantValue string
		wantOwner *uuid.UUID
	}{
		{"not late enough", models.PlatformRecord{DueDate: due(2), Values: withBody(legal.ID)}, "", nil},
		{"3 days late goes to Executive Office", models.PlatformRecord{DueDate: due(3), Values: withBody(legal.ID)}, eo.ID.String(), nil},
		{"7 days late goes to HE Secretaries", models.PlatformRecord{DueDate: due(8), OwningBodyID: &eo.ID}, "", &sec.ID},
		{"14 days late goes to H.E.", models.PlatformRecord{DueDate: due(20), Values: withBody(legal.ID)}, he.ID.String(), nil},
		{"already higher, stays", models.PlatformRecord{DueDate: due(8), OwningBodyID: &he.ID}, "", nil},
		{"no department, stays", models.PlatformRecord{DueDate: due(20)}, "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			records := &platformLadderRecords{}
			s := &EscalationGroupService{platformRecords: records, departments: depts}
			tc.rec.ID, tc.rec.RecordTypeID, tc.rec.Reference = uuid.New(), uuid.New(), "EO-DIR-2026-001-A1"
			if err := s.moveUp(context.Background(), tc.rec, ladder, days); err != nil {
				t.Fatal(err)
			}
			moved := tc.wantValue != "" || tc.wantOwner != nil
			if got, _ := records.values["assigned_body"].(string); got != tc.wantValue {
				t.Errorf("assigned_body %q, want %q", got, tc.wantValue)
			}
			if tc.wantOwner != nil && (records.updated == nil || records.updated.OwningBodyID == nil || *records.updated.OwningBodyID != *tc.wantOwner) {
				t.Errorf("owning body %v, want %v", records.updated, *tc.wantOwner)
			}
			if tc.wantOwner == nil && records.updated != nil {
				t.Errorf("owning body changed to %v", records.updated.OwningBodyID)
			}
			if moved != (len(records.history) == 1) {
				t.Errorf("history %v", records.history)
			}
		})
	}

	t.Run("history says where it moved", func(t *testing.T) {
		records := &platformLadderRecords{}
		s := &EscalationGroupService{platformRecords: records, departments: depts}
		rec := models.PlatformRecord{ID: uuid.New(), RecordTypeID: uuid.New(), DueDate: due(3), Values: withBody(legal.ID)}
		if err := s.moveUp(context.Background(), rec, ladder, days); err != nil {
			t.Fatal(err)
		}
		if len(records.history) != 1 || records.history[0].Comment != "Escalated 3 days late: moved from Legal Affairs to Executive Office" || !records.history[0].IsSystemAction {
			t.Errorf("history %v", records.history)
		}
	})

	t.Run("days come from the settings", func(t *testing.T) {
		records := &platformLadderRecords{}
		s := &EscalationGroupService{platformRecords: records, departments: depts}
		rec := models.PlatformRecord{ID: uuid.New(), RecordTypeID: uuid.New(), DueDate: due(2), Values: withBody(legal.ID)}
		if err := s.moveUp(context.Background(), rec, ladder, []int{1, 2, 5}); err != nil {
			t.Fatal(err)
		}
		if got, _ := records.values["assigned_body"].(string); got != sec.ID.String() {
			t.Errorf("2 days late with 1,2,5 should go to HE Secretaries, got %q", got)
		}
	})

	t.Run("wrong number of days moves nothing", func(t *testing.T) {
		records := &platformLadderRecords{}
		s := &EscalationGroupService{platformRecords: records, departments: depts, cfg: config.EscalationConfig{LadderDaysLate: []int{3, 7}}}
		group := models.EscalationGroup{Name: "two days only", RecordTypeIDs: models.TextArray{uuid.New().String()}}
		s.moveLateRecordsUp(context.Background(), group)
		if records.values != nil || records.updated != nil || len(records.history) != 0 {
			t.Errorf("nothing should move, got values %v history %v", records.values, records.history)
		}
	})
}

func TestEscalationGroupRecordTypes(t *testing.T) {
	known := uuid.New()
	s := &EscalationGroupService{platformTypes: &platformLadderTypes{known: map[uuid.UUID]bool{known: true}}}

	got, err := s.checkRecordTypes(context.Background(), []string{known.String(), known.String()})
	if err != nil || len(got) != 1 || got[0] != known.String() {
		t.Errorf("got %v, err %v", got, err)
	}
	if _, err := s.checkRecordTypes(context.Background(), []string{"not-a-uuid"}); err == nil {
		t.Error("a bad id was accepted")
	}
	if _, err := s.checkRecordTypes(context.Background(), []string{uuid.New().String()}); err == nil {
		t.Error("an unknown record type was accepted")
	}
	if got, err := s.checkRecordTypes(context.Background(), nil); err != nil || len(got) != 0 {
		t.Errorf("empty list: got %v, err %v", got, err)
	}
}

func TestLateRecordsEmail(t *testing.T) {
	platformSLAFreezeClock(t)
	due := platformSLAEpoch.Add(-3 * 24 * time.Hour)
	rows := []models.PlatformRecord{{Reference: "EO-DIR-2026-001-A1", DueDate: &due, SubjectEn: "Draft <the> protocol", SubjectAr: "إعداد المسودة"}}

	subject, body := platformLateRecordsEmail("en", "Omar", rows, 3, "http://localhost:5173/")
	for _, want := range []string{"Hello Omar", "EO-DIR-2026-001-A1", "(3 day(s) late)", "...and 2 more.", "http://localhost:5173/eo/executive-tracker", "Draft &lt;the&gt; protocol"} {
		if !strings.Contains(body, want) {
			t.Errorf("body is missing %q:\n%s", want, body)
		}
	}
	if subject != "Late records: 3" {
		t.Errorf("subject %q", subject)
	}

	subject, body = platformLateRecordsEmail("ar", "Omar", rows, 1, "http://localhost:5173")
	if subject != "سجلات متأخرة: 1" || !strings.Contains(body, `dir="rtl"`) || strings.Contains(body, "سجلات أخرى") {
		t.Errorf("arabic subject %q body %s", subject, body)
	}
}

func TestLateRecordsSkipSMSOnlyGroup(t *testing.T) {
	s := &EscalationGroupService{platformRecords: &platformLadderRecords{}}
	group := models.EscalationGroup{Name: "sms only", Channel: "sms", RecordTypeIDs: models.TextArray{uuid.New().String()}}
	if s.sendLateRecords(context.Background(), group, []models.User{{ID: uuid.New()}}) {
		t.Error("an SMS-only group should not send late records")
	}
	group = models.EscalationGroup{Name: "no record types", Channel: "email"}
	if s.sendLateRecords(context.Background(), group, []models.User{{ID: uuid.New()}}) {
		t.Error("a group with no record types should not send late records")
	}
}
