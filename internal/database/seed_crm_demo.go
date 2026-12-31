package database

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// This file seeds the CRM's worked example: eighty-six invented records -
// leads, accounts, contacts, opportunities, calls, meetings, tasks, campaigns,
// competitors, territories and sales teams - linked to each other the way a
// real sales database links them.
//
// It exists because the eight seeded reports and the eleven registers are
// worth nothing on an empty database. "Open pipeline" over no opportunities
// is a column header; "Leads awaiting follow-up" sorted by a date nobody has
// filled in is a blank page. A reader cannot tell a report that works from a
// report that is broken until there is something in it.
//
// The records are FABRICATIONS. None of these people, companies or deals
// exist. That is why this is gated on CRM_DEMO_DATA rather than CRM_SEED: a
// deployment that is about to hold real customers must never be handed them,
// because six months on nobody can tell a seeded lead from a real one without
// reading this file.
//
// The data itself lives in seed_crm_demo.json. The spread in it is chosen,
// not sampled: every stage of the pipeline is occupied, the deals sit on
// eight different accounts and close across six months, and the leads thin
// out from new through qualified the way a funnel does. A worked example
// where one account holds every deal and they all close on the same day
// demonstrates that the reports run, not that they say anything.
//
// Three kinds of value in the file are NOT literal:
//
//   - "@ref:LEAD-2026-00015" is a reference to another record in the same
//     file. Record ids are generated per deployment, so a baked-in uuid would
//     point at nothing. These resolve after every record has been given its id.
//   - "@days:-5" is five days before the seed runs, written out as a date,
//     optionally with a clock time: "@days:-5@time:14:30". Absolute dates
//     would make the example read as abandoned within a month: every
//     follow-up overdue, every close date in the past. Offsets keep the
//     relationships between the dates - this call came before that meeting,
//     this deal closes after that one - while keeping the whole example
//     current whenever it is seeded.
//   - "@user:owner" is the deployment's own first super admin.
const crmDemoSeedStepKey = "crm_demo_data"

//go:embed seed_crm_demo.json
var crmDemoDataJSON []byte

type crmDemoDoc struct {
	Records   []crmDemoRecord `json:"records"`
	Links     []crmDemoLink   `json:"links"`
	Sequences []crmDemoSeq    `json:"sequences"`
}

type crmDemoRecord struct {
	Type        string         `json:"type"`
	Reference   string         `json:"reference"`
	SubjectEn   string         `json:"subject_en"`
	SubjectAr   string         `json:"subject_ar"`
	State       string         `json:"state"`
	Priority    string         `json:"priority"`
	Sensitivity string         `json:"sensitivity"`
	Source      string         `json:"source"`
	Assigned    bool           `json:"assigned"`
	Values      map[string]any `json:"values"`
	DueDays     *int           `json:"due_days"`
	ClosedDays  *int           `json:"closed_days"`
	// DueTime and ClosedTime are "HH:MM" on the day the offset above names.
	// Most records keep a plain date and leave these empty, but due_date on a
	// meeting IS the start of the meeting: without a clock every meeting in
	// the example begins at midnight and runs until its end time, which is
	// the sort of detail that tells a reader the data is invented.
	DueTime    string `json:"due_time"`
	ClosedTime string `json:"closed_time"`
}

// crmDemoClock reads an "HH:MM" time of day into an offset from midnight.
// An empty string is midnight, which is what a date-only field wants.
func crmDemoClock(clock string) (time.Duration, error) {
	if clock == "" {
		return 0, nil
	}
	t, err := time.Parse("15:04", clock)
	if err != nil {
		return 0, fmt.Errorf("time of day %q is not HH:MM: %w", clock, err)
	}
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, nil
}

type crmDemoLink struct {
	Key     string `json:"key"`
	FromRef string `json:"from_ref"`
	ToRef   string `json:"to_ref"`
}

// crmDemoSeq restores a reference counter to where the extracted data left it.
// Without this the first lead a user creates would be handed LEAD-2026-00003,
// which the example already uses, and the register would show two records
// wearing the same reference.
type crmDemoSeq struct {
	Scope string `json:"scope"`
	Seq   int64  `json:"seq"`
}

