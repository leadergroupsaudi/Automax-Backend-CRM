package database

import (
	"encoding/json"
	"fmt"
	"log"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// This file seeds the CRM's report library: saved report configurations that
// open, run and export without anybody first building them column by column.
//
// A report builder with nothing saved in it is a blank canvas, and a blank
// canvas is the hardest thing to hand a salesperson. The eight reports below
// are the questions a sales team actually asks - what is in the pipeline, who
// has not been called back, what did we win and why did we lose - expressed
// against the CRM's own record types.
//
// They are seeded as PUBLIC reports with no owner, which is what makes them a
// library rather than one person's saved work: everyone sees them, anyone may
// duplicate one and change the copy.

const crmReportSeedStepKey = "crm_report_library"

// crmReportColumn is one column of a seeded report. Only the field key is
// written here; the LABELS are resolved from the record type's own field
// definitions at seed time, so a column reads exactly as the register that
// holds it reads, in both languages, and cannot drift from it.
type crmReportColumn struct {
	field string
	width int
}

// crmReportFilter is one filter row. A filter on the workflow state names
// STATE CODES rather than ids: the ids are generated per deployment, and a
// seeded report carrying another database's uuids would silently match
// nothing. The codes are resolved against this database as it is written.
type crmReportFilter struct {
	field      string
	operator   string
	stateCodes []string    // resolved to state ids when field is "state_id"
	value      interface{} // used when stateCodes is empty
}

type crmReportSpec struct {
	name          string
	nameAr        string
	description   string
	descriptionAr string
	dataSource    string
	columns       []crmReportColumn
	filters       []crmReportFilter
	sortField     string
	sortDirection string
}

// crmRecordColumnLabels names the record's own columns - the ones every record
// type has and no type declares as a field, so no field definition describes
// them. Everything else is looked up, not listed here.
var crmRecordColumnLabels = map[string][2]string{
	"reference":   {"Reference", "المرجع"},
	"subject_en":  {"Name", "الاسم"},
	"state_id":    {"Stage", "المرحلة"},
	"priority":    {"Priority", "الأولوية"},
	"source":      {"Source", "المصدر"},
	"created_at":  {"Created", "تاريخ الإنشاء"},
	"updated_at":  {"Updated", "آخر تحديث"},
	"closed_at":   {"Closed", "تاريخ الإغلاق"},
	"due_date":    {"Due date", "تاريخ الاستحقاق"},
	"sensitivity": {"Sensitivity", "الحساسية"},
}

func crmReportSpecs() []crmReportSpec {
	return []crmReportSpec{
		{
			name:          "Open pipeline",
			nameAr:        "خط الفرص المفتوحة",
			description:   "Every deal still in play, soonest expected close first, with its weighted value.",
			descriptionAr: "جميع الفرص قيد العمل مرتبة حسب أقرب تاريخ إغلاق متوقع، مع القيمة المرجحة.",
			dataSource:    "crm_opportunity",
			columns: []crmReportColumn{
				{field: "reference", width: 120},
				{field: "subject_en", width: 220},
				{field: "account", width: 180},
				{field: "state_id", width: 150},
				{field: "estimated_value", width: 130},
				{field: "probability", width: 100},
				{field: "weighted_value", width: 130},
				{field: "forecast_category", width: 130},
				{field: "due_date", width: 130},
				{field: "assigned_user_id", width: 160},
			},
			filters: []crmReportFilter{
				{field: "state_id", operator: "not_in", stateCodes: []string{"won", "lost"}},
			},
			sortField:     "due_date",
			sortDirection: "asc",
		},
		{
			name:          "Closed deals - won and lost",
			nameAr:        "الصفقات المغلقة - المكسوبة والخاسرة",
			description:   "What closed, for how much, and the reason recorded for winning or losing it.",
			descriptionAr: "ما تم إغلاقه وقيمته والسبب المسجل للكسب أو الخسارة.",
			dataSource:    "crm_opportunity",
			columns: []crmReportColumn{
				{field: "reference", width: 120},
				{field: "subject_en", width: 220},
				{field: "account", width: 180},
				{field: "state_id", width: 120},
				{field: "final_value", width: 130},
				{field: "win_reason", width: 160},
				{field: "lost_reason", width: 160},
				{field: "lost_date", width: 130},
				{field: "assigned_user_id", width: 160},
			},
			filters: []crmReportFilter{
				{field: "state_id", operator: "in", stateCodes: []string{"won", "lost"}},
			},
			sortField:     "updated_at",
			sortDirection: "desc",
		},
		{
			name:          "Lead funnel by source",
			nameAr:        "مسار العملاء المحتملين حسب المصدر",
			description:   "Where leads came from, how they were rated, and the stage each has reached.",
			descriptionAr: "مصادر العملاء المحتملين وتقييمهم والمرحلة التي وصل إليها كل منهم.",
			dataSource:    "crm_lead",
			columns: []crmReportColumn{
				{field: "reference", width: 120},
				{field: "subject_en", width: 200},
				{field: "organization_name", width: 200},
				{field: "lead_source", width: 150},
				{field: "campaign", width: 160},
				{field: "lead_rating", width: 110},
				{field: "lead_score", width: 100},
				{field: "state_id", width: 140},
				{field: "assigned_user_id", width: 160},
				{field: "created_at", width: 130},
			},
			sortField:     "created_at",
			sortDirection: "desc",
		},
		{
			name:          "Leads awaiting follow-up",
			nameAr:        "عملاء محتملون بانتظار المتابعة",
			description:   "Leads still open, ordered by the date somebody promised to come back to them.",
			descriptionAr: "العملاء المحتملون المفتوحون مرتبون حسب تاريخ المتابعة الموعود.",
			dataSource:    "crm_lead",
			columns: []crmReportColumn{
				{field: "reference", width: 120},
				{field: "subject_en", width: 200},
				{field: "organization_name", width: 190},
				{field: "mobile", width: 140},
				{field: "email", width: 190},
				{field: "state_id", width: 130},
				{field: "last_contact_date", width: 140},
				{field: "next_action", width: 200},
				{field: "due_date", width: 140},
				{field: "assigned_user_id", width: 160},
			},
			filters: []crmReportFilter{
				{field: "state_id", operator: "not_in", stateCodes: []string{"converted", "disqualified", "lost"}},
			},
			sortField:     "due_date",
			sortDirection: "asc",
		},
		{
			name:          "Open tasks by owner",
			nameAr:        "المهام المفتوحة حسب المسؤول",
			description:   "Work not yet finished, soonest due first, with how far along it is.",
			descriptionAr: "الأعمال غير المنجزة مرتبة حسب أقرب استحقاق مع نسبة الإنجاز.",
			dataSource:    "crm_task",
			columns: []crmReportColumn{
				{field: "reference", width: 120},
				{field: "subject_en", width: 230},
				{field: "task_type", width: 140},
				{field: "related_record", width: 180},
				{field: "priority", width: 110},
				{field: "state_id", width: 130},
				{field: "completion_pct", width: 120},
				{field: "due_date", width: 130},
				{field: "assigned_user_id", width: 160},
			},
			filters: []crmReportFilter{
				{field: "state_id", operator: "not_in", stateCodes: []string{"completed", "cancelled"}},
			},
			sortField:     "due_date",
			sortDirection: "asc",
		},
		{
			name:          "Call activity",
			nameAr:        "نشاط المكالمات",
			description:   "Calls logged, their outcome, and the next action agreed on each.",
			descriptionAr: "المكالمات المسجلة ونتائجها والإجراء التالي المتفق عليه.",
			dataSource:    "crm_call_log",
			columns: []crmReportColumn{
				{field: "reference", width: 120},
				{field: "call_time", width: 150},
				{field: "direction", width: 110},
				{field: "contact", width: 170},
				{field: "account", width: 170},
				{field: "opportunity", width: 170},
				{field: "duration_min", width: 110},
				{field: "outcome", width: 140},
				{field: "next_action", width: 190},
				{field: "due_date", width: 140},
				{field: "assigned_user_id", width: 160},
			},
			sortField:     "created_at",
			sortDirection: "desc",
		},
		{
			name:          "Account portfolio",
			nameAr:        "محفظة العملاء",
			description:   "The customer base by type, industry and territory, with who owns each account.",
			descriptionAr: "قاعدة العملاء حسب النوع والقطاع والمنطقة مع مالك كل حساب.",
			dataSource:    "crm_account",
			columns: []crmReportColumn{
				{field: "reference", width: 120},
				{field: "subject_en", width: 220},
				{field: "customer_type", width: 140},
				{field: "industry", width: 150},
				{field: "customer_segment", width: 150},
				{field: "city", width: 130},
				{field: "territory", width: 150},
				{field: "annual_revenue", width: 140},
				{field: "customer_since", width: 140},
				{field: "assigned_user_id", width: 160},
			},
			sortField:     "created_at",
			sortDirection: "desc",
		},
		{
			name:          "Campaign spend",
			nameAr:        "إنفاق الحملات",
			description:   "Campaigns with what was budgeted against what was actually spent.",
			descriptionAr: "الحملات مع الميزانية المخصصة مقابل المصروف الفعلي.",
			dataSource:    "crm_campaign",
			columns: []crmReportColumn{
				{field: "reference", width: 120},
				{field: "subject_en", width: 220},
				{field: "campaign_type", width: 150},
				{field: "target_segment", width: 150},
				{field: "territory", width: 150},
				{field: "start_date", width: 130},
				{field: "due_date", width: 130},
				{field: "budget", width: 130},
				{field: "actual_cost", width: 130},
				{field: "state_id", width: 130},
			},
			sortField:     "start_date",
			sortDirection: "desc",
		},
	}
}

// seedCRMReportsWhenEnabled writes the report library on a CRM deployment.
//
// It is guarded by its own seed step rather than folded into seedCRM, because
// the two have different lifetimes: the record types are configuration the
// application needs to function, and these reports are EXAMPLES somebody may
// reasonably delete. Re-creating a report the user threw away on every boot
// would be a bug, so the step is written once and never reconsidered.
func seedCRMReportsWhenEnabled(db *gorm.DB, crmEnabled, engineEnabled bool) {
	if !crmEnabled || !engineEnabled {
		return
	}

	var step models.PlatformSeedStep
	if err := db.Where("key = ?", crmReportSeedStepKey).First(&step).Error; err == nil {
		return // already applied
	} else if err != gorm.ErrRecordNotFound {
		log.Printf("Warning: CRM report seed: read seed step: %v", err)
		return
	}

	if err := db.Transaction(crmReportSeedTx); err != nil {
		log.Printf("Warning: CRM report seed failed and was rolled back: %v", err)
		return
	}
	log.Printf("CRM: %d saved reports seeded", len(crmReportSpecs()))
}

func crmReportSeedTx(tx *gorm.DB) error {
	// One owner for the library. A seeded report belongs to the deployment
	// rather than to a person, but the column exists and a report whose
	// creator is nobody reads as corrupt rather than as shared; the first
	// super admin stands in. Public is what actually makes them visible.
	var owner models.User
	ownerID := uuid.Nil
	if err := tx.Where("is_super_admin = ?", true).Order("created_at asc").First(&owner).Error; err == nil {
		ownerID = owner.ID
	} else if err != gorm.ErrRecordNotFound {
		return fmt.Errorf("read report library owner: %w", err)
	}

	for _, spec := range crmReportSpecs() {
		labels, err := crmReportFieldLabels(tx, spec.dataSource)
		if err != nil {
			return err
		}

		columns := make([]models.ReportColumnConfig, 0, len(spec.columns))
		for _, col := range spec.columns {
			label, labelAr := crmReportLabelFor(col.field, labels)
			columns = append(columns, models.ReportColumnConfig{
				Field:   col.field,
				Label:   label,
				LabelAr: labelAr,
				Visible: true,
				Width:   col.width,
			})
		}

		filters := make([]models.ReportFilterConfig, 0, len(spec.filters))
		for _, f := range spec.filters {
			value := f.value
			if len(f.stateCodes) > 0 {
				ids, err := crmReportStateIDs(tx, spec.dataSource, f.stateCodes)
				if err != nil {
					return err
				}
				if len(ids) == 0 {
					// Naming states this deployment does not have would turn
					// "not these two stages" into "no filter at all" for not_in,
					// or into an empty report for in. Both are worse than
					// refusing to seed, which is at least loud.
					return fmt.Errorf("report %q: no workflow state of %s matches %v",
						spec.name, spec.dataSource, f.stateCodes)
				}
				value = ids
			}
			filters = append(filters, models.ReportFilterConfig{
				Field:    f.field,
				Operator: f.operator,
				Value:    value,
			})
		}

		sorting := []models.ReportSortConfig{}
		if spec.sortField != "" {
			sorting = append(sorting, models.ReportSortConfig{
				Field: spec.sortField, Direction: spec.sortDirection,
			})
		}

		columnsJSON, err := json.Marshal(columns)
		if err != nil {
			return fmt.Errorf("report %q: encode columns: %w", spec.name, err)
		}
		filtersJSON, err := json.Marshal(filters)
		if err != nil {
			return fmt.Errorf("report %q: encode filters: %w", spec.name, err)
		}
		sortingJSON, err := json.Marshal(sorting)
		if err != nil {
			return fmt.Errorf("report %q: encode sorting: %w", spec.name, err)
		}

		report := models.Report{
			Name:          spec.name,
			NameAr:        spec.nameAr,
			Description:   spec.description,
			DescriptionAr: spec.descriptionAr,
			DataSource:    spec.dataSource,
			Columns:       string(columnsJSON),
			Filters:       string(filtersJSON),
			Sorting:       string(sortingJSON),
			OutputFormat:  "table",
			IsPublic:      true,
			CreatedByID:   ownerID,
		}
		if err := tx.Create(&report).Error; err != nil {
			return fmt.Errorf("report %q: %w", spec.name, err)
		}
	}

	return tx.Create(&models.PlatformSeedStep{Key: crmReportSeedStepKey}).Error
}

// crmReportFieldLabels reads a record type's declared field labels, including
// the ones it inherits, so a seeded column is headed the way the register
// heads it rather than the way this file happens to spell it.
func crmReportFieldLabels(tx *gorm.DB, typeKey string) (map[string][2]string, error) {
	type row struct {
		Key     string
		Label   string
		LabelAr string
	}
	var rows []row
	// The ancestry is walked in SQL because a CRM type's fields are mostly its
	// abstract parent's, and reading only the type's own rows would leave the
	// inherited columns unlabelled.
	//
	// DEPTH IS THE POINT, not decoration. Every CRM type inherits due_date and
	// subject_en from crm_base, which calls them "Next action date" and "Name
	// (English)", and then OVERRIDES them: an opportunity's due_date is its
	// "Expected Closing Date" and its subject is the "Opportunity Name".
	// Reading the ancestry unordered picks whichever row the planner returns
	// first, which is how a pipeline report came to head its close-date column
	// "Next action date". Nearest definition wins.
	err := tx.Raw(`
		WITH RECURSIVE ancestry AS (
			SELECT id, parent_type_id, 0 AS depth
			FROM platform_record_types WHERE key = ?
			UNION ALL
			SELECT t.id, t.parent_type_id, a.depth + 1
			FROM platform_record_types t
			JOIN ancestry a ON t.id = a.parent_type_id
		)
		SELECT f.key, f.label, f.label_ar
		FROM platform_field_defs f
		JOIN ancestry a ON a.id = f.record_type_id
		WHERE f.deleted_at IS NULL
		ORDER BY a.depth ASC
	`, typeKey).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("read field labels of %s: %w", typeKey, err)
	}

	labels := make(map[string][2]string, len(rows))
	for _, r := range rows {
		// Ordered nearest-first above, so the first row for a key is the
		// definition closest to the concrete type: its own override if it has
		// one, otherwise the nearest ancestor that declared it.
		if _, seen := labels[r.Key]; seen {
			continue
		}
		labels[r.Key] = [2]string{r.Label, r.LabelAr}
	}
	return labels, nil
}

func crmReportLabelFor(field string, labels map[string][2]string) (string, string) {
	if pair, ok := labels[field]; ok && pair[0] != "" {
		return pair[0], pair[1]
	}
	if pair, ok := crmRecordColumnLabels[field]; ok {
		return pair[0], pair[1]
	}
	return field, ""
}

// crmReportStateIDs resolves workflow state CODES to this deployment's ids.
func crmReportStateIDs(tx *gorm.DB, typeKey string, codes []string) ([]string, error) {
	var ids []string
	err := tx.Raw(`
		SELECT ws.id::text
		FROM platform_record_types t
		JOIN workflow_states ws ON ws.workflow_id = t.workflow_id
		WHERE t.key = ? AND ws.code IN ? AND ws.deleted_at IS NULL
	`, typeKey, codes).Scan(&ids).Error
	if err != nil {
		return nil, fmt.Errorf("resolve states %v of %s: %w", codes, typeKey, err)
	}
	return ids, nil
}
