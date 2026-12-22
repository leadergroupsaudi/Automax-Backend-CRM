package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

const PlatformDueEscalationKey = "due_escalation"

// values keys that remember the highest level sent, and for which due date
const (
	platformEscalatedForKey   = "escalated_for"
	platformEscalatedLevelKey = "escalated_level"
)

// who each level goes to, in order (LLD 3.3 and 6.6)
var platformEscalationLevelNames = []string{"the direct manager", "the grade above", "the Executive Office"}

const platformExecutiveOfficeRole = "executive_office"

type platformDueEscalationCapability struct {
	platformConstrainsNoWorkflow
}

// Days are the days after the due date when levels 1, 2 and 3 go out.
type platformDueEscalationConfig struct {
	Days []int `json:"days"`
}

type platformDueEscalationPayload struct {
	Level int   `json:"level"`
	Days  []int `json:"days"`
}

func NewPlatformDueEscalationCapability() Capability { return &platformDueEscalationCapability{} }

func (c *platformDueEscalationCapability) Key() string { return PlatformDueEscalationKey }

func (c *platformDueEscalationCapability) parse(cfg datatypes.JSON) (platformDueEscalationConfig, error) {
	var out platformDueEscalationConfig
	if len(bytes.TrimSpace(cfg)) == 0 {
		return out, fmt.Errorf("due_escalation: config is required (days)")
	}
	dec := json.NewDecoder(bytes.NewReader(cfg))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("due_escalation: bad config: %w", err)
	}
	if len(out.Days) != len(platformEscalationLevelNames) {
		return out, fmt.Errorf("due_escalation: days needs one value per level, e.g. [3,7,14]")
	}
	for i, d := range out.Days {
		if d < 0 || (i > 0 && d <= out.Days[i-1]) {
			return out, fmt.Errorf("due_escalation: days must go up, e.g. [3,7,14]")
		}
	}
	return out, nil
}

func (c *platformDueEscalationCapability) Validate(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]string, error) {
	_, err := c.parse(cfg)
	return nil, err
}

func (c *platformDueEscalationCapability) Derive(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]any, error) {
	return nil, nil
}

func (c *platformDueEscalationCapability) OnTransition(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, t *models.WorkflowTransition, cfg datatypes.JSON) error {
	return nil
}

func (c *platformDueEscalationCapability) ReservedKeys(cfg datatypes.JSON) ([]string, error) {
	return []string{platformEscalatedForKey, platformEscalatedLevelKey}, nil
}

// Timers sets one timer per level not sent yet. A closed item or one with no due date gets none.
func (c *platformDueEscalationCapability) Timers(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) ([]models.PlatformTimer, error) {
	conf, err := c.parse(cfg)
	if err != nil {
		return nil, err
	}
	if rec.ClosedAt != nil || rec.DueDate == nil {
		return nil, nil
	}
	sent := platformEscalationSentLevel(rec)
	var out []models.PlatformTimer
	for i, d := range conf.Days {
		if i+1 <= sent {
			continue
		}
		payload, err := json.Marshal(platformDueEscalationPayload{Level: i + 1, Days: conf.Days})
		if err != nil {
			return nil, fmt.Errorf("due_escalation: encode payload: %w", err)
		}
		out = append(out, models.PlatformTimer{FireAt: rec.DueDate.AddDate(0, 0, d), Payload: payload})
	}
	return out, nil
}

// platformEscalationSentLevel is the highest level already sent for the record's current due date.
func platformEscalationSentLevel(rec *models.PlatformRecord) int {
	if rec.DueDate == nil {
		return 0
	}
	v := platformDecodeValues(rec.Values)
	if platformString(v[platformEscalatedForKey]) != platformEscalationDay(rec.DueDate) {
		return 0
	}
	n, _ := platformTrackerFloat(v[platformEscalatedLevelKey])
	return int(n)
}

func platformEscalationDay(due *time.Time) string {
	return due.In(time.UTC).Format("2006-01-02")
}