func seedCRMDemoDataWhenEnabled(db *gorm.DB, crmEnabled, engineEnabled, demoEnabled bool) {
	if !crmEnabled || !engineEnabled || !demoEnabled {
		return
	}

	var step models.PlatformSeedStep
	if err := db.Where("key = ?", crmDemoSeedStepKey).First(&step).Error; err == nil {
		return // already applied
	} else if err != gorm.ErrRecordNotFound {
		log.Printf("Warning: CRM demo data: read seed step: %v", err)
		return
	}

	var seeded int
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		seeded, err = crmDemoSeedTx(tx)
		return err
	}); err != nil {
		log.Printf("Warning: CRM demo data failed and was rolled back: %v", err)
		return
	}
	if seeded > 0 {
		// Zero means the step above stood down and said why; saying "0 seeded"
		// after it would read as a failure rather than as a deliberate skip.
		log.Printf("CRM: %d demo records seeded", seeded)
	}
}

func crmDemoSeedTx(tx *gorm.DB) (int, error) {
	var doc crmDemoDoc
	if err := json.Unmarshal(crmDemoDataJSON, &doc); err != nil {
		return 0, fmt.Errorf("read demo dataset: %w", err)
	}
	if len(doc.Records) == 0 {
		return 0, fmt.Errorf("demo dataset holds no records")
	}

	// The example is authored by, and assigned to, the deployment's first
	// super admin. Records owned by nobody are invisible to every scoped
	// query, so an unowned example would demonstrate an empty CRM.
	var owner models.User
	if err := tx.Where("is_super_admin = ?", true).Order("created_at asc").First(&owner).Error; err != nil {
		return 0, fmt.Errorf("read demo data owner: %w", err)
	}

	typeIDs, err := crmDemoTypeIDs(tx)
	if err != nil {
		return 0, err
	}

	// Record ids are minted BEFORE anything is written, so a value pointing at
	// another record can be resolved in the same pass that builds it - no
	// second update, and no window where a link dangles.
	ids := make(map[string]uuid.UUID, len(doc.Records))
	types := make(map[string]uuid.UUID, len(doc.Records))
	for _, rec := range doc.Records {
		typeID, ok := typeIDs[rec.Type]
		if !ok {
			return 0, fmt.Errorf("demo record %s wants record type %q, which this deployment does not have", rec.Reference, rec.Type)
		}
		if _, clash := ids[rec.Reference]; clash {
			return 0, fmt.Errorf("demo dataset uses reference %s twice", rec.Reference)
		}
		ids[rec.Reference] = uuid.New()
		types[rec.Reference] = typeID
	}

	// A database that already holds one of these references is one the example
	// was poured into before - by hand, or by an earlier build that did not
	// write a seed step. Inserting again would collide with the unique index
	// on (record_type_id, reference), roll the whole transaction back and log
	// the same warning on every boot from then on. Standing down is the
	// honest answer: the records it would have written are already there.
	var clash int64
	if err := tx.Raw(`
		SELECT count(*) FROM platform_records
		WHERE reference IN ? AND deleted_at IS NULL
	`, crmDemoReferences(doc.Records)).Scan(&clash).Error; err != nil {
		return 0, fmt.Errorf("check for existing demo records: %w", err)
	}
	if clash > 0 {
		log.Printf("CRM: demo data skipped - %d of its %d references already exist in this database", clash, len(doc.Records))
		if err := tx.Create(&models.PlatformSeedStep{Key: crmDemoSeedStepKey}).Error; err != nil {
			return 0, fmt.Errorf("record demo seed step: %w", err)
		}
		return 0, nil
	}

	seedDate := time.Now().UTC().Truncate(24 * time.Hour)
	resolver := &crmDemoResolver{ids: ids, ownerID: owner.ID, seedDate: seedDate}

	stateCache := map[string]map[string]uuid.UUID{}
	rows := make([]models.PlatformRecord, 0, len(doc.Records))

	for _, rec := range doc.Records {
		stateID, err := crmDemoStateID(tx, stateCache, rec.Type, rec.State)
		if err != nil {
			return 0, fmt.Errorf("demo record %s: %w", rec.Reference, err)
		}

		values, err := resolver.values(rec.Values)
		if err != nil {
			return 0, fmt.Errorf("demo record %s: %w", rec.Reference, err)
		}
		raw, err := json.Marshal(values)
		if err != nil {
			return 0, fmt.Errorf("demo record %s: encode values: %w", rec.Reference, err)
		}

		row := models.PlatformRecord{
			ID:           ids[rec.Reference],
			RecordTypeID: types[rec.Reference],
			Reference:    rec.Reference,
			SubjectEn:    rec.SubjectEn,
			SubjectAr:    rec.SubjectAr,
			StateID:      stateID,
			Priority:     rec.Priority,
			Sensitivity:  rec.Sensitivity,
			Source:       rec.Source,
			CreatedByID:  owner.ID,
			Values:       raw,
		}
		if rec.Assigned {
			assignee := owner.ID
			row.AssignedUserID = &assignee
		}
		if rec.DueDays != nil {
			clock, err := crmDemoClock(rec.DueTime)
			if err != nil {
				return 0, fmt.Errorf("demo record %s due_time: %w", rec.Reference, err)
			}
			due := seedDate.AddDate(0, 0, *rec.DueDays).Add(clock)
			row.DueDate = &due
		}
		if rec.ClosedDays != nil {
			clock, err := crmDemoClock(rec.ClosedTime)
			if err != nil {
				return 0, fmt.Errorf("demo record %s closed_time: %w", rec.Reference, err)
			}
			closed := seedDate.AddDate(0, 0, *rec.ClosedDays).Add(clock)
			row.ClosedAt = &closed
		}
		rows = append(rows, row)
	}

	if err := tx.CreateInBatches(&rows, 50).Error; err != nil {
		return 0, fmt.Errorf("write demo records: %w", err)
	}

	if err := crmDemoWriteLinks(tx, doc.Links, ids, types, owner.ID); err != nil {
		return 0, err
	}
	if err := crmDemoRestoreSequences(tx, doc.Sequences); err != nil {
		return 0, err
	}

	if err := tx.Create(&models.PlatformSeedStep{Key: crmDemoSeedStepKey}).Error; err != nil {
		return 0, fmt.Errorf("record demo seed step: %w", err)
	}
	return len(rows), nil
}

