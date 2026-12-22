package services

import (
	"context"
	"fmt"
	"html"
	"log"
	"strings"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/google/uuid"
)

// SetPlatformRecords lets the group job send late Platform records and move them up the ladder.
func (s *EscalationGroupService) SetPlatformRecords(records repository.PlatformRecordRepository, types repository.PlatformRecordTypeRepository, departments repository.DepartmentRepository) {
	s.platformRecords = records
	s.platformTypes = types
	s.departments = departments
}

func (s *EscalationGroupService) checkRecordTypes(ctx context.Context, ids []string) (models.TextArray, error) {
	out := models.TextArray{}
	seen := map[uuid.UUID]bool{}
	for _, raw := range ids {
		id, err := uuid.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid record_type_id: %w", err)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		if s.platformTypes != nil {
			t, err := s.platformTypes.GetByID(ctx, id)
			if err != nil {
				return nil, err
			}
			if t == nil {
				return nil, fmt.Errorf("record type %s not found", id)
			}
		}
		out = append(out, id.String())
	}
	return out, nil
}

// sendLateRecords emails each recipient the late records of the group's record types that
// they can open in the app. It returns true when it had late records to send, sent or not,
// so a failing mail server does not make the group fire again on every tick (same as incidents).
func (s *EscalationGroupService) sendLateRecords(ctx context.Context, group models.EscalationGroup, recipients []models.User) bool {
	if len(group.RecordTypeIDs) == 0 || s.platformRecords == nil {
		return false
	}
	if group.Channel == "sms" {
		// SMS needs a provider template and there is none for records yet
		log.Printf("[EscalationGroupService] Group '%s' — late records are sent by email only, skipping SMS-only group.", group.Name)
		return false
	}

	var sentBy *uuid.UUID
	if admin, err := s.userRepo.FindByEmail(ctx, "admin@automax.com"); err == nil && admin != nil {
		sentBy = &admin.ID
	}

	tried := false
	for _, r := range recipients {
		user, err := s.userRepo.FindByIDWithPermissions(ctx, r.ID)
		if err != nil || user == nil || user.Email == "" {
			continue
		}
		f := models.PlatformRecordFilter{
			RecordTypeID:  []string(group.RecordTypeIDs),
			TrackerStatus: []string{"overdue"},
			SortBy:        "due_date",
			SortDir:       "asc",
			Page:          1,
			Limit:         s.cfg.LateRecordsLimit,
		}
		platformScopeToUser(&f, user)
		rows, total, err := s.platformRecords.List(ctx, &f)
		if err != nil {
			log.Printf("[EscalationGroupService] Group '%s' — late records for %s: %v", group.Name, user.Email, err)
			continue
		}
		if len(rows) == 0 {
			continue
		}

		tried = true
		from := sentBy
		if from == nil {
			from = &user.ID
		}
		subject, body := platformLateRecordsEmail(group.Language, user.FirstName, rows, total, s.frontendURL)
		if _, err := s.notificationService.SendNotification(ctx, "email", nil, group.Language, []string{user.Email}, nil, nil, subject, body, nil, nil, from, nil); err != nil {
			log.Printf("[EscalationGroupService] Group '%s' — late records email failed: %v", group.Name, err)
			continue
		}
		log.Printf("[EscalationGroupService] Group '%s' — %d late record(s) emailed to %s", group.Name, total, user.Email)
	}
	return tried
}

// platformScopeToUser is the same as platformScopeFilter in the handlers, so the email only lists
// records the user could open in the app.
func platformScopeToUser(f *models.PlatformRecordFilter, user *models.User) {
	f.UserID = user.ID
	f.IsAdmin = user.IsSuperAdmin
	seen := map[uuid.UUID]bool{}
	bodies := []uuid.UUID{}
	add := func(id uuid.UUID) {
		if id != uuid.Nil && !seen[id] {
			seen[id] = true
			bodies = append(bodies, id)
		}
	}
	if user.DepartmentID != nil {
		add(*user.DepartmentID)
	}
	for _, d := range user.Departments {
		add(d.ID)
	}
	f.VisibleToDepartmentIDs = bodies
	f.PermissionCodes = user.PermissionCodes()
	f.ViewAllBodies = models.PlatformCanViewAllBodies(f.PermissionCodes)
	f.ViewAllClassifications = models.PlatformCanViewAllClassifications(f.PermissionCodes)
	f.RecordID = nil
}

func platformDaysLate(due *time.Time) int {
	if due == nil {
		return 0
	}
	return int(platformSLANow().Sub(*due).Hours() / 24)
}