// NewPlatformDueEscalationHandler tells the next person up that an open item is late.
func NewPlatformDueEscalationHandler(records repository.PlatformRecordRepository, types repository.PlatformRecordTypeRepository, timers repository.PlatformTimerRepository, users repository.UserRepository, depts repository.DepartmentRepository, roles repository.RoleRepository, sender PlatformAssignmentNoticeSender) PlatformTimerHandler {
	return func(ctx context.Context, timer models.PlatformTimer) error {
		var p platformDueEscalationPayload
		if err := json.Unmarshal(timer.Payload, &p); err != nil {
			return fmt.Errorf("due escalation: timer %s payload: %w", timer.ID, err)
		}
		if p.Level < 1 || p.Level > len(p.Days) {
			return fmt.Errorf("due escalation: timer %s has level %d", timer.ID, p.Level)
		}
		rec, err := records.GetAnyByID(ctx, timer.RecordID)
		if err != nil {
			return fmt.Errorf("due escalation: load record %s: %w", timer.RecordID, err)
		}
		if rec == nil {
			return ErrPlatformTimerRecordGone
		}
		if rec.ClosedAt != nil || rec.DueDate == nil || platformEscalationSentLevel(rec) >= p.Level {
			return nil
		}
		now := platformSLANow()
		// the due date moved later after this timer was set
		if fireAt := rec.DueDate.AddDate(0, 0, p.Days[p.Level-1]); fireAt.After(now) {
			return timers.Schedule(ctx, &models.PlatformTimer{
				RecordID:      rec.ID,
				RecordTypeID:  rec.RecordTypeID,
				FireAt:        fireAt,
				CapabilityKey: PlatformDueEscalationKey,
				Payload:       timer.Payload,
			})
		}
		// a higher level is due as well, so only that one goes out
		if p.Level < len(p.Days) && !rec.DueDate.AddDate(0, 0, p.Days[p.Level]).After(now) {
			return nil
		}

		t, err := types.GetByID(ctx, rec.RecordTypeID)
		if err != nil {
			return fmt.Errorf("due escalation: record %s: %w", rec.Reference, err)
		}
		if t == nil {
			return fmt.Errorf("due escalation: record %s: no record type %s", rec.Reference, rec.RecordTypeID)
		}
		values := platformFlattenStored(rec)
		spec, ok := platformDueNoticeSpec(t.Key, values)
		if !ok {
			return fmt.Errorf("due escalation: record type %q has no department and owner to escalate from", t.Key)
		}

		to, who := platformEscalationTargets(ctx, p.Level, values, spec, users, depts, roles)
		recipients := platformNoticeRecipients{seen: map[string]bool{}}
		for _, id := range to {
			recipients.add(ctx, users, id)
		}
		if len(recipients.emails) == 0 {
			log.Printf("platform: record %s: escalation level %d: nobody to notify", rec.Reference, p.Level)
			return nil
		}

		days := int(now.Sub(*rec.DueDate).Hours() / 24)
		subjectEn, bodyEn, subjectAr, bodyAr := platformEscalationTexts(spec, rec, p.Level, days)
		res, err := sender.SendNotification(ctx, "notification", nil, "en", recipients.emails, nil, nil, subjectEn, bodyEn, nil, nil, nil, nil)
		if err != nil {
			return fmt.Errorf("due escalation: record %s: send: %w", rec.Reference, err)
		}
		if res != nil && len(res.InboxLogIDs) > 0 {
			if err := sender.SetArContentOnLogs(ctx, res.InboxLogIDs, subjectAr, bodyAr); err != nil {
				log.Printf("platform: record %s: escalation Arabic text not stored: %v", rec.Reference, err)
			}
		}

		if err := records.UpdateValues(ctx, rec.ID, rec.RecordTypeID, map[string]any{
			platformEscalatedForKey:   platformEscalationDay(rec.DueDate),
			platformEscalatedLevelKey: p.Level,
		}); err != nil {
			return fmt.Errorf("due escalation: record %s: %w", rec.Reference, err)
		}
		return records.CreateHistory(ctx, &models.PlatformRecordHistory{
			ID:             uuid.New(),
			RecordID:       rec.ID,
			RecordTypeID:   rec.RecordTypeID,
			IsSystemAction: true,
			Comment:        fmt.Sprintf("Escalation level %d sent to %s, %d day(s) late", p.Level, who, days),
		})
	}
}