func crmDemoTypeIDs(tx *gorm.DB) (map[string]uuid.UUID, error) {
	var rows []struct {
		Key string
		ID  uuid.UUID
	}
	if err := tx.Raw(`
		SELECT key, id FROM platform_record_types
		WHERE key LIKE 'crm_%' AND deleted_at IS NULL
	`).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read CRM record types: %w", err)
	}
	out := make(map[string]uuid.UUID, len(rows))
	for _, r := range rows {
		out[r.Key] = r.ID
	}
	return out, nil
}

// crmDemoStateID resolves one record's workflow state by CODE. Codes are
// stable across deployments; the ids behind them are not.
func crmDemoStateID(tx *gorm.DB, cache map[string]map[string]uuid.UUID, typeKey, code string) (*uuid.UUID, error) {
	if code == "" {
		return nil, nil
	}
	states, ok := cache[typeKey]
	if !ok {
		var rows []struct {
			Code string
			ID   uuid.UUID
		}
		if err := tx.Raw(`
			SELECT ws.code, ws.id
			FROM platform_record_types t
			JOIN workflow_states ws ON ws.workflow_id = t.workflow_id
			WHERE t.key = ? AND ws.deleted_at IS NULL
		`, typeKey).Scan(&rows).Error; err != nil {
			return nil, fmt.Errorf("read states of %s: %w", typeKey, err)
		}
		states = make(map[string]uuid.UUID, len(rows))
		for _, r := range rows {
			states[r.Code] = r.ID
		}
		cache[typeKey] = states
	}
	id, ok := states[code]
	if !ok {
		// Dropping the state instead would put the record in no stage at all,
		// where no pipeline report would ever find it.
		return nil, fmt.Errorf("workflow state %q of %s is not in this deployment", code, typeKey)
	}
	return &id, nil
}

