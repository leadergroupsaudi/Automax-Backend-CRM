package database

import (
	"encoding/csv"
	"os"
	"strings"
	"testing"
)

// The seed is generated from testdata/foxcrm_field_matrix.csv. This is the
// test that keeps the two honest: it reads the matrix the client signed off
// and fails if the seed has drifted from it in either direction — a field the
// matrix asks for that nobody configured, or a field in the configuration that
// no matrix row asks for.
//
// It checks MVP 0 only. MVP 1 and 2 rows are in the matrix on purpose, as the
// record of what comes next; seeding them now would put fields on a form
// before the features that fill them exist.

// matrixRecordToTypeKey maps a matrix Record name to the record type key.
var matrixRecordToTypeKey = map[string]string{
	"Lead": crmLeadTypeKey, "Account": crmAccountTypeKey, "Contact": crmContactTypeKey,
	"Opportunity": crmOpportunityTypeKey, "Task": crmTaskTypeKey, "Call Log": crmCallLogTypeKey,
	"Meeting": crmMeetingTypeKey, "Campaign": crmCampaignTypeKey, "Competitor": crmCompetitorTypeKey,
	"Territory": crmTerritoryTypeKey, "Sales Team": crmSalesTeamTypeKey,
}

type matrixRow struct {
	record, label, key, kind, options, required, mvp string
}

func readFieldMatrix(t *testing.T) []matrixRow {
	t.Helper()
	f, err := os.Open("testdata/foxcrm_field_matrix.csv")
	if err != nil {
		t.Fatalf("open the field matrix: %v", err)
	}
	defer f.Close()
	recs, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatalf("parse the field matrix: %v", err)
	}
	if len(recs) < 2 {
		t.Fatal("the field matrix has no rows")
	}
	col := map[string]int{}
	for i, h := range recs[0] {
		col[strings.TrimPrefix(h, "\ufeff")] = i
	}
	var out []matrixRow
	for _, r := range recs[1:] {
		out = append(out, matrixRow{
			record: r[col["Record"]], label: r[col["Field label"]], key: r[col["Field key"]],
			kind: r[col["Field kind"]], options: r[col["Options / link target"]],
			required: r[col["Required"]], mvp: r[col["MVP"]],
		})
	}
	return out
}

// seededKeys returns, per type key, every matrix field key the seed covers:
// a field's own key, plus the matrix name recorded on a field that overrides
// an inherited engine column (Opportunity's sales_owner in assigned_user_id).
func seededKeys() map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, spec := range crmTypeSpecs() {
		keys := map[string]bool{}
		for _, f := range spec.fields {
			keys[f.key] = true
			if f.matrixKey != "" {
				keys[f.matrixKey] = true
			}
		}
		out[spec.key] = keys
	}
	return out
}

func TestEveryMVP0MatrixFieldIsSeeded(t *testing.T) {
	seeded := seededKeys()
	specByKey := map[string]crmTypeSpec{}
	for _, s := range crmTypeSpecs() {
		specByKey[s.key] = s
	}
	workflowed := map[string]bool{}
	for _, wf := range crmWorkflowSpecs() {
		workflowed[wf.typeKey] = true
	}

	checked := 0
	for _, r := range readFieldMatrix(t) {
		if r.mvp != "MVP 0" {
			continue
		}
		typeKey, ok := matrixRecordToTypeKey[r.record]
		if !ok {
			t.Errorf("matrix record %q has no record type", r.record)
			continue
		}
		checked++

		// Two kinds are carried by the type rather than by a field: the
		// Auto-number row IS the type's reference pattern, and the Workflow
		// state row IS its workflow.
		switch r.kind {
		case "Auto-number":
			if specByKey[typeKey].pattern == "" {
				t.Errorf("%s: %q is an auto-number but %q has no reference pattern",
					r.record, r.key, typeKey)
			}
			continue
		case "Workflow state":
			if !workflowed[typeKey] {
				t.Errorf("%s: %q is a workflow state but %q has no workflow",
					r.record, r.key, typeKey)
			}
			continue
		}

		if !seeded[typeKey][r.key] {
			t.Errorf("%s: the matrix asks for %q (%s, %s) and the seed does not configure it",
				r.record, r.key, r.label, r.kind)
		}
	}
	if checked == 0 {
		t.Fatal("no MVP 0 rows were checked — the matrix did not load")
	}
	t.Logf("%d MVP 0 matrix rows checked against the seed", checked)
}

func TestSeedConfiguresNothingTheMatrixDoesNotAskFor(t *testing.T) {
	rows := readFieldMatrix(t)
	want := map[string]map[string]bool{}
	for _, r := range rows {
		typeKey, ok := matrixRecordToTypeKey[r.record]
		if !ok {
			continue
		}
		if want[typeKey] == nil {
			want[typeKey] = map[string]bool{}
		}
		want[typeKey][r.key] = true
	}
	// The engine's own columns are inherited from crm_base, so a type may
	// carry them without a matrix row naming them.
	engineOwned := map[string]bool{
		"reference": true, "subject_en": true, "subject_ar": true, "record_type_id": true,
		"parent_record_id": true, "state_id": true, "priority": true, "assigned_user_id": true,
		"owning_body_id": true, "due_date": true, "created_by_id": true, "closed_at": true,
		"attachments": true, "change_reason": true,
	}
	for _, spec := range crmTypeSpecs() {
		for _, f := range spec.fields {
			name := f.matrixKey
			if name == "" {
				name = f.key
			}
			if engineOwned[f.key] && f.matrixKey != "" {
				// An override: the matrix row it stands for must exist.
				if !want[spec.key][name] {
					t.Errorf("type %q overrides %q for matrix field %q, which the matrix does not have",
						spec.key, f.key, name)
				}
				continue
			}
			if !want[spec.key][name] {
				t.Errorf("type %q configures %q, which no matrix row asks for", spec.key, name)
			}
		}
	}
}

// Currency is the one matrix kind the engine has no field kind for, so it is
// configured as a number. This pins that decision: if a currency kind is added
// later, this test is the reminder to use it.
func TestCurrencyRowsAreSeededAsNumbers(t *testing.T) {
	kinds := map[string]map[string]string{}
	for _, spec := range crmTypeSpecs() {
		kinds[spec.key] = map[string]string{}
		for _, f := range spec.fields {
			kinds[spec.key][f.key] = f.kind
		}
	}
	for _, r := range readFieldMatrix(t) {
		if r.mvp != "MVP 0" || r.kind != "Currency" {
			continue
		}
		typeKey := matrixRecordToTypeKey[r.record]
		if got := kinds[typeKey][r.key]; got != "number" {
			t.Errorf("%s.%s is Currency in the matrix and %q in the seed, want number",
				r.record, r.key, got)
		}
	}
}