// platformEscalationTargets finds who a level goes to: 1 the department's managers, 2 the department's
// supervisor or else the managers of the department above, 3 the Executive Office. A level that
// finds nobody goes to the Executive Office.
func platformEscalationTargets(ctx context.Context, level int, values map[string]any, spec platformAssignmentNoticeSpec, users repository.UserRepository, depts repository.DepartmentRepository, roles repository.RoleRepository) ([]uuid.UUID, string) {
	if level < len(platformEscalationLevelNames) {
		if dept := platformEscalationDepartment(ctx, values, spec, users, depts); dept != nil {
			if level == 1 {
				if ids := platformDepartmentManagers(ctx, dept, users, roles); len(ids) > 0 {
					return ids, platformEscalationLevelNames[0]
				}
			}
			if level == 2 && dept.SupervisorID != nil {
				return []uuid.UUID{*dept.SupervisorID}, platformEscalationLevelNames[1]
			}
			if level == 2 && dept.ParentID != nil {
				if parent, err := depts.FindByID(ctx, *dept.ParentID); err == nil && parent != nil {
					if ids := platformDepartmentManagers(ctx, parent, users, roles); len(ids) > 0 {
						return ids, platformEscalationLevelNames[1]
					}
				}
			}
		}
	}

	var ids []uuid.UUID
	if role, err := roles.FindByCode(ctx, platformExecutiveOfficeRole); err == nil && role != nil {
		list, err := users.FindByDepartmentAndRole(ctx, nil, &role.ID)
		if err != nil {
			log.Printf("platform: escalation: Executive Office users: %v", err)
		}
		for _, u := range list {
			ids = append(ids, u.ID)
		}
	}
	who := platformEscalationLevelNames[2]
	if level < len(platformEscalationLevelNames) {
		who += " (nobody found for " + platformEscalationLevelNames[level-1] + ")"
	}
	return ids, who
}

// platformEscalationDepartment is the record's department, or else its owner's department.
func platformEscalationDepartment(ctx context.Context, values map[string]any, spec platformAssignmentNoticeSpec, users repository.UserRepository, depts repository.DepartmentRepository) *models.Department {
	id := platformNoticeFirstID(values, spec.bodyKeys)
	if id == nil {
		if owner := platformNoticeFirstID(values, spec.ownerKeys); owner != nil {
			if u, err := users.FindByID(ctx, *owner); err == nil && u != nil {
				id = u.DepartmentID
			}
		}
	}
	if id == nil {
		return nil
	}
	d, err := depts.FindByID(ctx, *id)
	if err != nil {
		return nil
	}
	return d
}

func platformEscalationTexts(spec platformAssignmentNoticeSpec, rec *models.PlatformRecord, level, days int) (subjectEn, bodyEn, subjectAr, bodyAr string) {
	day := platformEscalationDay(rec.DueDate)
	levels := len(platformEscalationLevelNames)
	label := strings.ToUpper(spec.labelEn[:1]) + spec.labelEn[1:]
	subjectEn = fmt.Sprintf("Escalation level %d: %s %s is %d day(s) late", level, label, rec.Reference, days)
	bodyEn = fmt.Sprintf("%s %s - %s is past its due date and is not closed yet.\nDue date: %s\nDays late: %d\nEscalation level: %d of %d",
		label, rec.Reference, platformSubjectEn(rec), day, days, level, levels)
	subjectAr = fmt.Sprintf("تصعيد المستوى %d: %s %s - متأخر %d يوم", level, spec.labelAr, rec.Reference, days)
	bodyAr = fmt.Sprintf("تجاوز %s %s - %s تاريخ الاستحقاق ولم يُغلق بعد.\nتاريخ الاستحقاق: %s\nأيام التأخير: %d\nمستوى التصعيد: %d من %d",
		spec.labelAr, rec.Reference, platformSubjectAr(rec), day, days, level, levels)
	return subjectEn, bodyEn, subjectAr, bodyAr
}