func crmDemoWriteLinks(tx *gorm.DB, links []crmDemoLink, ids, types map[string]uuid.UUID, ownerID uuid.UUID) error {
	if len(links) == 0 {
		return nil
	}
	rows := make([]models.PlatformRecordLink, 0, len(links))
	for _, l := range links {
		fromID, ok := ids[l.FromRef]
		if !ok {
			return fmt.Errorf("demo link %s starts at %s, which the dataset does not define", l.Key, l.FromRef)
		}
		toID, ok := ids[l.ToRef]
		if !ok {
			return fmt.Errorf("demo link %s ends at %s, which the dataset does not define", l.Key, l.ToRef)
		}
		creator := ownerID
		rows = append(rows, models.PlatformRecordLink{
			ID:               uuid.New(),
			FromRecordID:     fromID,
			FromRecordTypeID: types[l.FromRef],
			ToRecordID:       toID,
			ToRecordTypeID:   types[l.ToRef],
			LinkTypeKey:      l.Key,
			CreatedByID:      &creator,
		})
	}
	if err := tx.CreateInBatches(&rows, 50).Error; err != nil {
		return fmt.Errorf("write demo links: %w", err)
	}
	return nil
}

// crmDemoRestoreSequences moves each reference counter forward to where the
// example left it, and never backwards: on a database that has already issued
// higher references, winding the counter back would hand the next record a
// reference that is already taken.
func crmDemoRestoreSequences(tx *gorm.DB, seqs []crmDemoSeq) error {
	for _, s := range seqs {
		if err := tx.Exec(`
			INSERT INTO platform_reference_sequences (scope, seq) VALUES (?, ?)
			ON CONFLICT (scope) DO UPDATE SET seq = GREATEST(platform_reference_sequences.seq, EXCLUDED.seq)
		`, s.Scope, s.Seq).Error; err != nil {
			return fmt.Errorf("restore reference sequence %s: %w", s.Scope, err)
		}
	}
	return nil
}

// crmDemoResolver turns the dataset's placeholders into this deployment's own
// ids and dates.
type crmDemoResolver struct {
	ids      map[string]uuid.UUID
	ownerID  uuid.UUID
	seedDate time.Time
}

func (r *crmDemoResolver) values(in map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(in))
	for k, v := range in {
		resolved, err := r.value(v)
		if err != nil {
			return nil, fmt.Errorf("field %q: %w", k, err)
		}
		out[k] = resolved
	}
	return out, nil
}

func (r *crmDemoResolver) value(v any) (any, error) {
	switch t := v.(type) {
	case string:
		return r.str(t)
	case []any:
		out := make([]any, 0, len(t))
		for _, item := range t {
			resolved, err := r.value(item)
			if err != nil {
				return nil, err
			}
			out = append(out, resolved)
		}
		return out, nil
	case map[string]any:
		return r.values(t)
	default:
		return v, nil
	}
}

func (r *crmDemoResolver) str(s string) (any, error) {
	switch {
	case s == "@user:owner":
		return r.ownerID.String(), nil

	case strings.HasPrefix(s, "@ref:"):
		ref := strings.TrimPrefix(s, "@ref:")
		id, ok := r.ids[ref]
		if !ok {
			return nil, fmt.Errorf("points at record %s, which the dataset does not define", ref)
		}
		return id.String(), nil

	case strings.HasPrefix(s, "@days:"):
		// Either "@days:-5" or "@days:-5@time:14:30" - the second form keeps a
		// clock time that mattered, such as when a call was placed.
		body := strings.TrimPrefix(s, "@days:")
		clock := ""
		if idx := strings.Index(body, "@time:"); idx >= 0 {
			clock = body[idx+len("@time:"):]
			body = body[:idx]
		}
		offset, err := strconv.Atoi(body)
		if err != nil {
			return nil, fmt.Errorf("day offset %q is not a number: %w", body, err)
		}
		day := r.seedDate.AddDate(0, 0, offset)
		if clock == "" {
			return day.Format("2006-01-02"), nil
		}
		return day.Format("2006-01-02") + "T" + clock + ":00Z", nil
	}
	return s, nil
}

// crmDemoReferences lists every reference the dataset would write.
func crmDemoReferences(records []crmDemoRecord) []string {
	refs := make([]string, 0, len(records))
	for _, r := range records {
		refs = append(refs, r.Reference)
	}
	return refs
}