func platformLateRecordsEmail(lang, firstName string, rows []models.PlatformRecord, total int64, frontendURL string) (subject, body string) {
	link := strings.TrimRight(frontendURL, "/") + "/eo/executive-tracker"
	var b strings.Builder
	if lang == "ar" {
		subject = fmt.Sprintf("سجلات متأخرة: %d", total)
		b.WriteString(`<html><body dir="rtl" style="font-family: Arial, sans-serif; line-height: 1.6; color: #333;">`)
		fmt.Fprintf(&b, "<p>مرحباً %s،</p><p>السجلات التالية تجاوزت تاريخ الاستحقاق ولم تُغلق بعد:</p><ol>", html.EscapeString(firstName))
		for _, r := range rows {
			fmt.Fprintf(&b, "<li>%s - %s - تاريخ الاستحقاق %s (متأخر %d يوم)</li>",
				html.EscapeString(r.Reference), html.EscapeString(platformSubjectAr(&r)), platformDay(r.DueDate), platformDaysLate(r.DueDate))
		}
		b.WriteString("</ol>")
		if more := total - int64(len(rows)); more > 0 {
			fmt.Fprintf(&b, "<p>و%d سجلات أخرى.</p>", more)
		}
		fmt.Fprintf(&b, `<p><a href="%s">فتح المتابعة التنفيذية</a></p></body></html>`, html.EscapeString(link))
		return subject, b.String()
	}

	subject = fmt.Sprintf("Late records: %d", total)
	b.WriteString(`<html><body style="font-family: Arial, sans-serif; line-height: 1.6; color: #333;">`)
	fmt.Fprintf(&b, "<p>Hello %s,</p><p>These records are past their due date and still open:</p><ol>", html.EscapeString(firstName))
	for _, r := range rows {
		fmt.Fprintf(&b, "<li>%s - %s - due %s (%d day(s) late)</li>",
			html.EscapeString(r.Reference), html.EscapeString(platformSubjectEn(&r)), platformDay(r.DueDate), platformDaysLate(r.DueDate))
	}
	b.WriteString("</ol>")
	if more := total - int64(len(rows)); more > 0 {
		fmt.Fprintf(&b, "<p>...and %d more.</p>", more)
	}
	fmt.Fprintf(&b, `<p><a href="%s">Open the Executive Tracker</a></p></body></html>`, html.EscapeString(link))
	return subject, b.String()
}

// moveLateRecordsUp moves each late record of the group's record types up the ladder.
// The days come from ESCALATION_LADDER_DAYS_LATE, by default 3 days late to Executive Office,
// 7 to HE Secretaries and 14 to H.E.
func (s *EscalationGroupService) moveLateRecordsUp(ctx context.Context, group models.EscalationGroup) {
	if len(group.RecordTypeIDs) == 0 || s.platformRecords == nil || s.departments == nil {
		return
	}
	days := s.cfg.LadderDaysLate
	if len(days) != len(models.PlatformLadderDepartmentCodes) {
		log.Printf("[EscalationGroupService] Group '%s' — ESCALATION_LADDER_DAYS_LATE needs %d values, got %v, late records are not moved.", group.Name, len(models.PlatformLadderDepartmentCodes), days)
		return
	}
	ladder := make([]*models.Department, len(models.PlatformLadderDepartmentCodes))
	for i, code := range models.PlatformLadderDepartmentCodes {
		d, err := s.departments.FindByCode(ctx, code)
		if err != nil || d == nil {
			log.Printf("[EscalationGroupService] Group '%s' — ladder unit %q not found, late records are not moved: %v", group.Name, code, err)
			return
		}
		ladder[i] = d
	}

	seen := 0
	for page := 1; ; page++ {
		f := models.PlatformRecordFilter{
			RecordTypeID:  []string(group.RecordTypeIDs),
			TrackerStatus: []string{"overdue"},
			IsAdmin:       true,
			SortBy:        "due_date",
			SortDir:       "asc",
			Page:          page,
			Limit:         s.cfg.LateRecordsLimit,
		}
		rows, total, err := s.platformRecords.List(ctx, &f)
		if err != nil {
			log.Printf("[EscalationGroupService] Group '%s' — late records for the ladder: %v", group.Name, err)
			return
		}
		for _, rec := range rows {
			if err := s.moveUp(ctx, rec, ladder, days); err != nil {
				log.Printf("[EscalationGroupService] record %s: move up the ladder: %v", rec.Reference, err)
			}
		}
		// count the rows we got, the list may use its own page size if the limit is out of range
		seen += len(rows)
		if len(rows) == 0 || int64(seen) >= total {
			return
		}
	}
}

func (s *EscalationGroupService) moveUp(ctx context.Context, rec models.PlatformRecord, ladder []*models.Department, ladderDays []int) error {
	days := platformDaysLate(rec.DueDate)
	step := -1
	for i, d := range ladderDays {
		if days >= d {
			step = i
		}
	}
	if step < 0 {
		return nil
	}

	// the record's department is assigned_body when it has one, like on the tracker
	bodyKey := ""
	current := rec.OwningBodyID
	if id := platformNoticeID(platformDecodeValues(rec.Values)["assigned_body"]); id != nil {
		bodyKey = "assigned_body"
		current = id
	}
	if current == nil {
		return nil
	}
	for i := step; i < len(ladder); i++ {
		if ladder[i].ID == *current {
			return nil
		}
	}

	to := ladder[step]
	if bodyKey != "" {
		if err := s.platformRecords.UpdateValues(ctx, rec.ID, rec.RecordTypeID, map[string]any{bodyKey: to.ID.String()}); err != nil {
			return err
		}
	} else {
		err := s.platformRecords.Transaction(ctx, func(r repository.PlatformRecordRepository, _ repository.PlatformRecordTypeRepository, _ repository.PlatformTimerRepository) error {
			fresh, err := r.LockForUpdate(ctx, rec.ID, rec.RecordTypeID)
			if err != nil || fresh == nil {
				return err
			}
			fresh.OwningBodyID = &to.ID
			return r.Update(ctx, fresh)
		})
		if err != nil {
			return err
		}
	}

	fromName := current.String()
	if d, err := s.departments.FindByID(ctx, *current); err == nil && d != nil {
		fromName = d.Name
	}
	return s.platformRecords.CreateHistory(ctx, &models.PlatformRecordHistory{
		ID:             uuid.New(),
		RecordID:       rec.ID,
		RecordTypeID:   rec.RecordTypeID,
		IsSystemAction: true,
		Comment:        fmt.Sprintf("Escalated %d days late: moved from %s to %s", days, fromName, to.Name),
	})
}
