package database

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// The FoxCRM MVP 0 configuration: the eleven record types of the field matrix,
// with their fields, lists, typed links and workflows.
//
// GENERATED FROM testdata/foxcrm_field_matrix.csv. The matrix is the signed-off
// specification — 298 rows, 261 of them MVP 0 — and it is in the repository so
// the configuration can be checked against it. seed_crm_matrix_test.go fails
// if the two drift in either direction, so "the fields are all there" is a
// test result rather than a claim.
//
// EVERY LINE OF THIS FILE IS CONFIGURATION, NOT SCHEMA. Nothing here adds a
// database column or a migration: the types are rows in platform_record_types,
// their fields are rows in platform_field_defs, and their values live in the
// platform_records values jsonb. That is the whole claim the CRM proposal
// rests on, and it is why an administrator can reshape any of this in the
// visual type designer afterwards without a release.
//
// WHY A SEED AND NOT THE DESIGNER. The designer is how a CLIENT changes their
// own configuration. It is not how a PRODUCT ships a baseline: a type built by
// hand lives in one database, cannot be reproduced on the next install, and
// cannot be covered by a test.
//
// WHAT THE MATRIX ASKS FOR AND THE ENGINE CANNOT YET DO. Three things, carried
// in each field's help text rather than dropped silently, because a
// requirement that disappears quietly is a requirement nobody fixes:
//
//   - DEFAULT VALUES (33 rows: Creator, Saudi Arabia, Today, SAR, Prospect,
//     Medium…). PlatformFieldDef has nowhere to put one and nothing applies it
//     on create. Lookup-backed dropdowns get as far as LookupValue.IsDefault,
//     which this seed sets; the rest need engine work.
//   - UNIQUENESS AND DUPLICATE DETECTION (12 rows, and the whole of FRD §30).
//     There is no unique constraint on a field def, and §30's fuzzy matching
//     and merge flow is a feature in its own right.
//   - FORMULA FIELDS. Five of the eight compute: a lead's and a contact's
//     name, the lead score, and an opportunity's base and weighted value.
//     Three do not, and say why in their help text. Territory Manager reads
//     across a LINK, and a formula's reach is the record's own values, its
//     children's and an ancestor's — there is no scope for a link. Follow-up
//     Status and Days in Stage count from today, and a derived field is
//     recomputed when the record is saved: a stored answer would be right on
//     the day it was written and wrong every day after, so both belong in the
//     read path rather than in a column.
//
// HOW THE MATRIX MAPS ONTO THE ENGINE'S OWN COLUMNS. The engine stores a
// record's title in subject_en/subject_ar, and its search, follow-up tracker,
// due-warning and assignment-notice features read assigned_user_id and
// due_date. Those are columns on platform_records, not entries in the values
// bag. So the matrix's per-type names for them are configured as OVERRIDES of
// the inherited field — Opportunity's "Sales Owner" is assigned_user_id with
// that label — and each one records its matrix name in matrixKey so the
// conformance test, and anyone writing the Frappe migration, can see the
// mapping. The matrix's Auto-number rows are the type's reference pattern and
// its Workflow state rows are its workflow; neither is a field.
//
// ASSUMPTION, STATED BECAUSE IT IS NOT YET CHECKED. The matrix's Notes column
// marks fourteen Frappe columns "confirm still used" or "meaning to confirm".
// They are configured as the matrix describes them. They should be held
// against real 1.0 data before MVP 1 commits to them.

// ── Generated from internal/database/testdata/foxcrm_field_matrix.csv ──────
// Do not hand-edit a field here without editing the matrix row it came from:
// TestSeedMatchesTheFieldMatrix compares the two and fails on any drift.

const (
	crmSeedStepKey = "crm_mvp0_types"

	crmBaseTypeKey        = "crm_base"
	crmLeadTypeKey        = "crm_lead"
	crmAccountTypeKey     = "crm_account"
	crmContactTypeKey     = "crm_contact"
	crmOpportunityTypeKey = "crm_opportunity"
	crmTaskTypeKey        = "crm_task"
	crmCallLogTypeKey     = "crm_call_log"
	crmMeetingTypeKey     = "crm_meeting"
	crmCampaignTypeKey    = "crm_campaign"
	crmCompetitorTypeKey  = "crm_competitor"
	crmTerritoryTypeKey   = "crm_territory"
	crmSalesTeamTypeKey   = "crm_sales_team"

	crmSalesRoleCode        = "crm_sales"
	crmSalesManagerRoleCode = "crm_sales_manager"
)

// crmLookupSpecs are the lists the matrix's "… list" dropdowns draw from.
// An empty one is deliberate: those are the Frappe columns whose distinct
// values are only known once the 1.0 data is in front of us, so the category
// exists and an administrator fills it rather than the field being broken.
type crmLookupSpec struct {
	code, name, nameAr string
	values             [][2]string
	defaultCode        string
}

func crmLookupSpecs() []crmLookupSpec {
	return []crmLookupSpec{
		{code: "crm_industry", name: "Industry", nameAr: "القطاع",
			values: [][2]string{{"technology", "Technology"}, {"government", "Government"}, {"healthcare", "Healthcare"}, {"education", "Education"}, {"construction", "Construction"}, {"oil_gas", "Oil and gas"}, {"finance", "Finance"}, {"retail", "Retail"}, {"logistics", "Logistics"}, {"manufacturing", "Manufacturing"}, {"telecom", "Telecom"}, {"other", "Other"}}},
		{code: "crm_lead_source", name: "Lead source", nameAr: "مصدر العميل المحتمل",
			values: [][2]string{{"web_form", "Web form"}, {"inbound_call", "Inbound call"}, {"whatsapp", "WhatsApp"}, {"email", "Email"}, {"exhibition", "Exhibition"}, {"referral", "Referral"}, {"partner", "Partner"}, {"campaign", "Campaign"}, {"outbound", "Outbound"}, {"other", "Other"}}},
		{code: "crm_customer_segment", name: "Customer segment", nameAr: "شريحة العميل",
			values: [][2]string{{"enterprise", "Enterprise"}, {"mid_market", "Mid-market"}, {"smb", "Small business"}, {"government", "Government"}, {"semi_government", "Semi-government"}}},
		{code: "crm_lost_reason", name: "Lost reason", nameAr: "سبب الخسارة",
			values: [][2]string{{"price", "Price"}, {"competitor", "Lost to a competitor"}, {"no_budget", "No budget"}, {"no_decision", "No decision taken"}, {"timing", "Timing"}, {"requirement_fit", "Requirement not met"}, {"no_response", "No response"}, {"other", "Other"}}},
		{code: "crm_country", name: "Country", nameAr: "الدولة", defaultCode: "sa",
			values: [][2]string{{"sa", "Saudi Arabia"}, {"ae", "United Arab Emirates"}, {"kw", "Kuwait"}, {"qa", "Qatar"}, {"bh", "Bahrain"}, {"om", "Oman"}, {"eg", "Egypt"}, {"jo", "Jordan"}, {"other", "Other"}}},
		{code: "crm_product", name: "Product or service", nameAr: "المنتج أو الخدمة", values: nil},
		{code: "crm_inquiry_type", name: "Inquiry type", nameAr: "نوع الاستفسار", values: nil},
		{code: "crm_product_plan", name: "Product plan", nameAr: "خطة المنتج", values: nil},
		{code: "crm_price_slab", name: "Price slab", nameAr: "شريحة السعر", values: nil},
		{code: "crm_billing_type", name: "Billing type", nameAr: "نوع الفوترة", values: nil},
		{code: "crm_business_unit", name: "Business unit", nameAr: "وحدة الأعمال", values: nil},
		{code: "crm_department", name: "Department", nameAr: "الإدارة", values: nil},
		{code: "crm_guarantee_basis", name: "Guarantee basis", nameAr: "أساس الضمان", values: nil},
		{code: "crm_involvement_type", name: "Involvement type", nameAr: "نوع المشاركة", values: nil},
	}
}

// seedCRMWhenEnabled is the gate Seed applies.
//
// The CRM types are record types, so PLATFORM_ENGINE off means there is no
// engine to hold them. That combination is a configuration MISTAKE, not a
// preference, so it is logged rather than passed over in silence: someone who
// set CRM_SEED expects five record types and would otherwise find none and no
// reason given.
func seedCRMWhenEnabled(db *gorm.DB, crmEnabled, engineEnabled bool) {
	if !crmEnabled {
		return
	}
	if !engineEnabled {
		log.Printf("Warning: CRM_SEED is set but PLATFORM_ENGINE is not; the CRM record types need the engine and will not be seeded")
		return
	}
	seedCRM(db)
}

// SeedCRM is the exported entry point, for the same reason SeedPlatformEngine
// exists: package services cannot import this package, so tests that put the
// seeded configuration in front of the real save and transition pipelines live
// over there and need the REAL rows rather than a hand-built copy that would
// drift from them.
func SeedCRM(db *gorm.DB) { seedCRM(db) }

func seedCRM(db *gorm.DB) {
	var step models.PlatformSeedStep
	if err := db.Where("key = ?", crmSeedStepKey).First(&step).Error; err == nil {
		return // already applied
	} else if err != gorm.ErrRecordNotFound {
		log.Printf("Warning: CRM seed: read seed step: %v", err)
		return
	}

	// One transaction for the whole configuration, and the marker row written
	// inside it. A half-seeded CRM is worse than none: a Deal type whose
	// workflow failed to create is a type whose records can never move, and
	// nothing downstream could tell that from a deliberately stateless type.
	if err := db.Transaction(crmSeedTx); err != nil {
		log.Printf("Warning: CRM seed failed and was rolled back: %v", err)
		return
	}
	log.Printf("CRM seed applied: %d record types from the FoxCRM field matrix", len(crmTypeSpecs()))
}

func crmSeedTx(tx *gorm.DB) error {
	// Lists first: a dropdown that names a category the database does not
	// have renders as "the list this field draws its choices from does not
	// exist", which looks like a bug rather than a seed ordering mistake.
	if err := crmSeedLookups(tx); err != nil {
		return err
	}

	base, err := crmSeedBaseType(tx)
	if err != nil {
		return err
	}
	ids := map[string]uuid.UUID{crmBaseTypeKey: base.ID}

	for _, spec := range crmTypeSpecs() {
		t, err := crmSeedType(tx, spec, base.ID)
		if err != nil {
			return err
		}
		ids[spec.key] = t.ID
	}

	if err := crmSeedLinkTypes(tx, ids); err != nil {
		return err
	}

	roles, err := crmSeedRoles(tx)
	if err != nil {
		return err
	}
	for _, wf := range crmWorkflowSpecs() {
		if err := crmSeedWorkflow(tx, wf, ids, roles); err != nil {
			return err
		}
	}

	return tx.Create(&models.PlatformSeedStep{Key: crmSeedStepKey}).Error
}

// crmRemoveSmokeTypesWhenEnabled clears the engine's smoke scaffolding on a
// CRM deployment.
//
// seedPlatformEngine creates platform_smoke_directive and platform_smoke_task
// to prove the engine works end to end, and the Executive Office pilot seed is
// what removes them again. A FoxCRM deployment does not run that pilot — its
// record types are the Executive Office's — so without this the two smoke
// types sit in the salesperson's register list for ever.
//
// Outside crmSeedTx and its seed-step guard on purpose: this runs every boot
// and is a no-op once there is nothing to remove, so a database seeded before
// this existed is cleaned up on its next start rather than needing a migration.
// platformRemoveSmokeConfiguration already declines to touch a smoke type that
// holds records, which is what a developer's demo data looks like.
func crmRemoveSmokeTypesWhenEnabled(db *gorm.DB, crmEnabled, engineEnabled bool) {
	if !crmEnabled || !engineEnabled {
		return
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		_, err := platformRemoveSmokeConfiguration(tx)
		return err
	})
	if err != nil {
		log.Printf("Warning: could not remove the engine's smoke types on a CRM deployment: %v", err)
	}
}

// crmRepairFieldConfigWhenEnabled rewrites field configuration that an earlier
// seed wrote with a key nothing reads, on every boot of a CRM deployment.
//
// WHY IT CANNOT LIVE IN THE SEED. seedCRM runs once and writes a seed-step
// marker; a deployment seeded before the fix never re-enters it, so a
// correction made inside the seed reaches new databases only. The two keys
// this repairs are both of that kind — the rows exist, they parse, they
// validate, and they resolve to nothing — so there is no error anywhere to
// drive an operator to re-seed.
//
// It is deliberately narrow: it rewrites a config only when the right key is
// absent AND the wrong one is present, and only on fields of CRM record
// types. An administrator who set lookup_category_code by hand keeps it.
func crmRepairFieldConfigWhenEnabled(db *gorm.DB, crmEnabled, engineEnabled bool) {
	if !crmEnabled || !engineEnabled {
		return
	}
	n, err := crmRepairFieldConfig(db)
	if err != nil {
		log.Printf("Warning: could not repair CRM field configuration: %v", err)
		return
	}
	if n > 0 {
		log.Printf("CRM: repaired the option source of %d dropdown field(s) (config.code -> config.lookup_category_code)", n)
	}
	// The counts are reported before the error is, because each creation and
	// each binding stands on its own: whatever got through is real work an
	// operator should see named, not progress swallowed by the first failure.
	created, wired, convergeErr := crmConvergeFieldLinkTypes(db)
	if created > 0 || wired > 0 {
		log.Printf("CRM: %d field link type(s) created, %d link field(s) bound to one", created, wired)
	}
	if convergeErr != nil {
		// Not a return: the cardinality pass reads the link ROWS, not the
		// bindings, so a binding that failed does not make it unsafe — and
		// the next boot retries the bindings that were missed.
		log.Printf("Warning: could not converge the CRM field link types: %v", convergeErr)
	}
	narrowed, err := crmConvergeLinkCardinality(db)
	if err != nil {
		log.Printf("Warning: could not converge the CRM link cardinality: %v", err)
		return
	}
	if narrowed > 0 {
		log.Printf("CRM: %d link type(s) narrowed to one link per record", narrowed)
	}
	marked, err := crmConvergeTrackerItems(db)
	if err != nil {
		log.Printf("Warning: could not mark the CRM follow-up types: %v", err)
		return
	}
	if marked > 0 {
		log.Printf("CRM: %d record type(s) now feed the follow-up list", marked)
	}
}

// crmTrackerItemTypeKeys are the registers whose records are FOLLOW-UPS: work
// somebody has committed to do by a date.
//
// Opportunity and Campaign are deliberately absent though both carry a due
// date. An opportunity's is its Expected Closing Date and a campaign's is its
// End Date — a forecast and a schedule, neither of which anybody promised to
// act on. Putting them in a salesperson's follow-up list would bury the four
// below in dates nobody owes.
//
// A deployment that disagrees does not need a code change: the list is read
// from each type's capabilities, so enabling tracker_item on Opportunity in
// the type designer adds it.
var crmTrackerItemTypeKeys = []string{
	crmTaskTypeKey,    // Due Date
	crmMeetingTypeKey, // Start
	crmCallLogTypeKey, // Follow-up Date
	crmLeadTypeKey,    // Next Follow-up Date
}

// crmConvergeTrackerItems enables tracker_item on the follow-up registers of a
// database seeded before the capability existed, and returns how many it
// marked.
//
// It runs every boot rather than inside the seed, for the reason the field
// repair above gives: seedCRM writes a step marker and never runs again, so a
// correction made there reaches new databases only. This one has to reach the
// deployments already running — they are the ones whose "Follow-ups" page
// answers nothing.
//
// It ADDS to the capability list rather than replacing it: a type may carry a
// due_warning configuration an operator has tuned, and a seed that overwrote
// it would undo that silently.
func crmConvergeTrackerItems(db *gorm.DB) (int, error) {
	var types []models.PlatformRecordType
	if err := db.Where("key IN ? AND deleted_at IS NULL", crmTrackerItemTypeKeys).Find(&types).Error; err != nil {
		return 0, fmt.Errorf("read the CRM follow-up types: %w", err)
	}
	marked := 0
	for _, t := range types {
		var entries []map[string]any
		raw := strings.TrimSpace(string(t.Capabilities))
		if raw == "" {
			raw = "[]"
		}
		if err := json.Unmarshal([]byte(raw), &entries); err != nil {
			// Left alone rather than rewritten: a capability list that does
			// not parse is a configuration problem of its own, and replacing
			// it here would destroy whatever it was trying to say.
			log.Printf("Warning: CRM: capabilities of %q do not parse, not marking it as a follow-up type: %v", t.Key, err)
			continue
		}
		if slices.ContainsFunc(entries, func(e map[string]any) bool {
			key, _ := e["key"].(string)
			return key == models.PlatformTrackerItemCapability
		}) {
			continue
		}
		// First, so it reads as what the type IS before what it does. The
		// empty config is the house shape every capability entry carries,
		// pinned by TestCRMCapabilitiesUseTheKeyConfigShape — this one takes
		// no configuration, and says so rather than omitting the key.
		entries = append([]map[string]any{{
			"key":    models.PlatformTrackerItemCapability,
			"config": map[string]any{},
		}}, entries...)
		next, err := json.Marshal(entries)
		if err != nil {
			return marked, fmt.Errorf("encode capabilities of %q: %w", t.Key, err)
		}
		if err := db.Model(&models.PlatformRecordType{}).Where("id = ?", t.ID).
			Update("capabilities", datatypes.JSON(next)).Error; err != nil {
			return marked, fmt.Errorf("mark %q as a follow-up type: %w", t.Key, err)
		}
		marked++
	}
	return marked, nil
}

// crmConvergeFieldLinkTypes creates the link type behind each single-link
// field and points the field at the link type its spec names, for a
// deployment seeded before either existed. It returns how many link types it
// created and how many field configurations it rewrote.
//
// A link FIELD without a link type stores a record id in the values bag and
// nothing else: the picker works, the value displays, and platform_record_links
// stays empty — so none of the relationship reads built on it (a timeline, a
// related-records tab, a link-scoped formula) can see anything. Like the
// option-source repair, nothing errors; the feature is simply absent.
func crmConvergeFieldLinkTypes(db *gorm.DB) (int, int, error) {
	created, err := crmCreateFieldLinkTypes(db)
	if err != nil {
		return created, 0, err
	}
	wired, err := crmBindLinkFields(db)
	return created, wired, err
}

// crmCreateFieldLinkTypes creates the link type behind each single-link field
// that generates one. The relationships crmSeedLinkTypes declares by hand are
// not created here: they belong to the seed, which runs first.
func crmCreateFieldLinkTypes(db *gorm.DB) (int, error) {
	created := 0
	for _, fl := range crmFieldLinkTypes() {
		var src, tgt models.PlatformRecordType
		if err := db.Where("key = ?", fl.sourceTypeKey).First(&src).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue // the CRM seed has not run on this database
			}
			return created, fmt.Errorf("find record type %q: %w", fl.sourceTypeKey, err)
		}
		if err := db.Where("key = ?", fl.targetTypeKey).First(&tgt).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			return created, fmt.Errorf("find record type %q: %w", fl.targetTypeKey, err)
		}

		var n int64
		if err := db.Model(&models.PlatformLinkType{}).Where("key = ?", fl.key).Count(&n).Error; err != nil {
			return created, fmt.Errorf("check link type %q: %w", fl.key, err)
		}
		if n > 0 {
			continue
		}
		lt := models.PlatformLinkType{
			ID: uuid.New(), Key: fl.key, Label: fl.label, LabelAr: fl.labelAr,
			SourceTypeIDs: datatypes.JSON(fmt.Sprintf("[%q]", src.ID.String())),
			TargetTypeIDs: datatypes.JSON(fmt.Sprintf("[%q]", tgt.ID.String())),
			Cardinality:   models.PlatformCardinalityOne,
		}
		if err := db.Create(&lt).Error; err != nil {
			return created, fmt.Errorf("create link type %q: %w", fl.key, err)
		}
		created++
	}
	return created, nil
}

// crmBindLinkFields writes the link type a link field's spec names onto the
// stored field, for every single-link field — the ones whose link type is
// generated from the field, and the polymorphic one that names a relationship
// crmSeedLinkTypes declares. A seed that creates the fields binds them as it
// writes them; this is the same binding for a database seeded earlier, and
// the two read the configuration from crmWithFieldLinkType so they cannot
// disagree about what a field should name.
//
// A field is rewritten only when it names no link type at all: one an
// administrator pointed somewhere else is theirs. A field whose link type
// does not exist is left alone too — binding it would name a relationship the
// engine cannot find, and every save of that field would fail outright, which
// is worse than the link going unrecorded.
func crmBindLinkFields(db *gorm.DB) (int, error) {
	wired := 0
	for _, spec := range crmTypeSpecs() {
		var rt models.PlatformRecordType
		if err := db.Where("key = ?", spec.key).First(&rt).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue // the CRM seed has not run on this database
			}
			return wired, fmt.Errorf("find record type %q: %w", spec.key, err)
		}
		for _, f := range spec.fields {
			if f.kind != models.PlatformKindLink {
				continue
			}
			key, err := crmFieldNamedLinkType(spec.key, f)
			if err != nil {
				return wired, err
			}
			if key == "" {
				continue
			}
			var n int64
			if err := db.Model(&models.PlatformLinkType{}).Where("key = ?", key).Count(&n).Error; err != nil {
				return wired, fmt.Errorf("check link type %q: %w", key, err)
			}
			if n == 0 {
				continue
			}

			var def models.PlatformFieldDef
			err = db.Where("record_type_id = ? AND key = ?", rt.ID, f.key).First(&def).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			if err != nil {
				return wired, fmt.Errorf("find field %q on %q: %w", f.key, spec.key, err)
			}
			var stored map[string]any
			if json.Unmarshal(def.Config, &stored) != nil {
				continue
			}
			if stored == nil {
				stored = map[string]any{}
			}
			if named, ok := stored["link_type_key"].(string); ok && strings.TrimSpace(named) != "" {
				continue
			}
			stored["link_type_key"] = key
			stored["relink"] = true
			out, err := json.Marshal(stored)
			if err != nil {
				return wired, fmt.Errorf("re-encode the config of field %q: %w", def.Key, err)
			}
			if err := db.Model(&models.PlatformFieldDef{}).Where("id = ?", def.ID).
				Update("config", datatypes.JSON(out)).Error; err != nil {
				return wired, fmt.Errorf("rewrite the config of field %q: %w", def.Key, err)
			}
			wired++
		}
	}
	return wired, nil
}

// crmFieldNamedLinkType is the link type key one field spec names — the one
// generated from the field, or the relationship the field declares for itself
// — or "" for a field that is not a single link. It reads the configuration
// through crmWithFieldLinkType, the same function the seed writes with, so a
// repair and a fresh seed cannot disagree about what a field names.
func crmFieldNamedLinkType(typeKey string, f crmFieldSpec) (string, error) {
	if f.kind != models.PlatformKindLink {
		return "", nil
	}
	cfg := f.config
	if cfg == "" {
		cfg = `{}`
	}
	want, err := crmWithFieldLinkType(cfg, typeKey, f.key)
	if err != nil {
		return "", fmt.Errorf("field %q on %q: %w", f.key, typeKey, err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(want), &m); err != nil {
		return "", fmt.Errorf("field %q on %q: configuration does not parse: %w", f.key, typeKey, err)
	}
	key, _ := m["link_type_key"].(string)
	return strings.TrimSpace(key), nil
}

// crmFieldNamedLinkTypeKeys is every link type key a single-link CRM field
// names, in a stable order. multi_link fields are excluded with the rest of
// the engine's reasons: the link layer reads a field's value as ONE record id
// and ignores them entirely.
func crmFieldNamedLinkTypeKeys() ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, spec := range crmTypeSpecs() {
		for _, f := range spec.fields {
			key, err := crmFieldNamedLinkType(spec.key, f)
			if err != nil {
				return nil, err
			}
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out, nil
}

// crmConvergeLinkCardinality narrows every link type a single-link field names
// to one link per record, for a deployment seeded while one of them was still
// declared as many.
//
// Cardinality is not a preference here, which is why this pass overrides what
// it finds while its sibling crmBindLinkFields leaves an administrator's
// choice alone: a field OWNS its link, and the engine finds that link by (link
// type, record) and takes the oldest. A field-backed link type that allows a
// second row gives the field a link it cannot see — and the next edit of the
// field re-points or deletes the wrong row. Every rewrite is logged so the
// change is not silent.
//
// Cardinality bounds the SOURCE side only (services.ValidateLink counts
// outgoing links), so narrowing one of these says "a task is about one
// record". It says nothing about how many tasks an account may carry.
//
// Nothing is narrowed while the data would contradict it: a record already
// holding two links of that type would be refused its next save, with a
// message about the record it picked rather than the extra row that is really
// blocking it. Those records are named in a warning instead, because there is
// no API that deletes a link row — clearing them is an operator's job.
func crmConvergeLinkCardinality(db *gorm.DB) (int, error) {
	keys, err := crmFieldNamedLinkTypeKeys()
	if err != nil {
		return 0, err
	}
	if len(keys) == 0 {
		return 0, nil
	}

	narrowed := 0
	err = db.Transaction(func(tx *gorm.DB) error {
		// One grouped query rather than one per key: the probe and the
		// narrowing then read the same snapshot of the link table.
		//
		// Joined to platform_records because platform_record_links has no
		// deleted_at of its own and nothing clears it when a record is soft
		// deleted: counting the links of a record in the trash would block the
		// repair for ever, on every boot, over a record nobody can see.
		type crowded struct {
			LinkTypeKey  string
			FromRecordID string
		}
		var rows []crowded
		if err := tx.Raw(`
			SELECT l.link_type_key AS link_type_key, l.from_record_id::text AS from_record_id
			FROM platform_record_links l
			JOIN platform_records r ON r.id = l.from_record_id
			WHERE l.link_type_key IN ? AND r.deleted_at IS NULL
			GROUP BY l.link_type_key, l.from_record_id
			HAVING COUNT(*) > 1`, keys).Scan(&rows).Error; err != nil {
			return fmt.Errorf("look for records holding more than one link of a type: %w", err)
		}
		blocked := map[string][]string{}
		for _, row := range rows {
			blocked[row.LinkTypeKey] = append(blocked[row.LinkTypeKey], row.FromRecordID)
		}

		// What each type says today. A type already narrowed has nothing to
		// converge, and nothing to warn about either: its duplicates predate
		// the rule and the engine has been living with them since. Warning
		// about them on every boot would ask an operator to clear rows to
		// unblock a change that already happened.
		var current []models.PlatformLinkType
		if err := tx.Where("key IN ?", keys).Find(&current).Error; err != nil {
			return fmt.Errorf("read the cardinality of the CRM link types: %w", err)
		}
		already := map[string]bool{}
		for _, lt := range current {
			already[lt.Key] = lt.Cardinality == models.PlatformCardinalityOne
		}

		for _, key := range keys {
			if already[key] {
				continue
			}
			if ids := blocked[key]; len(ids) > 0 {
				log.Printf("Warning: CRM: link type %q still allows more than one link per record, because %d record(s) already hold two or more of it: %s. A link field cannot own more than one link; remove the extra rows and restart.",
					key, len(ids), strings.Join(ids, ", "))
				continue
			}
			// An empty cardinality counts as not narrowed: ValidateLink
			// compares against "one" exactly and reads everything else,
			// blank included, as unbounded.
			res := tx.Model(&models.PlatformLinkType{}).
				Where("key = ? AND (cardinality IS NULL OR cardinality <> ?)", key, models.PlatformCardinalityOne).
				Update("cardinality", models.PlatformCardinalityOne)
			if res.Error != nil {
				return fmt.Errorf("narrow link type %q: %w", key, res.Error)
			}
			if res.RowsAffected > 0 {
				log.Printf("CRM: link type %q now allows one link per record; it is named by a link field, which can only own one", key)
				narrowed += int(res.RowsAffected)
			}
		}
		return nil
	})
	return narrowed, err
}

// crmRepairFieldConfig is the body of the repair, separated so a test can run
// it against a database it built itself. It returns the number of rows changed.
func crmRepairFieldConfig(db *gorm.DB) (int, error) {
	var fields []models.PlatformFieldDef
	err := db.
		Joins("JOIN platform_record_types t ON t.id = platform_field_defs.record_type_id").
		Where("t.key LIKE ?", `crm\_%`).
		Where(`platform_field_defs.config::jsonb ->> 'option_source' = ?`, "lookup_category").
		Where(`platform_field_defs.config::jsonb ->> 'lookup_category_code' IS NULL`).
		Where(`platform_field_defs.config::jsonb ->> 'code' IS NOT NULL`).
		Find(&fields).Error
	if err != nil {
		return 0, fmt.Errorf("find CRM dropdowns with an unreadable option source: %w", err)
	}
	changed := 0
	for _, f := range fields {
		var cfg map[string]any
		if err := json.Unmarshal(f.Config, &cfg); err != nil {
			// A config that does not parse is not this repair's to rewrite.
			continue
		}
		code, ok := cfg["code"].(string)
		if !ok || strings.TrimSpace(code) == "" {
			continue
		}
		delete(cfg, "code")
		cfg["lookup_category_code"] = code
		out, err := json.Marshal(cfg)
		if err != nil {
			return changed, fmt.Errorf("re-encode the config of field %q: %w", f.Key, err)
		}
		if err := db.Model(&models.PlatformFieldDef{}).Where("id = ?", f.ID).
			Update("config", datatypes.JSON(out)).Error; err != nil {
			return changed, fmt.Errorf("rewrite the config of field %q: %w", f.Key, err)
		}
		changed++
	}
	return changed, nil
}

// ── Permissions ─────────────────────────────────────────────────────────────

// The module-level codes a CRM role needs before any per-type code matters.
// platform:view is the gate on every register route; without it a salesperson
// cannot reach the screen the per-type codes would then filter.
var crmSalesModuleCodes = []string{
	"platform:view", "platform:create", "platform:update", "platform:transition",
	"reports:view",
}

// A sales manager additionally sees across organisational units — a pipeline
// is a team's, not a person's — and may save a report for the team to re-run.
var crmSalesManagerModuleCodes = []string{
	"platform:records:view_all_bodies", "reports:create", "reports:update",
}

// crmSeedPermissionsWhenEnabled creates the per-type permission codes of the
// CRM record types and grants them, on every boot of a CRM deployment.
//
// WHY IT EXISTS AT ALL. §7.11 restricts the register to the types whose
// platform:<type_key>:view code the caller holds, and the clause FAILS CLOSED:
// a type with no live code is invisible to everyone but a super admin, with no
// error anywhere — an empty register reads as "no records yet". The codes are
// created by platformSeedTypePermissions, which belongs to the EO pilot seed,
// and a CRM deployment deliberately does not run that seed (see the eoPilot
// gate in postgres.go). The eleven CRM types therefore had NO per-type codes
// at all, and the two CRM roles held no permissions of any kind.
//
// WHY IT RUNS EVERY BOOT rather than inside seedCRM: a deployment seeded
// before this existed never re-enters the once-only seed, and the state it
// leaves behind is silent. It is written to converge — it creates only codes
// that are absent and grants only codes a role does not already hold — so a
// second boot is a no-op and an administrator's own grants are never revoked.
func crmSeedPermissionsWhenEnabled(db *gorm.DB, crmEnabled, engineEnabled bool) {
	if !crmEnabled || !engineEnabled {
		return
	}
	created, granted, err := crmSeedPermissions(db)
	if err != nil {
		log.Printf("Warning: could not seed the CRM permission codes: %v", err)
		return
	}
	if created > 0 || granted > 0 {
		log.Printf("CRM: %d per-type permission code(s) created, %d grant(s) added to the CRM roles", created, granted)
	}
}

// crmSeedPermissions is the body, separated so a test can run it against a
// database it built itself. It returns how many codes it created and how many
// role grants it added.
func crmSeedPermissions(db *gorm.DB) (int, int, error) {
	var types []models.PlatformRecordType
	if err := db.Where("is_abstract = ? AND key LIKE ?", false, `crm\_%`).Order("key").Find(&types).Error; err != nil {
		return 0, 0, fmt.Errorf("list the concrete CRM record types: %w", err)
	}
	if len(types) == 0 {
		return 0, 0, nil
	}

	created := 0
	perTypeCodes := make([]string, 0, len(types)*len(models.PlatformTypePermissionActions))
	for _, t := range types {
		// Built by the SAME constructor the type designer writes through, so
		// a CRM type carries exactly the codes the gate asks for. Only the
		// human-facing wording is CRM's own: the shared builder says
		// "executive-office records", which is not what an administrator of a
		// CRM deployment is looking at.
		for _, perm := range models.PlatformTypePermissionsFor(t) {
			perm.Name = crmPermissionName(perm.Action)
			perm.Description = crmPermissionDescription(perm.Description, t)
			// UNSCOPED, as platformSeedTypePermissions is and for its reason:
			// permissions.code is uniquely indexed with no deleted_at
			// predicate, so a soft-deleted row still occupies its code and a
			// scoped read would report it absent, then fail to create it.
			var stored models.Permission
			err := db.Unscoped().Where("code = ?", perm.Code).First(&stored).Error
			switch {
			case errors.Is(err, gorm.ErrRecordNotFound):
				if err := db.Create(&perm).Error; err != nil {
					return created, 0, fmt.Errorf("create permission %q: %w", perm.Code, err)
				}
				created++
			case err != nil:
				return created, 0, fmt.Errorf("check permission %q: %w", perm.Code, err)
			}
			perTypeCodes = append(perTypeCodes, perm.Code)
		}
	}

	grants := map[string][]string{
		// admin holds every per-type code for the same reason spec §7.11 gives
		// it to the EO types: somebody must be able to see a register the day
		// it is configured.
		"admin":                 perTypeCodes,
		crmSalesRoleCode:        append(append([]string{}, perTypeCodes...), crmSalesModuleCodes...),
		crmSalesManagerRoleCode: append(append(append([]string{}, perTypeCodes...), crmSalesModuleCodes...), crmSalesManagerModuleCodes...),
	}
	granted := 0
	for _, roleCode := range []string{"admin", crmSalesRoleCode, crmSalesManagerRoleCode} {
		n, err := crmGrantCodes(db, roleCode, grants[roleCode])
		if err != nil {
			return created, granted, err
		}
		granted += n
	}
	return created, granted, nil
}

// crmGrantCodes gives a role every permission in codes that it does not
// already hold. A code with no live permission row is skipped, not created:
// the module-level codes belong to their own modules, and a deployment whose
// administrator deleted one has made a decision this seed does not reverse.
func crmGrantCodes(db *gorm.DB, roleCode string, codes []string) (int, error) {
	var role models.Role
	if err := db.Preload("Permissions").Where("code = ?", roleCode).First(&role).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// crm_sales and crm_sales_manager are created by crmSeedRoles
			// inside the once-only seed; "admin" by the core seed. A missing
			// role means this ran before them, which is a boot-order fault
			// worth saying out loud rather than a state to repair here.
			log.Printf("Warning: role %q was not found, so the CRM permission codes were not granted to it", roleCode)
			return 0, nil
		}
		return 0, fmt.Errorf("find role %q: %w", roleCode, err)
	}
	held := make(map[string]bool, len(role.Permissions))
	for _, p := range role.Permissions {
		held[p.Code] = true
	}
	want := make([]string, 0, len(codes))
	for _, c := range codes {
		if !held[c] {
			want = append(want, c)
		}
	}
	if len(want) == 0 {
		return 0, nil
	}
	var perms []models.Permission
	// Scoped: a deleted permission is not one to hand anybody.
	if err := db.Where("code IN ?", want).Find(&perms).Error; err != nil {
		return 0, fmt.Errorf("read the permissions to grant to %q: %w", roleCode, err)
	}
	if len(perms) == 0 {
		return 0, nil
	}
	if err := db.Model(&role).Association("Permissions").Append(perms); err != nil {
		return 0, fmt.Errorf("grant permissions to role %q: %w", roleCode, err)
	}
	return len(perms), nil
}

// crmPermissionName and crmPermissionDescription restate the shared per-type
// permission wording for a CRM deployment. The CODE is the shared one — it is
// what the gate reads — and only what an administrator reads changes.
func crmPermissionName(action string) string {
	return "CRM " + action
}

func crmPermissionDescription(shared string, t models.PlatformRecordType) string {
	verb := strings.SplitN(shared, " ", 2)[0]
	return fmt.Sprintf("%s CRM records of type %s (%s). %s", verb, t.Name, t.Key, models.PlatformTypePermissionEnforcedEN)
}

// ── Lists ───────────────────────────────────────────────────────────────────

// crmSeedLookups creates the lookup categories the matrix's "… list" dropdowns
// draw from, and the starter values for the five the FRD actually names.
//
// A category is created only when it is absent, and its values only when the
// category was absent: a deployment that has edited its own industry list must
// not have this seed push rows back into it on the next boot.
func crmSeedLookups(tx *gorm.DB) error {
	for _, spec := range crmLookupSpecs() {
		var existing int64
		if err := tx.Model(&models.LookupCategory{}).
			Where("code = ?", spec.code).Count(&existing).Error; err != nil {
			return fmt.Errorf("count lookup category %q: %w", spec.code, err)
		}
		if existing > 0 {
			continue
		}
		cat := models.LookupCategory{
			ID: uuid.New(), Code: spec.code, Name: spec.name, NameAr: spec.nameAr,
			// Not IsSystem: these are the client's lists to edit. The seed
			// only gives them a first set of values to work from.
			IsActive: true, FieldType: "select",
		}
		if err := tx.Create(&cat).Error; err != nil {
			return fmt.Errorf("create lookup category %q: %w", spec.code, err)
		}
		for i, v := range spec.values {
			val := models.LookupValue{
				ID: uuid.New(), CategoryID: cat.ID, Code: v[0], Name: v[1], NameAr: v[1],
				SortOrder: i + 1, IsActive: true, IsDefault: v[0] == spec.defaultCode,
			}
			if err := tx.Create(&val).Error; err != nil {
				return fmt.Errorf("create lookup value %q of %q: %w", v[0], spec.code, err)
			}
		}
	}
	return nil
}

// ── The abstract base ───────────────────────────────────────────────────────

// crmSeedBaseType creates the type every CRM type inherits from.
//
// It declares the ENGINE-OWNED fields — the ones that are columns on
// platform_records rather than entries in its values bag — under CRM wording.
// subject_en and subject_ar are the record's name in both languages, which is
// the feature list's "Bilingual name fields (Arabic / English)" row delivered
// for every type at once rather than per type. assigned_user_id is the owner,
// which covers "Account owner" and lead and deal ownership.
//
// A CRM base of its own, rather than inheriting the Executive Office base,
// because that one carries government wording (owning body, classification)
// crmBaseReferencePattern is the abstract base's numbering. A concrete type
// that declared no pattern of its own would inherit it, so it has to be a
// pattern the engine can render.
const crmBaseReferencePattern = "CRM-YYYY-NNNN"

// on every field label, and a label is what the user reads.
func crmSeedBaseType(tx *gorm.DB) (*models.PlatformRecordType, error) {
	base := models.PlatformRecordType{
		ID:               uuid.New(),
		Key:              crmBaseTypeKey,
		Name:             "CRM Base Record",
		NameAr:           "سجل إدارة العلاقات الأساسي",
		Icon:             "file-text",
		IsAbstract:       true,
		ReferenceMode:    models.PlatformReferenceModeOwn,
		ReferencePattern: crmBaseReferencePattern,
		ReferencePrefix:  "CRM",
		Capabilities:     datatypes.JSON(`[]`),
		IsActive:         true,
		// An abstract type holds no records, so it never wants a partition.
		PartitionPending: false,
	}
	if err := tx.Create(&base).Error; err != nil {
		return nil, fmt.Errorf("create record type %q: %w", base.Key, err)
	}
	for _, f := range crmBaseFieldDefs(base.ID) {
		if err := tx.Create(&f).Error; err != nil {
			return nil, fmt.Errorf("create field %q on %q: %w", f.Key, base.Key, err)
		}
	}
	return &base, nil
}

// crmBaseFieldDefs are the inherited fields.
//
// PROVENANCE MATTERS HERE. Everything the engine writes itself is `auto`:
// ValidateRecordValues rejects a submitted value for an `auto` field with a
// field-level message, whereas `system` falls through to the requiredness
// checks and is only caught later by a backstop. record_type_id and
// parent_record_id are chosen by the user, but on the create REQUEST rather
// than as values, so to the value pipeline the engine sets them.
//
// REQUIREDNESS is deliberately lenient on the base and narrowed per type. A
// conditional field with no required_rule makes ValidateRecordValues return a
// HARD error, so every save of every type would fail — a conditional default
// here would not be lenient, it would be broken.
func crmBaseFieldDefs(typeID uuid.UUID) []models.PlatformFieldDef {
	f := func(order int, key, label, labelAr, kind, provenance, required string) models.PlatformFieldDef {
		return models.PlatformFieldDef{
			ID:           uuid.New(),
			RecordTypeID: typeID,
			Key:          key,
			Label:        label,
			LabelAr:      labelAr,
			Kind:         kind,
			Config:       datatypes.JSON(`{}`),
			Provenance:   provenance,
			RequiredMode: required,
			SortOrder:    order,
		}
	}
	u, a := models.PlatformProvenanceUser, models.PlatformProvenanceAuto
	never, always := models.PlatformRequiredNever, models.PlatformRequiredAlways
	return []models.PlatformFieldDef{
		f(1, "reference", "Reference", "المرجع", models.PlatformKindAutoNumber, a, never),
		f(2, "subject_en", "Name (English)", "الاسم (إنجليزي)", models.PlatformKindText, u, always),
		f(3, "subject_ar", "Name (Arabic)", "الاسم (عربي)", models.PlatformKindText, u, never),
		f(4, "record_type_id", "Record type", "نوع السجل", models.PlatformKindText, a, never),
		f(5, "parent_record_id", "Parent record", "السجل الأصل", models.PlatformKindLink, a, never),
		f(6, "state_id", "Stage", "المرحلة", models.PlatformKindWorkflowState, a, never),
		f(7, "priority", "Priority", "الأولوية", models.PlatformKindDropdown, u, never),
		f(8, "assigned_user_id", "Owner", "المالك", models.PlatformKindUser, u, never),
		f(9, "owning_body_id", "Team", "الفريق", models.PlatformKindOrgUnit, u, never),
		f(10, "due_date", "Next action date", "تاريخ الإجراء التالي", models.PlatformKindDate, u, never),
		f(11, "created_by_id", "Created by and on", "أنشئ بواسطة وفي", models.PlatformKindUser, a, never),
		f(12, "closed_at", "Closed on", "تاريخ الإغلاق", models.PlatformKindDateTime, a, never),
		f(13, "attachments", "Attachments", "المرفقات", models.PlatformKindMultiFile, u, never),
		f(14, "change_reason", "Change reason", "سبب التغيير", models.PlatformKindLongText, u, never),
	}
}

// ── The five concrete types ─────────────────────────────────────────────────

type crmFieldSpec struct {
	key, label, labelAr, kind string
	required                  string
	// provenance empty means models.PlatformProvenanceUser: a field the
	// salesperson fills. "auto" is the engine's, "derived" is a formula.
	provenance string
	config     string // JSON; empty means {}
	// formula is the expression the engine recomputes a derived field from,
	// and recomputeOn declares the values it may name. A formula that names a
	// value no dependency declares is a configuration error the conformance
	// test catches, and a derived field with neither is simply not computed.
	formula     string
	recomputeOn string
	help        string
	// arUntranslated marks a label whose Arabic is the English wording
	// because no Arabic has been signed off. The engine has a column for it,
	// and a guessed Arabic label is worse than a visible English one.
	arUntranslated bool
	// matrixKey is set when this field overrides an inherited engine column:
	// it records the name the matrix gives it, e.g. Opportunity's
	// "sales_owner" stored in assigned_user_id. The conformance test reads it.
	matrixKey string
}

type crmTypeSpec struct {
	key, name, nameAr, icon string
	prefix, pattern         string
	capabilities            string // JSON array; empty means []
	fields                  []crmFieldSpec
}

// dropdown builds a field config from value/label pairs.
//
// label_ar is set to the English wording on purpose where no Arabic has been
// signed off. A guessed Arabic option label is worse than a visible English
// one: it looks authoritative and nobody goes back to check it. The engine has
// an ArUntranslated marker for exactly this, and these should carry it once
// the client reviews the list.
func crmDropdown(pairs ...[2]string) string {
	out := `{"options":[`
	for i, p := range pairs {
		if i > 0 {
			out += ","
		}
		out += fmt.Sprintf(`{"value":%q,"label":%q,"label_ar":%q}`, p[0], p[1], p[1])
	}
	return out + `]}`
}

// crmLinkTo points a link field at one record type.
func crmLinkTo(typeKey string) string {
	return fmt.Sprintf(`{"target_type_key":%q}`, typeKey)
}

// crmLinkVia points a link field at a relationship crmSeedLinkTypes declares,
// for a link that has no single target record type.
func crmLinkVia(linkTypeKey string) string {
	return fmt.Sprintf(`{"link_type_key":%q}`, linkTypeKey)
}

// crmFromList points a dropdown at a lookup category instead of a fixed list.
// The engine refuses a field that declares both, so this never sets options.
//
// The category is named by `lookup_category_code`, NOT by `code`. That is the
// spelling the resolver reads (frontend src/hooks/useLookupValues.ts) and the
// one the EO pilot seed already writes; nothing in Go reads either key, so a
// seed that wrote `code` produced a dropdown that parsed, validated, stored
// and rendered with ZERO options — the failure is invisible from this side
// entirely. crmRepairFieldConfig rewrites the rows a wrong-spelled seed left.
func crmFromList(code string) string {
	return fmt.Sprintf(`{"option_source":"lookup_category","lookup_category_code":%q}`, code)
}

// crmJSONOrEmpty is datatypes.JSON for a possibly-empty string. GORM writes a
// zero-length JSON column as invalid SQL, so an absent recompute_on has to be
// nil rather than "".
func crmJSONOrEmpty(raw string) datatypes.JSON {
	if raw == "" {
		return nil
	}
	return datatypes.JSON(raw)
}

// crmNeeds declares the own fields a formula may name. A field listed here
// must have a value or the formula does not run.
func crmNeeds(fields ...string) string {
	return crmDeps(fields, nil)
}

// crmNeedsOptional declares own fields the formula may name whether or not
// they are filled in: an unfilled one stands in as its kind's empty value.
// This is what makes a name out of parts, most of which are not required.
func crmNeedsOptional(required []string, optional ...string) string {
	return crmDeps(required, optional)
}

func crmDeps(required, optional []string) string {
	parts := make([]string, 0, len(required)+len(optional))
	for _, f := range required {
		parts = append(parts, fmt.Sprintf(`{"scope":"own","field":%q}`, f))
	}
	for _, f := range optional {
		parts = append(parts, fmt.Sprintf(`{"scope":"own","field":%q,"optional":true}`, f))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// crmFullName joins the parts of a person's name, skipping the ones nobody
// filled in. Written once because Lead and Contact both need it and a
// difference between them would show as two people's names formatted two ways.
func crmFullName(parts ...string) string {
	out := parts[0]
	for _, p := range parts[1:] {
		out += fmt.Sprintf(` + (%s == "" ? "" : " " + %s)`, p, p)
	}
	return "trim(" + out + ")"
}

// crmScore turns one qualification answer into points. The scale is 0-3 per
// answer, and crmLeadScore totals the six and rescales to 0-100, so the score
// is a percentage of the best possible answer set rather than an arbitrary
// number that means nothing without the formula in front of you.
func crmScore(field string, byAnswer [][2]string) string {
	out := ""
	for _, a := range byAnswer {
		out += fmt.Sprintf(`%s == %q ? %s : `, field, a[0], a[1])
	}
	return "(" + out + "0)"
}

func crmLeadScore() string {
	terms := []string{
		crmScore("q_need", [][2]string{{"confirmed", "3"}, {"potential", "2"}}),
		crmScore("q_budget", [][2]string{{"confirmed", "3"}, {"estimated", "2"}}),
		crmScore("q_authority", [][2]string{{"decision_maker", "3"}, {"influencer", "2"}}),
		crmScore("q_timeline", [][2]string{{"immediate", "3"}, {"1_3_months", "2"}, {"3_6_months", "1"}}),
		crmScore("q_fit", [][2]string{{"high", "3"}, {"medium", "2"}, {"low", "1"}}),
		crmScore("q_requirement", [][2]string{{"clearly_defined", "3"}, {"partially_defined", "2"}}),
	}
	return "round((" + strings.Join(terms, " + ") + ") * 100 / 18)"
}

func crmTypeSpecs() []crmTypeSpec {
	req, never := models.PlatformRequiredAlways, models.PlatformRequiredNever
	auto, derived := models.PlatformProvenanceAuto, models.PlatformProvenanceDerived
	text, long := models.PlatformKindText, models.PlatformKindLongText
	drop, multiSel := models.PlatformKindDropdown, models.PlatformKindMultiSelect
	num, pct, yesno := models.PlatformKindNumber, models.PlatformKindPercent, models.PlatformKindYesNo
	date, dateTime := models.PlatformKindDate, models.PlatformKindDateTime
	email, phone, url := models.PlatformKindEmail, models.PlatformKindPhone, models.PlatformKindURL
	link, multiLink := models.PlatformKindLink, models.PlatformKindMultiLink
	user, multiUser := models.PlatformKindUser, models.PlatformKindMultiUser
	file := models.PlatformKindFile
	_ = multiUser

	return []crmTypeSpec{
		{
			key: crmLeadTypeKey, name: "Lead", nameAr: "عميل محتمل", icon: "user-plus",
			prefix: "LEAD", pattern: "LEAD-YYYY-NNNNN",
			capabilities: `[{"key":"tracker_item","config":{}},{"key":"due_warning","config":{"days":[3,1]}}]`,
			fields: []crmFieldSpec{
				{key: "salutation", label: "Salutation", labelAr: "اللقب", kind: drop, required: never, config: crmDropdown([2]string{"mr", "Mr"}, [2]string{"ms", "Ms"}, [2]string{"dr", "Dr"}, [2]string{"eng", "Eng."})},
				{key: "first_name_en", label: "First Name (EN)", labelAr: "الاسم الأول", kind: text, required: req},
				{key: "middle_name", label: "Middle Name", labelAr: "الاسم الأوسط", kind: text, required: never},
				{key: "last_name_en", label: "Last Name (EN)", labelAr: "اسم العائلة", kind: text, required: never},
				{key: "subject_ar", label: "Full Name (AR)", labelAr: "Full Name (AR)", kind: text, required: never, arUntranslated: true, matrixKey: "full_name_ar"},
				{key: "subject_en", label: "Lead Name", labelAr: "Lead Name", kind: text, required: never, provenance: derived, formula: crmFullName("first_name_en", "middle_name", "last_name_en"), recomputeOn: crmNeedsOptional([]string{"first_name_en"}, "middle_name", "last_name_en"), arUntranslated: true, matrixKey: "lead_name"},
				{key: "organization_name", label: "Organization Name", labelAr: "اسم المنشأة", kind: text, required: req, help: "Organization + Contact (not enforced by the engine yet). Free text until conversion creates or links the Account"},
				{key: "account", label: "Existing Account", labelAr: "حساب قائم", kind: link, required: never, config: crmLinkTo(crmAccountTypeKey), help: "Set for existing-customer leads (upsell, renewal, referral)"},
				{key: "designation", label: "Designation", labelAr: "المسمى الوظيفي", kind: text, required: never},
				{key: "email", label: "Email", labelAr: "البريد الإلكتروني", kind: email, required: never, help: "Duplicate check (not enforced by the engine yet)."},
				{key: "mobile", label: "Mobile", labelAr: "الجوال", kind: phone, required: never, help: "Duplicate check (not enforced by the engine yet)."},
				{key: "phone", label: "Phone", labelAr: "الهاتف", kind: phone, required: never},
				{key: "phone_ext", label: "Phone Extension", labelAr: "Phone Extension", kind: text, required: never, arUntranslated: true},
				{key: "whatsapp", label: "WhatsApp Number", labelAr: "رقم واتساب", kind: phone, required: never},
				{key: "website", label: "Website", labelAr: "الموقع الإلكتروني", kind: url, required: never, help: "Duplicate check (not enforced by the engine yet)."},
				{key: "industry", label: "Industry", labelAr: "القطاع", kind: drop, required: never, config: crmFromList("crm_industry")},
				{key: "customer_segment", label: "Customer Segment", labelAr: "شريحة العميل", kind: drop, required: never, config: crmFromList("crm_customer_segment")},
				{key: "employees", label: "Number of Employees", labelAr: "عدد الموظفين", kind: num, required: never},
				{key: "annual_revenue", label: "Annual Revenue", labelAr: "الإيراد السنوي", kind: num, required: never, help: "Amount in the record's currency."},
				{key: "country", label: "Country", labelAr: "الدولة", kind: drop, required: never, config: crmFromList("crm_country"), help: "Default: Saudi Arabia (not applied by the engine yet)."},
				{key: "region", label: "Region", labelAr: "المنطقة", kind: text, required: never},
				{key: "city", label: "City", labelAr: "المدينة", kind: text, required: never},
				{key: "address", label: "Address", labelAr: "العنوان", kind: long, required: never},
				{key: "territory", label: "Territory", labelAr: "النطاق", kind: link, required: never, config: crmLinkTo(crmTerritoryTypeKey)},
				{key: "language", label: "Preferred Language", labelAr: "اللغة المفضلة", kind: drop, required: never, config: crmDropdown([2]string{"arabic", "Arabic"}, [2]string{"english", "English"})},
				{key: "lead_source", label: "Lead Source", labelAr: "مصدر العميل المحتمل", kind: drop, required: req, config: crmFromList("crm_lead_source")},
				{key: "source_detail", label: "Source Detail", labelAr: "Source Detail", kind: text, required: never, help: "Form or API that sent the lead", arUntranslated: true},
				{key: "campaign", label: "Campaign", labelAr: "الحملة", kind: link, required: never, config: crmLinkTo(crmCampaignTypeKey)},
				{key: "inquiry_type", label: "Inquiry Type", labelAr: "Inquiry Type", kind: drop, required: never, config: crmFromList("crm_inquiry_type"), arUntranslated: true},
				{key: "enquiry_message", label: "Enquiry Message", labelAr: "Enquiry Message", kind: long, required: never, arUntranslated: true},
				{key: "lead_rating", label: "Lead Rating", labelAr: "Lead Rating", kind: drop, required: never, config: crmDropdown([2]string{"hot", "Hot"}, [2]string{"warm", "Warm"}, [2]string{"cold", "Cold"}), help: "Values proposed; FRD names the field only", arUntranslated: true},
				{key: "q_need", label: "Need", labelAr: "Need", kind: drop, required: never, config: crmDropdown([2]string{"confirmed", "Confirmed"}, [2]string{"potential", "Potential"}, [2]string{"none", "None"}), arUntranslated: true},
				{key: "q_budget", label: "Budget", labelAr: "الميزانية", kind: drop, required: never, config: crmDropdown([2]string{"confirmed", "Confirmed"}, [2]string{"estimated", "Estimated"}, [2]string{"unknown", "Unknown"})},
				{key: "q_authority", label: "Authority", labelAr: "Authority", kind: drop, required: never, config: crmDropdown([2]string{"decision_maker", "Decision Maker"}, [2]string{"influencer", "Influencer"}, [2]string{"unknown", "Unknown"}), arUntranslated: true},
				{key: "q_timeline", label: "Timeline", labelAr: "Timeline", kind: drop, required: never, config: crmDropdown([2]string{"immediate", "Immediate"}, [2]string{"1_3_months", "1-3 months"}, [2]string{"3_6_months", "3-6 months"}, [2]string{"later", "Later"}), arUntranslated: true},
				{key: "q_fit", label: "Fit", labelAr: "Fit", kind: drop, required: never, config: crmDropdown([2]string{"high", "High"}, [2]string{"medium", "Medium"}, [2]string{"low", "Low"}), arUntranslated: true},
				{key: "q_requirement", label: "Requirement Clarity", labelAr: "Requirement Clarity", kind: drop, required: never, config: crmDropdown([2]string{"clearly_defined", "Clearly Defined"}, [2]string{"partially_defined", "Partially Defined"}, [2]string{"unknown", "Unknown"}), arUntranslated: true},
				{key: "lead_score", label: "Lead Score", labelAr: "Lead Score", kind: num, required: never, provenance: derived, formula: crmLeadScore(), recomputeOn: crmNeedsOptional(nil, "q_need", "q_budget", "q_authority", "q_timeline", "q_fit", "q_requirement"), help: "Out of 100: three points for the best answer to each of the six qualification questions. Replaced by the Cintrix scoring engine from MVP 1.", arUntranslated: true},
				{key: "requirement", label: "Requirement", labelAr: "المتطلب", kind: long, required: never},
				{key: "product_interest", label: "Product / Service Interest", labelAr: "Product / Service Interest", kind: multiSel, required: never, config: crmFromList("crm_product"), arUntranslated: true},
				{key: "product_plan", label: "Product Plan", labelAr: "Product Plan", kind: drop, required: never, config: crmFromList("crm_product_plan"), help: "Confirm still used", arUntranslated: true},
				{key: "estimated_budget", label: "Estimated Budget", labelAr: "Estimated Budget", kind: num, required: never, help: "Amount in the record's currency. Frappe price assumed to be the quoted budget; confirm", arUntranslated: true},
				{key: "price_slab", label: "Price Slab", labelAr: "Price Slab", kind: drop, required: never, config: crmFromList("crm_price_slab"), help: "Legacy; confirm still used", arUntranslated: true},
				{key: "billing_type", label: "Billing Type", labelAr: "Billing Type", kind: drop, required: never, config: crmFromList("crm_billing_type"), help: "Legacy; confirm still used", arUntranslated: true},
				{key: "expected_purchase_date", label: "Expected Purchase Date", labelAr: "Expected Purchase Date", kind: date, required: never, arUntranslated: true},
				{key: "decision_maker", label: "Decision Maker", labelAr: "Decision Maker", kind: text, required: never, arUntranslated: true},
				{key: "decision_process", label: "Decision Process", labelAr: "Decision Process", kind: long, required: never, arUntranslated: true},
				{key: "competitors", label: "Competitors", labelAr: "المنافسون", kind: multiLink, required: never, config: crmLinkTo(crmCompetitorTypeKey)},
				{key: "existing_system", label: "Existing System", labelAr: "Existing System", kind: text, required: never, arUntranslated: true},
				{key: "pain_points", label: "Pain Points", labelAr: "Pain Points", kind: long, required: never, arUntranslated: true},
				{key: "remarks", label: "Remarks", labelAr: "ملاحظات", kind: long, required: never},
				{key: "assigned_user_id", label: "Lead Owner", labelAr: "Lead Owner", kind: user, required: req, help: "Default: Creator (not applied by the engine yet).", arUntranslated: true, matrixKey: "lead_owner"},
				{key: "sales_team", label: "Sales Team", labelAr: "فريق المبيعات", kind: link, required: never, config: crmLinkTo(crmSalesTeamTypeKey)},
				{key: "territory_manager", label: "Territory Manager", labelAr: "Territory Manager", kind: user, required: never, provenance: derived, help: "The manager of the lead's territory. Not computed yet: a formula can read the record's own values, its children's and an ancestor's, but the territory is a LINK, and the engine has no scope for reading across one.", arUntranslated: true},
				{key: "assigned_to", label: "Assigned Salesperson", labelAr: "Assigned Salesperson", kind: user, required: never, arUntranslated: true},
				{key: "assigned_on", label: "Assignment Date", labelAr: "Assignment Date", kind: dateTime, required: never, provenance: auto, help: "Set by the Assigned transition", arUntranslated: true},
				{key: "sla_due", label: "SLA Due", labelAr: "SLA Due", kind: dateTime, required: never, provenance: auto, help: "Timer from the lead-source SLA (30 min to 1 business day)", arUntranslated: true},
				{key: "first_response_on", label: "First Response On", labelAr: "First Response On", kind: dateTime, required: never, provenance: auto, help: "Set by the Contacted transition", arUntranslated: true},
				{key: "last_contact_date", label: "Last Contact Date", labelAr: "Last Contact Date", kind: date, required: never, arUntranslated: true},
				{key: "due_date", label: "Next Follow-up Date", labelAr: "Next Follow-up Date", kind: dateTime, required: never, arUntranslated: true, matrixKey: "next_followup"},
				{key: "next_action", label: "Next Action", labelAr: "الإجراء التالي", kind: text, required: never},
				{key: "followup_status", label: "Follow-up Status", labelAr: "Follow-up Status", kind: text, required: never, provenance: derived, help: "Pending, due today or overdue, from the next follow-up date. Not computed yet: it depends on today's date, and a derived field is recomputed when the record is saved, so a stored answer would be right on the day it was written and wrong every day after. It belongs in the read path.", arUntranslated: true},
				{key: "opportunity", label: "Converted Opportunity", labelAr: "Converted Opportunity", kind: link, required: never, config: crmLinkTo(crmOpportunityTypeKey), arUntranslated: true},
				{key: "contact", label: "Converted Contact", labelAr: "Converted Contact", kind: link, required: never, config: crmLinkTo(crmContactTypeKey), arUntranslated: true},
				{key: "qualified_by", label: "Qualified By", labelAr: "Qualified By", kind: user, required: never, provenance: auto, help: "Set by the Qualified transition", arUntranslated: true},
				{key: "qualified_on", label: "Qualified On", labelAr: "Qualified On", kind: date, required: never, provenance: auto, help: "Set by the Qualified transition", arUntranslated: true},
				{key: "disqualify_reason", label: "Disqualification Reason", labelAr: "Disqualification Reason", kind: drop, required: never, config: crmDropdown([2]string{"no_budget", "No budget"}, [2]string{"no_need", "No need"}, [2]string{"not_decision_maker", "Not decision maker"}, [2]string{"out_of_territory", "Out of territory"}, [2]string{"duplicate", "Duplicate"}, [2]string{"invalid_contact", "Invalid contact"}, [2]string{"other", "Other"}), help: "Values proposed", arUntranslated: true},
				{key: "lost_reason", label: "Lost Reason", labelAr: "Lost Reason", kind: drop, required: never, config: crmFromList("crm_lost_reason"), arUntranslated: true},
				{key: "unsubscribed", label: "Unsubscribed", labelAr: "Unsubscribed", kind: yesno, required: never, help: "Default: No (not applied by the engine yet).", arUntranslated: true},
				{key: "source_system", label: "Source System", labelAr: "Source System", kind: text, required: never, help: "Origin site for API-created leads", arUntranslated: true},
				{key: "external_ref", label: "External Reference", labelAr: "External Reference", kind: text, required: never, help: "Unique per source system (not enforced by the engine yet).", arUntranslated: true},
			},
		},
		{
			key: crmAccountTypeKey, name: "Account", nameAr: "حساب", icon: "building-2",
			prefix: "ACC", pattern: "ACC-NNNNN",
			fields: []crmFieldSpec{
				{key: "subject_en", label: "Organization Name (EN)", labelAr: "Organization Name (EN)", kind: text, required: req, help: "Duplicate check (not enforced by the engine yet).", arUntranslated: true, matrixKey: "name_en"},
				{key: "subject_ar", label: "Organization Name (AR)", labelAr: "Organization Name (AR)", kind: text, required: never, arUntranslated: true, matrixKey: "name_ar"},
				{key: "trading_name", label: "Trading Name", labelAr: "الاسم التجاري", kind: text, required: never},
				{key: "customer_type", label: "Customer Type", labelAr: "Customer Type", kind: drop, required: req, config: crmDropdown([2]string{"prospect", "Prospect"}, [2]string{"customer", "Customer"}, [2]string{"partner", "Partner"}, [2]string{"former_customer", "Former Customer"}), help: "Default: Prospect (not applied by the engine yet).", arUntranslated: true},
				{key: "industry", label: "Industry", labelAr: "القطاع", kind: drop, required: never, config: crmFromList("crm_industry")},
				{key: "customer_segment", label: "Customer Segment", labelAr: "شريحة العميل", kind: drop, required: never, config: crmFromList("crm_customer_segment")},
				{key: "employees", label: "Number of Employees", labelAr: "عدد الموظفين", kind: num, required: never},
				{key: "annual_revenue", label: "Annual Revenue", labelAr: "الإيراد السنوي", kind: num, required: never, help: "Amount in the record's currency."},
				{key: "website", label: "Website", labelAr: "الموقع الإلكتروني", kind: url, required: never, help: "Duplicate check (not enforced by the engine yet)."},
				{key: "phone", label: "Phone", labelAr: "الهاتف", kind: phone, required: never, help: "Duplicate check (not enforced by the engine yet)."},
				{key: "email", label: "General Email", labelAr: "General Email", kind: email, required: never, arUntranslated: true},
				{key: "vat_no", label: "Tax / VAT Registration No.", labelAr: "Tax / VAT Registration No.", kind: text, required: never, help: "Duplicate check (not enforced by the engine yet).", arUntranslated: true},
				{key: "country", label: "Country", labelAr: "الدولة", kind: drop, required: never, config: crmFromList("crm_country"), help: "Default: Saudi Arabia (not applied by the engine yet)."},
				{key: "city", label: "City", labelAr: "المدينة", kind: text, required: never},
				{key: "address", label: "Address", labelAr: "العنوان", kind: long, required: never},
				{key: "territory", label: "Territory", labelAr: "النطاق", kind: link, required: never, config: crmLinkTo(crmTerritoryTypeKey)},
				{key: "parent_account", label: "Parent Organization", labelAr: "Parent Organization", kind: link, required: never, config: crmLinkTo(crmAccountTypeKey), arUntranslated: true},
				{key: "primary_contact", label: "Primary Contact", labelAr: "Primary Contact", kind: link, required: never, config: crmLinkTo(crmContactTypeKey), arUntranslated: true},
				{key: "assigned_user_id", label: "Account Owner", labelAr: "Account Owner", kind: user, required: req, help: "Default: Creator (not applied by the engine yet).", arUntranslated: true, matrixKey: "account_owner"},
				{key: "sales_team", label: "Sales Team", labelAr: "فريق المبيعات", kind: link, required: never, config: crmLinkTo(crmSalesTeamTypeKey)},
				{key: "customer_since", label: "Customer Since", labelAr: "Customer Since", kind: date, required: never, provenance: auto, help: "Set when the first Opportunity is won", arUntranslated: true},
			},
		},
		{
			key: crmContactTypeKey, name: "Contact", nameAr: "جهة اتصال", icon: "users",
			prefix: "CON", pattern: "CON-NNNNN",
			fields: []crmFieldSpec{
				{key: "salutation", label: "Salutation", labelAr: "اللقب", kind: drop, required: never, config: crmDropdown([2]string{"mr", "Mr"}, [2]string{"ms", "Ms"}, [2]string{"dr", "Dr"}, [2]string{"eng", "Eng."})},
				{key: "first_name_en", label: "First Name (EN)", labelAr: "الاسم الأول", kind: text, required: req},
				{key: "last_name_en", label: "Last Name (EN)", labelAr: "اسم العائلة", kind: text, required: never},
				{key: "subject_en", label: "Full Name", labelAr: "Full Name", kind: text, required: never, provenance: derived, formula: crmFullName("first_name_en", "last_name_en"), recomputeOn: crmNeedsOptional([]string{"first_name_en"}, "last_name_en"), arUntranslated: true, matrixKey: "full_name"},
				{key: "subject_ar", label: "Full Name (AR)", labelAr: "Full Name (AR)", kind: text, required: never, arUntranslated: true, matrixKey: "full_name_ar"},
				{key: "job_title", label: "Job Title", labelAr: "المسمى الوظيفي", kind: text, required: never},
				{key: "department", label: "Department", labelAr: "الإدارة", kind: text, required: never},
				{key: "email", label: "Email", labelAr: "البريد الإلكتروني", kind: email, required: never, help: "Duplicate check (not enforced by the engine yet)."},
				{key: "mobile", label: "Mobile", labelAr: "الجوال", kind: phone, required: never, help: "Duplicate check (not enforced by the engine yet)."},
				{key: "phone", label: "Phone", labelAr: "الهاتف", kind: phone, required: never},
				{key: "whatsapp", label: "WhatsApp Number", labelAr: "رقم واتساب", kind: phone, required: never},
				{key: "linkedin", label: "LinkedIn", labelAr: "لينكدإن", kind: url, required: never},
				{key: "address", label: "Address", labelAr: "العنوان", kind: long, required: never},
				{key: "comm_preference", label: "Communication Preference", labelAr: "Communication Preference", kind: drop, required: never, config: crmDropdown([2]string{"email", "Email"}, [2]string{"phone", "Phone"}, [2]string{"whatsapp", "WhatsApp"}, [2]string{"sms", "SMS"}, [2]string{"in_person", "In person"}), help: "Cintrix routing reads it from MVP 1", arUntranslated: true},
				{key: "language", label: "Preferred Language", labelAr: "اللغة المفضلة", kind: drop, required: never, config: crmDropdown([2]string{"arabic", "Arabic"}, [2]string{"english", "English"})},
				{key: "account", label: "Account", labelAr: "الحساب", kind: link, required: never, config: crmLinkTo(crmAccountTypeKey)},
				{key: "other_accounts", label: "Other Accounts", labelAr: "Other Accounts", kind: multiLink, required: never, config: crmLinkTo(crmAccountTypeKey), arUntranslated: true},
				{key: "contact_type", label: "Contact Type", labelAr: "Contact Type", kind: drop, required: never, config: crmDropdown([2]string{"prospect", "Prospect"}, [2]string{"customer", "Customer"}, [2]string{"partner", "Partner"}, [2]string{"vendor", "Vendor"}, [2]string{"other", "Other"}), help: "Values proposed", arUntranslated: true},
				{key: "contact_roles", label: "Contact Roles", labelAr: "Contact Roles", kind: multiSel, required: never, config: crmDropdown([2]string{"decision_maker", "Decision Maker"}, [2]string{"buyer", "Buyer"}, [2]string{"influencer", "Influencer"}, [2]string{"user", "User"}, [2]string{"technical_contact", "Technical Contact"}, [2]string{"finance_contact", "Finance Contact"}, [2]string{"procurement", "Procurement"}, [2]string{"management", "Management"}, [2]string{"other", "Other"}), help: "Covers the FRD's Decision Maker / Influencer / Technical / Finance flags", arUntranslated: true},
				{key: "is_primary", label: "Primary Contact", labelAr: "Primary Contact", kind: yesno, required: never, help: "Default: No (not applied by the engine yet).", arUntranslated: true},
				{key: "source_lead", label: "Source Lead", labelAr: "Source Lead", kind: link, required: never, config: crmLinkTo(crmLeadTypeKey), arUntranslated: true},
				{key: "assigned_user_id", label: "Contact Owner", labelAr: "Contact Owner", kind: user, required: req, help: "Default: Creator (not applied by the engine yet).", arUntranslated: true, matrixKey: "contact_owner"},
				{key: "do_not_contact", label: "Do Not Contact", labelAr: "Do Not Contact", kind: yesno, required: never, help: "Default: No (not applied by the engine yet).", arUntranslated: true},
			},
		},
		{
			key: crmOpportunityTypeKey, name: "Opportunity", nameAr: "فرصة بيع", icon: "handshake",
			prefix: "OPP", pattern: "OPP-YYYY-NNNNN",
			capabilities: `[{"key":"approval","config":{"stamp_key":"discount_approval","transitions":["approve_discount"]}},{"key":"due_warning","config":{"days":[7,3]}}]`,
			fields: []crmFieldSpec{
				{key: "subject_en", label: "Opportunity Name", labelAr: "Opportunity Name", kind: text, required: req, arUntranslated: true, matrixKey: "opportunity_name"},
				{key: "account", label: "Account", labelAr: "الحساب", kind: link, required: req, config: crmLinkTo(crmAccountTypeKey)},
				{key: "primary_contact", label: "Primary Contact", labelAr: "Primary Contact", kind: link, required: never, config: crmLinkTo(crmContactTypeKey), arUntranslated: true},
				{key: "other_contacts", label: "Other Contacts", labelAr: "Other Contacts", kind: multiLink, required: never, config: crmLinkTo(crmContactTypeKey), arUntranslated: true},
				{key: "opportunity_type", label: "Opportunity Type", labelAr: "Opportunity Type", kind: drop, required: req, config: crmDropdown([2]string{"new_business", "New Business"}, [2]string{"upsell", "Upsell"}, [2]string{"cross_sell", "Cross-sell"}, [2]string{"renewal", "Renewal"}), help: "Default: New Business (not applied by the engine yet).", arUntranslated: true},
				{key: "lead", label: "Lead Reference", labelAr: "Lead Reference", kind: link, required: never, config: crmLinkTo(crmLeadTypeKey), arUntranslated: true},
				{key: "source", label: "Source", labelAr: "المصدر", kind: drop, required: never, config: crmFromList("crm_lead_source"), help: "Default: From Lead (not applied by the engine yet)."},
				{key: "campaign", label: "Campaign", labelAr: "الحملة", kind: link, required: never, config: crmLinkTo(crmCampaignTypeKey), help: "Default: From Lead (not applied by the engine yet)."},
				{key: "territory", label: "Territory", labelAr: "النطاق", kind: link, required: never, config: crmLinkTo(crmTerritoryTypeKey), help: "Default: From Account (not applied by the engine yet)."},
				{key: "industry", label: "Industry", labelAr: "القطاع", kind: drop, required: never, config: crmFromList("crm_industry"), help: "Default: From Account (not applied by the engine yet)."},
				{key: "customer_segment", label: "Customer Segment", labelAr: "شريحة العميل", kind: drop, required: never, config: crmFromList("crm_customer_segment"), help: "Default: From Account (not applied by the engine yet)."},
				{key: "project_name", label: "Project Name", labelAr: "Project Name", kind: text, required: never, arUntranslated: true},
				{key: "business_unit", label: "Business Unit", labelAr: "Business Unit", kind: drop, required: never, config: crmFromList("crm_business_unit"), arUntranslated: true},
				{key: "department", label: "Department", labelAr: "الإدارة", kind: drop, required: never, config: crmFromList("crm_department")},
				{key: "description", label: "Description", labelAr: "الوصف", kind: long, required: never},
				{key: "currency", label: "Currency", labelAr: "العملة", kind: drop, required: req, config: crmDropdown([2]string{"sar", "SAR"}, [2]string{"usd", "USD"}, [2]string{"eur", "EUR"}, [2]string{"aed", "AED"}), help: "Default: SAR (not applied by the engine yet)."},
				{key: "exchange_rate", label: "Exchange Rate", labelAr: "Exchange Rate", kind: num, required: never, help: "Default: 1 (not applied by the engine yet).", arUntranslated: true},
				{key: "estimated_value", label: "Estimated Value", labelAr: "Estimated Value", kind: num, required: never, help: "Amount in the record's currency.", arUntranslated: true},
				{key: "discount_pct", label: "Discount %", labelAr: "Discount %", kind: pct, required: never, help: "Above threshold sends the deal to Commercial Approval", arUntranslated: true},
				{key: "expected_value", label: "Expected Value", labelAr: "Expected Value", kind: num, required: never, help: "Amount in the record's currency. Sum of Product Lines once MVP 2 adds them", arUntranslated: true},
				{key: "expected_value_base", label: "Expected Value (SAR)", labelAr: "Expected Value (SAR)", kind: num, required: never, provenance: derived, formula: "expected_value * exchange_rate", recomputeOn: crmNeedsOptional(nil, "expected_value", "exchange_rate"), help: "The expected value in the house currency. An unset exchange rate counts as zero rather than as one: a rate nobody has entered is not the same as parity.", arUntranslated: true},
				{key: "probability", label: "Probability", labelAr: "الاحتمالية", kind: pct, required: req, help: "Default: From stage (not applied by the engine yet)."},
				{key: "weighted_value", label: "Weighted Value", labelAr: "Weighted Value", kind: num, required: never, provenance: derived, formula: "round(expected_value * probability / 100)", recomputeOn: crmNeedsOptional([]string{"probability"}, "expected_value"), help: "Expected value weighted by the stage's probability, which the matrix records as a percentage.", arUntranslated: true},
				{key: "final_value", label: "Final Value", labelAr: "Final Value", kind: num, required: never, help: "Amount in the record's currency.", arUntranslated: true},
				{key: "assigned_user_id", label: "Sales Owner", labelAr: "Sales Owner", kind: user, required: req, help: "Default: Creator (not applied by the engine yet).", arUntranslated: true, matrixKey: "sales_owner"},
				{key: "sales_team", label: "Sales Team", labelAr: "فريق المبيعات", kind: link, required: never, config: crmLinkTo(crmSalesTeamTypeKey)},
				{key: "sdm", label: "Solution Delivery Manager", labelAr: "Solution Delivery Manager", kind: user, required: never, help: "Meaning of SDM to confirm", arUntranslated: true},
				{key: "due_date", label: "Expected Closing Date", labelAr: "Expected Closing Date", kind: date, required: never, arUntranslated: true, matrixKey: "expected_close"},
				{key: "next_followup", label: "Next Follow-up Date", labelAr: "Next Follow-up Date", kind: dateTime, required: never, arUntranslated: true},
				{key: "next_action", label: "Next Action", labelAr: "الإجراء التالي", kind: text, required: never},
				{key: "requirement", label: "Requirement", labelAr: "المتطلب", kind: long, required: never},
				{key: "customer_need", label: "Customer Need / Client Case", labelAr: "Customer Need / Client Case", kind: long, required: never, arUntranslated: true},
				{key: "proposed_solution", label: "Proposed Solution", labelAr: "Proposed Solution", kind: long, required: never, arUntranslated: true},
				{key: "decision_maker", label: "Decision Maker", labelAr: "Decision Maker", kind: link, required: never, config: crmLinkTo(crmContactTypeKey), arUntranslated: true},
				{key: "competitors", label: "Competitors", labelAr: "المنافسون", kind: multiLink, required: never, config: crmLinkTo(crmCompetitorTypeKey)},
				{key: "competitor_notes", label: "Competitor Notes", labelAr: "Competitor Notes", kind: long, required: never, arUntranslated: true},
				{key: "proposal_deadline", label: "Proposal Deadline", labelAr: "Proposal Deadline", kind: date, required: never, arUntranslated: true},
				{key: "proposal_doc", label: "Proposal Document", labelAr: "Proposal Document", kind: file, required: never, arUntranslated: true},
				{key: "quotation_no", label: "Quotation No.", labelAr: "Quotation No.", kind: text, required: never, help: "Typed in MVP 0; linked to FoxERP quotation from MVP 2", arUntranslated: true},
				{key: "expected_order_date", label: "Expected Order Date", labelAr: "Expected Order Date", kind: date, required: never, arUntranslated: true},
				{key: "win_reason", label: "Winning Reason", labelAr: "Winning Reason", kind: drop, required: never, config: crmDropdown([2]string{"price", "Price"}, [2]string{"solution_fit", "Solution fit"}, [2]string{"relationship", "Relationship"}, [2]string{"delivery_time", "Delivery time"}, [2]string{"local_presence", "Local presence"}, [2]string{"other", "Other"}), help: "Values proposed", arUntranslated: true},
				{key: "priority", label: "Priority", labelAr: "الأولوية", kind: drop, required: never, config: crmDropdown([2]string{"high", "High"}, [2]string{"medium", "Medium"}, [2]string{"low", "Low"}), help: "Default: Medium (not applied by the engine yet).", matrixKey: "priority"},
				{key: "forecast_category", label: "Forecast Category", labelAr: "Forecast Category", kind: drop, required: req, config: crmDropdown([2]string{"pipeline", "Pipeline"}, [2]string{"best_case", "Best Case"}, [2]string{"commit", "Commit"}, [2]string{"closed_won", "Closed Won"}, [2]string{"closed_lost", "Closed Lost"}), help: "Default: From stage (not applied by the engine yet).", arUntranslated: true},
				{key: "risk_level", label: "Risk Level", labelAr: "Risk Level", kind: drop, required: never, config: crmDropdown([2]string{"high", "High"}, [2]string{"medium", "Medium"}, [2]string{"low", "Low"}), help: "Set by stagnation timers; AI risk from MVP 2", arUntranslated: true},
				{key: "approval_status", label: "Approval Status", labelAr: "Approval Status", kind: drop, required: never, config: crmDropdown([2]string{"not_required", "Not Required"}, [2]string{"pending", "Pending"}, [2]string{"approved", "Approved"}, [2]string{"rejected", "Rejected"}), help: "Default: Not Required (not applied by the engine yet). Set by the approval stamp at Commercial Approval", arUntranslated: true},
				{key: "lost_reason", label: "Lost Reason", labelAr: "Lost Reason", kind: drop, required: never, config: crmFromList("crm_lost_reason"), arUntranslated: true},
				{key: "lost_remarks", label: "Lost Remarks", labelAr: "Lost Remarks", kind: long, required: never, arUntranslated: true},
				{key: "lost_date", label: "Lost Date", labelAr: "Lost Date", kind: date, required: never, provenance: auto, help: "Set by the Lost transition", arUntranslated: true},
				{key: "stage_entered_on", label: "Stage Entered On", labelAr: "Stage Entered On", kind: dateTime, required: never, provenance: auto, help: "Set on every stage transition", arUntranslated: true},
				{key: "days_in_stage", label: "Days in Stage", labelAr: "Days in Stage", kind: num, required: never, provenance: derived, help: "Days since the opportunity entered its current stage. Not computed yet, for the same reason as a lead's follow-up status: it counts from today, and nothing re-saves the record at midnight.", arUntranslated: true},
				{key: "first_response_hours", label: "First Response (hours)", labelAr: "First Response (hours)", kind: num, required: never, help: "Legacy; kept for migrated records", arUntranslated: true},
				{key: "tender_no", label: "Tender Number", labelAr: "Tender Number", kind: text, required: never, arUntranslated: true},
				{key: "tender_link", label: "Tender Link", labelAr: "Tender Link", kind: url, required: never, arUntranslated: true},
				{key: "tender_issue_date", label: "Tender Issue Date", labelAr: "Tender Issue Date", kind: date, required: never, arUntranslated: true},
				{key: "tender_submission_date", label: "Tender Submission Date", labelAr: "Tender Submission Date", kind: date, required: never, arUntranslated: true},
				{key: "tender_price", label: "Tender Price", labelAr: "Tender Price", kind: num, required: never, help: "Amount in the record's currency.", arUntranslated: true},
				{key: "guarantee_required", label: "Initial Guarantee Required", labelAr: "Initial Guarantee Required", kind: yesno, required: never, help: "Default: No (not applied by the engine yet). Assumed to be the bid bond; confirm", arUntranslated: true},
				{key: "guarantee_basis", label: "Guarantee Basis", labelAr: "Guarantee Basis", kind: drop, required: never, config: crmFromList("crm_guarantee_basis"), arUntranslated: true},
				{key: "guarantee_pct", label: "Guarantee %", labelAr: "Guarantee %", kind: pct, required: never, help: "Meaning to confirm", arUntranslated: true},
				{key: "guarantee_amount", label: "Guarantee Amount", labelAr: "Guarantee Amount", kind: num, required: never, help: "Amount in the record's currency. Meaning to confirm", arUntranslated: true},
				{key: "guarantee_expiry", label: "Guarantee Expiry Date", labelAr: "Guarantee Expiry Date", kind: date, required: never, help: "Meaning to confirm", arUntranslated: true},
				{key: "involvement_type", label: "Involvement Type", labelAr: "Involvement Type", kind: drop, required: never, config: crmFromList("crm_involvement_type"), help: "Meaning to confirm", arUntranslated: true},
				{key: "contract_duration", label: "Contract Duration", labelAr: "Contract Duration", kind: text, required: never, help: "Unit to confirm", arUntranslated: true},
				{key: "case_design", label: "Case Design", labelAr: "Case Design", kind: text, required: never, help: "Meaning to confirm", arUntranslated: true},
			},
		},
		{
			key: crmTaskTypeKey, name: "Task", nameAr: "مهمة", icon: "check-square",
			prefix: "TSK", pattern: "TSK-NNNNN",
			capabilities: `[{"key":"tracker_item","config":{}},{"key":"due_warning","config":{"days":[3,1]}}]`,
			fields: []crmFieldSpec{
				{key: "subject_en", label: "Subject", labelAr: "Subject", kind: text, required: req, arUntranslated: true, matrixKey: "subject"},
				{key: "task_type", label: "Task Type", labelAr: "Task Type", kind: drop, required: never, config: crmDropdown([2]string{"follow_up", "Follow-up"}, [2]string{"to_do", "To-do"}, [2]string{"reminder", "Reminder"}, [2]string{"demo_preparation", "Demo preparation"}, [2]string{"other", "Other"}), help: "Default: Follow-up (not applied by the engine yet).", arUntranslated: true},
				{key: "description", label: "Description", labelAr: "الوصف", kind: long, required: never},
				// No target_type_key: a task hangs off a lead, an account, a
				// contact or an opportunity, and crm_task_on is the link type
				// that already says so.
				{key: "related_record", label: "Related Record", labelAr: "Related Record", kind: link, required: req, config: crmLinkVia(crmTaskOnLinkKey), arUntranslated: true},
				{key: "assigned_user_id", label: "Assigned To", labelAr: "Assigned To", kind: user, required: req, help: "Default: Creator (not applied by the engine yet).", arUntranslated: true, matrixKey: "assigned_to"},
				{key: "priority", label: "Priority", labelAr: "الأولوية", kind: drop, required: never, config: crmDropdown([2]string{"high", "High"}, [2]string{"medium", "Medium"}, [2]string{"low", "Low"}), help: "Default: Medium (not applied by the engine yet).", matrixKey: "priority"},
				{key: "start_date", label: "Start Date", labelAr: "تاريخ البداية", kind: date, required: never, help: "Default: Today (not applied by the engine yet)."},
				{key: "due_date", label: "Due Date", labelAr: "Due Date", kind: dateTime, required: req, arUntranslated: true, matrixKey: "due_date"},
				{key: "reminder", label: "Reminder", labelAr: "Reminder", kind: dateTime, required: never, arUntranslated: true},
				{key: "completion_pct", label: "Completion %", labelAr: "Completion %", kind: pct, required: never, help: "Default: 0 (not applied by the engine yet).", arUntranslated: true},
				{key: "outcome", label: "Outcome", labelAr: "Outcome", kind: long, required: never, arUntranslated: true},
				{key: "attachments", label: "Attachments", labelAr: "Attachments", kind: file, required: never, arUntranslated: true, matrixKey: "attachments"},
			},
		},
		{
			key: crmCallLogTypeKey, name: "Call log", nameAr: "سجل مكالمة", icon: "phone",
			prefix: "CALL", pattern: "CALL-NNNNN",
			capabilities: `[{"key":"tracker_item","config":{}}]`,
			fields: []crmFieldSpec{
				{key: "call_time", label: "Call Date / Time", labelAr: "Call Date / Time", kind: dateTime, required: req, help: "Default: Now (not applied by the engine yet).", arUntranslated: true},
				{key: "direction", label: "Direction", labelAr: "Direction", kind: drop, required: req, config: crmDropdown([2]string{"inbound", "Inbound"}, [2]string{"outbound", "Outbound"}), help: "Default: Outbound (not applied by the engine yet).", arUntranslated: true},
				{key: "contact", label: "Contact", labelAr: "جهة الاتصال", kind: link, required: never, config: crmLinkTo(crmContactTypeKey)},
				{key: "account", label: "Account", labelAr: "الحساب", kind: link, required: never, config: crmLinkTo(crmAccountTypeKey), help: "Default: From Contact (not applied by the engine yet)."},
				{key: "lead", label: "Lead", labelAr: "العميل المحتمل", kind: link, required: never, config: crmLinkTo(crmLeadTypeKey)},
				{key: "opportunity", label: "Opportunity", labelAr: "فرصة البيع", kind: link, required: never, config: crmLinkTo(crmOpportunityTypeKey)},
				{key: "duration_min", label: "Duration (minutes)", labelAr: "Duration (minutes)", kind: num, required: never, arUntranslated: true},
				{key: "outcome", label: "Call Outcome", labelAr: "Call Outcome", kind: drop, required: req, config: crmDropdown([2]string{"connected", "Connected"}, [2]string{"no_answer", "No Answer"}, [2]string{"busy", "Busy"}, [2]string{"callback_required", "Callback Required"}, [2]string{"qualified", "Qualified"}, [2]string{"not_interested", "Not Interested"}, [2]string{"wrong_number", "Wrong Number"}), arUntranslated: true},
				{key: "notes", label: "Notes", labelAr: "ملاحظات", kind: long, required: never},
				{key: "next_action", label: "Next Action", labelAr: "الإجراء التالي", kind: text, required: never},
				{key: "due_date", label: "Follow-up Date", labelAr: "Follow-up Date", kind: dateTime, required: never, help: "Creates a follow-up Task", arUntranslated: true, matrixKey: "followup_date"},
				{key: "assigned_user_id", label: "Logged By", labelAr: "Logged By", kind: user, required: never, provenance: auto, help: "Default: Creator (not applied by the engine yet).", arUntranslated: true, matrixKey: "logged_by"},
			},
		},
		{
			key: crmMeetingTypeKey, name: "Meeting", nameAr: "اجتماع", icon: "calendar",
			prefix: "MTG", pattern: "MTG-NNNNN",
			capabilities: `[{"key":"tracker_item","config":{}},{"key":"due_warning","config":{"days":[1]}}]`,
			fields: []crmFieldSpec{
				{key: "subject_en", label: "Subject", labelAr: "Subject", kind: text, required: req, arUntranslated: true, matrixKey: "subject"},
				{key: "meeting_type", label: "Meeting Type", labelAr: "Meeting Type", kind: drop, required: req, config: crmDropdown([2]string{"meeting", "Meeting"}, [2]string{"demo", "Demo"}, [2]string{"site_visit", "Site Visit"}, [2]string{"presentation", "Presentation"}), help: "Default: Meeting (not applied by the engine yet).", arUntranslated: true},
				{key: "due_date", label: "Start", labelAr: "Start", kind: dateTime, required: req, arUntranslated: true, matrixKey: "start"},
				{key: "end", label: "End", labelAr: "End", kind: dateTime, required: never, arUntranslated: true},
				{key: "location", label: "Location", labelAr: "الموقع", kind: text, required: never},
				{key: "meeting_link", label: "Online Meeting Link", labelAr: "Online Meeting Link", kind: url, required: never, arUntranslated: true},
				{key: "assigned_user_id", label: "Organizer", labelAr: "Organizer", kind: user, required: req, help: "Default: Creator (not applied by the engine yet).", arUntranslated: true, matrixKey: "organizer"},
				{key: "internal_participants", label: "Internal Participants", labelAr: "Internal Participants", kind: multiUser, required: never, arUntranslated: true},
				{key: "external_participants", label: "External Participants", labelAr: "External Participants", kind: multiLink, required: never, config: crmLinkTo(crmContactTypeKey), arUntranslated: true},
				{key: "account", label: "Account", labelAr: "الحساب", kind: link, required: never, config: crmLinkTo(crmAccountTypeKey)},
				{key: "opportunity", label: "Opportunity", labelAr: "فرصة البيع", kind: link, required: never, config: crmLinkTo(crmOpportunityTypeKey)},
				{key: "lead", label: "Lead", labelAr: "العميل المحتمل", kind: link, required: never, config: crmLinkTo(crmLeadTypeKey)},
				{key: "agenda", label: "Agenda", labelAr: "جدول الأعمال", kind: long, required: never},
				{key: "notes", label: "Meeting Notes", labelAr: "Meeting Notes", kind: long, required: never, arUntranslated: true},
				{key: "decisions", label: "Decisions", labelAr: "القرارات", kind: long, required: never},
				{key: "action_items", label: "Action Items", labelAr: "Action Items", kind: long, required: never, help: "Each item can be raised as a Task", arUntranslated: true},
				{key: "followup_date", label: "Follow-up Date", labelAr: "Follow-up Date", kind: dateTime, required: never, arUntranslated: true},
			},
		},
		{
			key: crmCampaignTypeKey, name: "Campaign", nameAr: "حملة", icon: "megaphone",
			prefix: "CMP", pattern: "CMP-YYYY-NNN",
			fields: []crmFieldSpec{
				{key: "subject_en", label: "Campaign Name", labelAr: "Campaign Name", kind: text, required: req, help: "Unique (not enforced by the engine yet).", arUntranslated: true, matrixKey: "name"},
				{key: "campaign_type", label: "Campaign Type", labelAr: "Campaign Type", kind: drop, required: req, config: crmDropdown([2]string{"email", "Email"}, [2]string{"exhibition", "Exhibition"}, [2]string{"webinar", "Webinar"}, [2]string{"digital_marketing", "Digital Marketing"}, [2]string{"social_media", "Social Media"}, [2]string{"partner", "Partner"}, [2]string{"referral", "Referral"}, [2]string{"event", "Event"}, [2]string{"product_launch", "Product Launch"}), arUntranslated: true},
				{key: "start_date", label: "Start Date", labelAr: "تاريخ البداية", kind: date, required: req},
				{key: "due_date", label: "End Date", labelAr: "تاريخ النهاية", kind: date, required: never, matrixKey: "end_date"},
				{key: "assigned_user_id", label: "Owner", labelAr: "المالك", kind: user, required: req, help: "Default: Creator (not applied by the engine yet).", matrixKey: "owner"},
				{key: "source", label: "Source", labelAr: "المصدر", kind: drop, required: never, config: crmFromList("crm_lead_source")},
				{key: "target_segment", label: "Target Segment", labelAr: "Target Segment", kind: drop, required: never, config: crmFromList("crm_customer_segment"), arUntranslated: true},
				{key: "territory", label: "Territory", labelAr: "النطاق", kind: link, required: never, config: crmLinkTo(crmTerritoryTypeKey)},
				{key: "products", label: "Products", labelAr: "Products", kind: multiSel, required: never, config: crmFromList("crm_product"), arUntranslated: true},
				{key: "description", label: "Description", labelAr: "الوصف", kind: long, required: never},
				{key: "budget", label: "Budget", labelAr: "الميزانية", kind: num, required: never, help: "Amount in the record's currency."},
				{key: "actual_cost", label: "Actual Cost", labelAr: "Actual Cost", kind: num, required: never, help: "Amount in the record's currency. Needed for cost per lead and per opportunity", arUntranslated: true},
			},
		},
		{
			key: crmCompetitorTypeKey, name: "Competitor", nameAr: "منافس", icon: "swords",
			prefix: "COMP", pattern: "COMP-NNNN",
			fields: []crmFieldSpec{
				{key: "subject_en", label: "Competitor Name", labelAr: "Competitor Name", kind: text, required: req, help: "Unique (not enforced by the engine yet).", arUntranslated: true, matrixKey: "name"},
				{key: "website", label: "Website", labelAr: "الموقع الإلكتروني", kind: url, required: never},
				{key: "strengths", label: "Strengths", labelAr: "نقاط القوة", kind: long, required: never},
				{key: "weaknesses", label: "Weaknesses", labelAr: "نقاط الضعف", kind: long, required: never},
				{key: "active", label: "Active", labelAr: "نشط", kind: yesno, required: never, help: "Default: Yes (not applied by the engine yet)."},
			},
		},
		{
			key: crmTerritoryTypeKey, name: "Territory", nameAr: "منطقة", icon: "map-pin",
			prefix: "TERR", pattern: "TERR-NNNN",
			fields: []crmFieldSpec{
				{key: "subject_en", label: "Territory Name", labelAr: "Territory Name", kind: text, required: req, help: "Unique (not enforced by the engine yet).", arUntranslated: true, matrixKey: "name"},
				{key: "parent", label: "Parent Territory", labelAr: "Parent Territory", kind: link, required: never, config: crmLinkTo(crmTerritoryTypeKey), arUntranslated: true},
				{key: "assigned_user_id", label: "Territory Manager", labelAr: "Territory Manager", kind: user, required: never, arUntranslated: true, matrixKey: "manager"},
				{key: "country", label: "Country", labelAr: "الدولة", kind: drop, required: never, config: crmFromList("crm_country"), help: "Default: Saudi Arabia (not applied by the engine yet)."},
				{key: "active", label: "Active", labelAr: "نشط", kind: yesno, required: never, help: "Default: Yes (not applied by the engine yet)."},
			},
		},
		{
			key: crmSalesTeamTypeKey, name: "Sales team", nameAr: "فريق المبيعات", icon: "users-round",
			prefix: "TEAM", pattern: "TEAM-NNNN",
			fields: []crmFieldSpec{
				{key: "subject_en", label: "Team Name", labelAr: "Team Name", kind: text, required: req, help: "Unique (not enforced by the engine yet).", arUntranslated: true, matrixKey: "name"},
				{key: "assigned_user_id", label: "Sales Manager", labelAr: "Sales Manager", kind: user, required: req, arUntranslated: true, matrixKey: "manager"},
				{key: "members", label: "Members", labelAr: "الأعضاء", kind: multiUser, required: never},
				{key: "parent", label: "Parent Team", labelAr: "Parent Team", kind: link, required: never, config: crmLinkTo(crmSalesTeamTypeKey), arUntranslated: true},
				{key: "territories", label: "Territories", labelAr: "Territories", kind: multiLink, required: never, config: crmLinkTo(crmTerritoryTypeKey), arUntranslated: true},
				{key: "active", label: "Active", labelAr: "نشط", kind: yesno, required: never, help: "Default: Yes (not applied by the engine yet)."},
			},
		},
	}
}

func crmSeedType(tx *gorm.DB, spec crmTypeSpec, baseID uuid.UUID) (*models.PlatformRecordType, error) {
	caps := spec.capabilities
	if caps == "" {
		caps = `[]`
	}
	t := models.PlatformRecordType{
		ID:               uuid.New(),
		Key:              spec.key,
		Name:             spec.name,
		NameAr:           spec.nameAr,
		Icon:             spec.icon,
		ParentTypeID:     &baseID,
		IsAbstract:       false,
		ReferenceMode:    models.PlatformReferenceModeOwn,
		ReferencePrefix:  spec.prefix,
		ReferencePattern: spec.pattern,
		Capabilities:     datatypes.JSON(caps),
		IsActive:         true,
		// Plan 1 creates no per-type partition, so every record lives in
		// platform_records_default and the label says so.
		PartitionPending: true,
	}
	if err := tx.Create(&t).Error; err != nil {
		return nil, fmt.Errorf("create record type %q: %w", spec.key, err)
	}
	// Own fields start after the inherited ones so they sort below them on the
	// form; ResolveEffectiveFields keeps an inherited field at the ancestor's
	// slot, so this only orders the type's own.
	for i, f := range spec.fields {
		cfg := f.config
		if cfg == "" {
			cfg = `{}`
		}
		// A single-link field only produces a typed link row if its config
		// names a LINK TYPE. crmLinkTo writes the target record type, which
		// is what the record picker reads; the link type is added here, where
		// the owning type is known, and crmFieldLinkTypes creates it from the
		// same two keys — so the field and its link type cannot drift apart.
		if f.kind == models.PlatformKindLink {
			var err error
			if cfg, err = crmWithFieldLinkType(cfg, spec.key, f.key); err != nil {
				return nil, fmt.Errorf("field %q on %q: %w", f.key, spec.key, err)
			}
		}
		prov := f.provenance
		if prov == "" {
			prov = models.PlatformProvenanceUser
		}
		def := models.PlatformFieldDef{
			ID:             uuid.New(),
			RecordTypeID:   t.ID,
			Key:            f.key,
			Label:          f.label,
			LabelAr:        f.labelAr,
			Kind:           f.kind,
			Config:         datatypes.JSON(cfg),
			Provenance:     prov,
			RequiredMode:   f.required,
			Formula:        f.formula,
			RecomputeOn:    crmJSONOrEmpty(f.recomputeOn),
			SortOrder:      100 + i,
			HelpText:       f.help,
			ArUntranslated: f.arUntranslated,
		}
		if err := tx.Create(&def).Error; err != nil {
			return nil, fmt.Errorf("create field %q on %q: %w", f.key, spec.key, err)
		}
	}
	return &t, nil
}

// ── Typed links ─────────────────────────────────────────────────────────────

// The link types crmSeedLinkTypes declares by hand: relationships the engine
// or a future flow writes, rather than ones a single form field sets. Only
// crm_task_on is named by a field today (crm_task.related_record, which is
// polymorphic), and it is a constant so the field and the link type cannot
// disagree about its spelling.
const crmTaskOnLinkKey = "crm_task_on"

// crmFieldLinkTypeKey is the key of the link type that backs one link FIELD.
//
// One link type per field, never one shared by several: the engine finds a
// field's existing link by (link type, from record), so two fields sharing a
// key would each see the other's link as their own — the second would be
// reported as "already saved and cannot be changed" and could never be set.
func crmFieldLinkTypeKey(typeKey, fieldKey string) string {
	return "crm_f_" + strings.TrimPrefix(typeKey, "crm_") + "_" + fieldKey
}

// crmWithFieldLinkType adds the link type key, and the opt-in that lets the
// field be re-pointed, to a link field's configuration.
//
// `relink` is set for every CRM link field. The engine's default is that a
// field-backed link is fixed once saved, which is right for "the earlier
// decision this one follows" and wrong for every relationship in a CRM: a
// deal moves to another account, a lead is reassigned to another campaign,
// an account changes territory. A CRM that refused those would be unusable.
func crmWithFieldLinkType(cfg, typeKey, fieldKey string) (string, error) {
	var m map[string]any
	if err := json.Unmarshal([]byte(cfg), &m); err != nil {
		return "", fmt.Errorf("config does not parse: %w", err)
	}
	if m == nil {
		m = map[string]any{}
	}
	// A field may name its own link type instead, which is how a POLYMORPHIC
	// link is expressed: crm_task.related_record hangs a task off a lead, an
	// account, a contact or an opportunity, so it has no single target type
	// and reuses the relationship crmSeedLinkTypes already declares for it.
	if named, ok := m["link_type_key"].(string); ok && strings.TrimSpace(named) != "" {
		m["relink"] = true
		out, err := json.Marshal(m)
		if err != nil {
			return "", fmt.Errorf("re-encode config: %w", err)
		}
		return string(out), nil
	}
	if _, ok := m["target_type_key"]; !ok {
		return "", fmt.Errorf("a link field must name either a target_type_key or a link_type_key")
	}
	m["link_type_key"] = crmFieldLinkTypeKey(typeKey, fieldKey)
	m["relink"] = true
	out, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("re-encode config: %w", err)
	}
	return string(out), nil
}

// crmFieldLinkTypeSpec is one generated link type: the relationship a single
// link field stands for.
type crmFieldLinkTypeSpec struct {
	key, label, labelAr string
	sourceTypeKey       string
	targetTypeKey       string
}

// crmFieldLinkTypes derives one link type per single-link field, from the
// field specs themselves. Nothing is hand-written here, so a field added to
// the matrix tomorrow brings its link type with it.
//
// multi_link fields are deliberately excluded: the engine reads a link
// field's value as ONE record id, so a multi-link field backed by a link type
// would fail to save. They stay value-only until the engine can carry a list.
func crmFieldLinkTypes() []crmFieldLinkTypeSpec {
	var out []crmFieldLinkTypeSpec
	for _, spec := range crmTypeSpecs() {
		for _, f := range spec.fields {
			if f.kind != models.PlatformKindLink {
				continue
			}
			var cfg struct {
				TargetTypeKey string `json:"target_type_key"`
				LinkTypeKey   string `json:"link_type_key"`
			}
			if json.Unmarshal([]byte(f.config), &cfg) != nil {
				continue
			}
			// A field that names an existing relationship needs no generated
			// one, and must not create a second type for the same link.
			if strings.TrimSpace(cfg.LinkTypeKey) != "" || cfg.TargetTypeKey == "" {
				continue
			}
			out = append(out, crmFieldLinkTypeSpec{
				key:           crmFieldLinkTypeKey(spec.key, f.key),
				label:         f.label,
				labelAr:       f.labelAr,
				sourceTypeKey: spec.key,
				targetTypeKey: cfg.TargetTypeKey,
			})
		}
	}
	return out
}

// crmSeedLinkTypes creates the relationships between the five types.
//
// These ARE the CRM's structure. The feature list's "Multiple contacts per
// organization", "Parent / child hierarchy" and the Account-to-Deal spine are
// all link types, not foreign keys, which is why an administrator can add
// another relationship later without a migration.
func crmSeedLinkTypes(tx *gorm.DB, ids map[string]uuid.UUID) error {
	links := crmLinkTypeSpecs(ids)
	for i := range links {
		links[i].ID = uuid.New()
		if err := tx.Create(&links[i]).Error; err != nil {
			return fmt.Errorf("create link type %q: %w", links[i].Key, err)
		}
	}
	return nil
}

// crmLinkTypeSpecs is every link type the CRM seeds, declared without a
// database so a test can read the cardinality the seed intends rather than
// parse the source or boot Postgres to find out.
func crmLinkTypeSpecs(ids map[string]uuid.UUID) []models.PlatformLinkType {
	j := func(keys ...string) datatypes.JSON {
		out := "["
		for i, k := range keys {
			if i > 0 {
				out += ","
			}
			out += fmt.Sprintf("%q", ids[k].String())
		}
		return datatypes.JSON(out + "]")
	}
	many := models.PlatformCardinalityMany

	links := []models.PlatformLinkType{
		{
			Key: "crm_account_parent", Label: "Parent account", LabelAr: "الحساب الأصل",
			SourceTypeIDs: j(crmAccountTypeKey), TargetTypeIDs: j(crmAccountTypeKey),
			Cardinality: many,
		},
		{
			Key: "crm_account_contacts", Label: "Contacts", LabelAr: "جهات الاتصال",
			SourceTypeIDs: j(crmAccountTypeKey), TargetTypeIDs: j(crmContactTypeKey),
			Cardinality: many,
		},
		{
			Key: "crm_account_opportunities", Label: "Opportunities", LabelAr: "الفرص",
			SourceTypeIDs: j(crmAccountTypeKey), TargetTypeIDs: j(crmOpportunityTypeKey),
			Cardinality: many,
		},
		{
			Key: "crm_opportunity_contacts", Label: "Opportunity contacts", LabelAr: "جهات اتصال الفرصة",
			SourceTypeIDs: j(crmOpportunityTypeKey), TargetTypeIDs: j(crmContactTypeKey),
			Cardinality: many,
		},
		{
			// Lead conversion writes these three links in one step in MVP 1.
			// They are seeded now so the relationship exists before the
			// conversion code that uses it. FRD §27.
			Key: "crm_lead_converted", Label: "Converted to", LabelAr: "حُوِّل إلى",
			SourceTypeIDs: j(crmLeadTypeKey),
			TargetTypeIDs: j(crmAccountTypeKey, crmContactTypeKey, crmOpportunityTypeKey),
			Cardinality:   many,
		},
		{
			// An activity hangs off anything. These three are what make the
			// timeline on an Account or an Opportunity possible without a
			// table per relationship. FRD §17.
			//
			// ONE, unlike its two siblings below, because this one is named by
			// a field: crm_task.related_record. Cardinality bounds the SOURCE
			// side only — one outgoing link per task — so an account still
			// carries as many tasks as it likes, and the timeline is unaffected.
			// A task with two of these would be a task about two things, and
			// the engine finds a field's link by (link type, record) and takes
			// the oldest: the second row would be invisible to the field that
			// is supposed to own it.
			Key: crmTaskOnLinkKey, Label: "Task on", LabelAr: "مهمة على",
			SourceTypeIDs: j(crmTaskTypeKey),
			TargetTypeIDs: j(crmLeadTypeKey, crmAccountTypeKey, crmContactTypeKey, crmOpportunityTypeKey),
			Cardinality:   models.PlatformCardinalityOne,
		},
		{
			Key: "crm_call_on", Label: "Call on", LabelAr: "مكالمة على",
			SourceTypeIDs: j(crmCallLogTypeKey),
			TargetTypeIDs: j(crmLeadTypeKey, crmAccountTypeKey, crmContactTypeKey, crmOpportunityTypeKey),
			Cardinality:   many,
		},
		{
			Key: "crm_meeting_on", Label: "Meeting on", LabelAr: "اجتماع على",
			SourceTypeIDs: j(crmMeetingTypeKey),
			TargetTypeIDs: j(crmLeadTypeKey, crmAccountTypeKey, crmContactTypeKey, crmOpportunityTypeKey),
			Cardinality:   many,
		},
		{
			// A territory is a tree, and a sales team hangs off its parent
			// team: FRD §37 reads the chain to decide what a manager sees.
			Key: "crm_territory_parent", Label: "Parent territory", LabelAr: "النطاق الأصل",
			SourceTypeIDs: j(crmTerritoryTypeKey), TargetTypeIDs: j(crmTerritoryTypeKey),
			Cardinality: many,
		},
		{
			Key: "crm_team_parent", Label: "Parent team", LabelAr: "الفريق الأصل",
			SourceTypeIDs: j(crmSalesTeamTypeKey), TargetTypeIDs: j(crmSalesTeamTypeKey),
			Cardinality: many,
		},
	}
	// One more per link FIELD. Most of the ones above are relationships the
	// engine writes for itself — lead conversion, the activity timeline,
	// hierarchy — with crm_task_on the exception that a field also names;
	// these are the ones a user sets by picking a record in a form.
	// Cardinality is one: a field holds one target, and the engine counts
	// outgoing links of the type to enforce it.
	for _, fl := range crmFieldLinkTypes() {
		links = append(links, models.PlatformLinkType{
			Key: fl.key, Label: fl.label, LabelAr: fl.labelAr,
			SourceTypeIDs: j(fl.sourceTypeKey), TargetTypeIDs: j(fl.targetTypeKey),
			Cardinality: models.PlatformCardinalityOne,
		})
	}
	return links
}

// ── Roles ───────────────────────────────────────────────────────────────────

// crmRoles are the roles the CRM transitions bind to. A struct rather than
// three return values, because they are all models.Role and a swapped pair at
// a call site would compile and quietly widen who may approve a discount.
type crmRoles struct {
	admin        models.Role
	sales        models.Role
	salesManager models.Role
}

// crmSeedRoles returns those roles, creating the two CRM ones if they are not
// there.
//
// A transition with an EMPTY AllowedRoles is NOT restricted — the transition
// service reads empty as "no restriction" — so leaving this out would let any
// authenticated user close a deal or disqualify a lead. The roles are looked
// up rather than assumed, and a missing admin role aborts the whole seed
// rather than seeding transitions nobody is bound to.
//
// SALES MANAGER EXISTS FOR SEPARATION OF DUTIES. Discount approval is the one
// move a salesperson must not make on their own deal: binding it to the sales
// role would let the person asking for the discount grant it, which is not an
// approval, it is a field with extra steps. The engine would have sealed a
// stamp on it and the audit trail would have looked correct.
func crmSeedRoles(tx *gorm.DB) (crmRoles, error) {
	var out crmRoles
	if err := tx.Where("code = ?", "admin").First(&out.admin).Error; err != nil {
		return out, fmt.Errorf("role \"admin\" is required by the CRM workflow transitions and was not found; the CRM seed must run after the role block of Seed: %w", err)
	}
	for _, r := range []struct {
		code, name, nameAr, description string
		into                            *models.Role
	}{
		{crmSalesRoleCode, "CRM Sales", "مبيعات",
			"Works leads, accounts, contacts and deals in the CRM.", &out.sales},
		{crmSalesManagerRoleCode, "CRM Sales Manager", "مدير المبيعات",
			"Approves discounts and other moves a salesperson may not make on their own deal.", &out.salesManager},
	} {
		err := tx.Where("code = ?", r.code).First(r.into).Error
		if err == nil {
			continue
		}
		if err != gorm.ErrRecordNotFound {
			return out, fmt.Errorf("find role %q: %w", r.code, err)
		}
		*r.into = models.Role{
			ID:          uuid.New(),
			Name:        r.name,
			NameAr:      r.nameAr,
			Code:        r.code,
			Description: r.description,
			IsActive:    true,
		}
		if err := tx.Create(r.into).Error; err != nil {
			return out, fmt.Errorf("create role %q: %w", r.code, err)
		}
	}
	return out, nil
}

// ── Workflows ───────────────────────────────────────────────────────────────

type crmStateSpec struct {
	code, name, nameAr, stateType, color string
}

// crmTransitionSpec is one move. requiredFields are the engine's STAGE GATES:
// a field the actor must fill to make the move, which is the feature list's
// "Stage gates (required fields per stage)" and "Win / loss reasons" rows, and
// is configuration rather than a validation rule somebody wrote in Go.
type crmTransitionSpec struct {
	code, name, nameAr, from, to string
	requiredFields               []crmGateSpec
	requireComment               bool
	// approverOnly keeps the sales role OFF this transition, leaving admin and
	// the sales manager. It is set on any move a salesperson must not make on
	// their own deal — discount approval above all, where binding the sales
	// role would let the person asking for the discount grant it.
	approverOnly bool
}

type crmGateSpec struct {
	field, label, labelAr string
}

type crmWorkflowSpec struct {
	typeKey, code, name, nameAr, description string
	states                                   []crmStateSpec
	transitions                              []crmTransitionSpec
}

// crmRestingWorkflow is the workflow for a record type the matrix gives no
// stages: one state, no transitions, nothing for a salesperson to do.
//
// It exists because a record's state is not optional to the engine. Every
// record is created in its type's initial state, and ResolveWorkflowForType
// refuses a type that has no workflow bound to it — so without this an
// Account, a Contact, a Call log, a Competitor, a Territory and a Sales team
// could be configured but never created. Six of the eleven types.
//
// A single state is also the truthful configuration. These records have no
// lifecycle: an account is an account. Inventing stages for them would put
// buttons in front of a salesperson that move nothing.
func crmRestingWorkflow(typeKey, code, name, nameAr string) crmWorkflowSpec {
	return crmWorkflowSpec{
		typeKey: typeKey, code: code, name: name, nameAr: nameAr,
		description: "One state: this record has no stages.",
		states: []crmStateSpec{
			{code: "active", name: "Active", nameAr: "نشط", stateType: "initial", color: "#16294A"},
		},
	}
}

func crmWorkflowSpecs() []crmWorkflowSpec {
	const initial, normal, terminal = "initial", "normal", "terminal"
	return []crmWorkflowSpec{
		crmRestingWorkflow(crmAccountTypeKey, "crm_account", "Account record", "سجل الحساب"),
		crmRestingWorkflow(crmContactTypeKey, "crm_contact", "Contact record", "سجل جهة الاتصال"),
		crmRestingWorkflow(crmCallLogTypeKey, "crm_call_log", "Call log record", "سجل المكالمة"),
		crmRestingWorkflow(crmCompetitorTypeKey, "crm_competitor", "Competitor record", "سجل المنافس"),
		crmRestingWorkflow(crmTerritoryTypeKey, "crm_territory", "Territory record", "سجل النطاق"),
		crmRestingWorkflow(crmSalesTeamTypeKey, "crm_sales_team", "Sales team record", "سجل فريق المبيعات"),
		{
			typeKey: crmLeadTypeKey, code: "crm_lead", name: "Lead lifecycle", nameAr: "دورة حياة العميل المحتمل",
			description: "New to converted, with the qualification answers gated on qualifying.",
			states: []crmStateSpec{
				{code: "new", name: "New", nameAr: "جديد", stateType: initial},
				{code: "assigned", name: "Assigned", nameAr: "مُسند", stateType: normal},
				{code: "contacted", name: "Contacted", nameAr: "تم التواصل", stateType: normal},
				{code: "nurturing", name: "Nurturing", nameAr: "قيد الرعاية", stateType: normal},
				{code: "qualified", name: "Qualified", nameAr: "مؤهل", stateType: normal},
				{code: "converted", name: "Converted", nameAr: "محوّل", stateType: terminal},
				{code: "disqualified", name: "Disqualified", nameAr: "غير مؤهل", stateType: terminal},
				{code: "lost", name: "Lost", nameAr: "مفقود", stateType: terminal},
			},
			transitions: []crmTransitionSpec{
				{code: "assign", name: "Assign", nameAr: "إسناد", from: "new", to: "assigned",
					requiredFields: []crmGateSpec{{field: "assigned_to", label: "Assigned Salesperson", labelAr: "Assigned Salesperson"}}},
				{code: "contact", name: "Mark contacted", nameAr: "تسجيل تواصل", from: "assigned", to: "contacted",
					requiredFields: []crmGateSpec{{field: "due_date", label: "Next Follow-up Date", labelAr: "Next Follow-up Date"}, {field: "next_action", label: "Next Action", labelAr: "الإجراء التالي"}}},
				{code: "nurture", name: "Move to nurturing", nameAr: "نقل إلى الرعاية", from: "contacted", to: "nurturing",
					requiredFields: []crmGateSpec{{field: "due_date", label: "Next Follow-up Date", labelAr: "Next Follow-up Date"}, {field: "next_action", label: "Next Action", labelAr: "الإجراء التالي"}}},
				{code: "qualify", name: "Qualify", nameAr: "تأهيل", from: "contacted", to: "qualified",
					requiredFields: []crmGateSpec{{field: "q_need", label: "Need", labelAr: "Need"}, {field: "q_budget", label: "Budget", labelAr: "الميزانية"}, {field: "q_authority", label: "Authority", labelAr: "Authority"}, {field: "q_timeline", label: "Timeline", labelAr: "Timeline"}, {field: "q_fit", label: "Fit", labelAr: "Fit"}, {field: "q_requirement", label: "Requirement Clarity", labelAr: "Requirement Clarity"}, {field: "requirement", label: "Requirement", labelAr: "المتطلب"}}},
				{code: "qualify_nurtured", name: "Qualify", nameAr: "تأهيل", from: "nurturing", to: "qualified",
					requiredFields: []crmGateSpec{{field: "q_need", label: "Need", labelAr: "Need"}, {field: "q_budget", label: "Budget", labelAr: "الميزانية"}, {field: "q_authority", label: "Authority", labelAr: "Authority"}, {field: "q_timeline", label: "Timeline", labelAr: "Timeline"}, {field: "q_fit", label: "Fit", labelAr: "Fit"}, {field: "q_requirement", label: "Requirement Clarity", labelAr: "Requirement Clarity"}, {field: "requirement", label: "Requirement", labelAr: "المتطلب"}}},
				{code: "convert", name: "Convert", nameAr: "تحويل", from: "qualified", to: "converted",
					requiredFields: []crmGateSpec{{field: "opportunity", label: "Converted Opportunity", labelAr: "Converted Opportunity"}, {field: "contact", label: "Converted Contact", labelAr: "Converted Contact"}}},
				{code: "disqualify", name: "Disqualify", nameAr: "استبعاد", from: "contacted", to: "disqualified", requireComment: true,
					requiredFields: []crmGateSpec{{field: "disqualify_reason", label: "Disqualification Reason", labelAr: "Disqualification Reason"}}},
				{code: "disqualify_early", name: "Disqualify", nameAr: "استبعاد", from: "assigned", to: "disqualified", requireComment: true,
					requiredFields: []crmGateSpec{{field: "disqualify_reason", label: "Disqualification Reason", labelAr: "Disqualification Reason"}}},
				{code: "lose", name: "Mark lost", nameAr: "تسجيل كمفقود", from: "nurturing", to: "lost", requireComment: true,
					requiredFields: []crmGateSpec{{field: "lost_reason", label: "Lost Reason", labelAr: "Lost Reason"}}},
			},
		},
		{
			typeKey: crmOpportunityTypeKey, code: "crm_opportunity", name: "Sales pipeline", nameAr: "مسار المبيعات",
			description: "New opportunity to won or lost, with commercial approval between negotiation and commitment.",
			states: []crmStateSpec{
				{code: "new_opportunity", name: "New opportunity", nameAr: "فرصة جديدة", stateType: initial},
				{code: "discovery", name: "Discovery", nameAr: "الاستكشاف", stateType: normal},
				{code: "negotiation", name: "Negotiation", nameAr: "التفاوض", stateType: normal},
				{code: "commercial_approval", name: "Commercial approval", nameAr: "الاعتماد التجاري", stateType: normal},
				{code: "verbal_commitment", name: "Verbal commitment", nameAr: "التزام مبدئي", stateType: normal},
				{code: "won", name: "Won", nameAr: "مكسوبة", stateType: terminal},
				{code: "lost", name: "Lost", nameAr: "مفقودة", stateType: terminal},
			},
			transitions: []crmTransitionSpec{
				{code: "start_discovery", name: "Start discovery", nameAr: "بدء الاستكشاف", from: "new_opportunity", to: "discovery",
					requiredFields: []crmGateSpec{{field: "primary_contact", label: "Primary Contact", labelAr: "Primary Contact"}, {field: "estimated_value", label: "Estimated Value", labelAr: "Estimated Value"}, {field: "due_date", label: "Expected Closing Date", labelAr: "Expected Closing Date"}, {field: "requirement", label: "Requirement", labelAr: "المتطلب"}}},
				{code: "negotiate", name: "Move to negotiation", nameAr: "الانتقال للتفاوض", from: "discovery", to: "negotiation",
					requiredFields: []crmGateSpec{{field: "expected_value", label: "Expected Value", labelAr: "Expected Value"}, {field: "next_action", label: "Next Action", labelAr: "الإجراء التالي"}, {field: "decision_maker", label: "Decision Maker", labelAr: "Decision Maker"}, {field: "competitors", label: "Competitors", labelAr: "المنافسون"}}},
				{code: "request_approval", name: "Send for commercial approval", nameAr: "إرسال للاعتماد التجاري", from: "negotiation", to: "commercial_approval",
					requiredFields: []crmGateSpec{{field: "discount_pct", label: "Discount %", labelAr: "Discount %"}}},
				{code: "approve_discount", name: "Approve the discount", nameAr: "اعتماد الخصم", from: "commercial_approval", to: "verbal_commitment", requireComment: true, approverOnly: true},
				{code: "reject_discount", name: "Reject the discount", nameAr: "رفض الخصم", from: "commercial_approval", to: "negotiation", requireComment: true, approverOnly: true},
				{code: "commit", name: "Record verbal commitment", nameAr: "تسجيل التزام مبدئي", from: "negotiation", to: "verbal_commitment"},
				{code: "win", name: "Mark won", nameAr: "تسجيل كمكسوبة", from: "verbal_commitment", to: "won",
					requiredFields: []crmGateSpec{{field: "final_value", label: "Final Value", labelAr: "Final Value"}, {field: "win_reason", label: "Winning Reason", labelAr: "Winning Reason"}, {field: "expected_order_date", label: "Expected Order Date", labelAr: "Expected Order Date"}}},
				{code: "lose", name: "Mark lost", nameAr: "تسجيل كمفقودة", from: "negotiation", to: "lost",
					requiredFields: []crmGateSpec{{field: "lost_reason", label: "Lost Reason", labelAr: "Lost Reason"}, {field: "lost_remarks", label: "Lost Remarks", labelAr: "Lost Remarks"}}},
				{code: "lose_early", name: "Mark lost", nameAr: "تسجيل كمفقودة", from: "discovery", to: "lost",
					requiredFields: []crmGateSpec{{field: "lost_reason", label: "Lost Reason", labelAr: "Lost Reason"}, {field: "lost_remarks", label: "Lost Remarks", labelAr: "Lost Remarks"}}},
			},
		},
		{
			typeKey: crmTaskTypeKey, code: "crm_task", name: "Task status", nameAr: "حالة المهمة",
			description: "Open to done, with an outcome required to complete.",
			states: []crmStateSpec{
				{code: "open", name: "Open", nameAr: "مفتوحة", stateType: initial},
				{code: "in_progress", name: "In progress", nameAr: "قيد التنفيذ", stateType: normal},
				{code: "completed", name: "Completed", nameAr: "منجزة", stateType: terminal},
				{code: "cancelled", name: "Cancelled", nameAr: "ملغاة", stateType: terminal},
			},
			transitions: []crmTransitionSpec{
				{code: "start", name: "Start", nameAr: "بدء", from: "open", to: "in_progress"},
				{code: "complete", name: "Complete", nameAr: "إنجاز", from: "in_progress", to: "completed",
					requiredFields: []crmGateSpec{{field: "outcome", label: "Outcome", labelAr: "Outcome"}}},
				{code: "complete_direct", name: "Complete", nameAr: "إنجاز", from: "open", to: "completed",
					requiredFields: []crmGateSpec{{field: "outcome", label: "Outcome", labelAr: "Outcome"}}},
				{code: "cancel", name: "Cancel", nameAr: "إلغاء", from: "open", to: "cancelled", requireComment: true},
			},
		},
		{
			typeKey: crmMeetingTypeKey, code: "crm_meeting", name: "Meeting status", nameAr: "حالة الاجتماع",
			description: "Scheduled to completed, with notes required to complete.",
			states: []crmStateSpec{
				{code: "scheduled", name: "Scheduled", nameAr: "مجدول", stateType: initial},
				{code: "completed", name: "Completed", nameAr: "منعقد", stateType: terminal},
				{code: "cancelled", name: "Cancelled", nameAr: "ملغى", stateType: terminal},
			},
			transitions: []crmTransitionSpec{
				{code: "complete", name: "Record as held", nameAr: "تسجيل الانعقاد", from: "scheduled", to: "completed",
					requiredFields: []crmGateSpec{{field: "notes", label: "Meeting Notes", labelAr: "Meeting Notes"}}},
				{code: "cancel", name: "Cancel", nameAr: "إلغاء", from: "scheduled", to: "cancelled", requireComment: true},
			},
		},
		{
			typeKey: crmCampaignTypeKey, code: "crm_campaign", name: "Campaign status", nameAr: "حالة الحملة",
			description: "Planned to completed.",
			states: []crmStateSpec{
				{code: "planned", name: "Planned", nameAr: "مخططة", stateType: initial},
				{code: "active", name: "Active", nameAr: "جارية", stateType: normal},
				{code: "completed", name: "Completed", nameAr: "منتهية", stateType: terminal},
				{code: "cancelled", name: "Cancelled", nameAr: "ملغاة", stateType: terminal},
			},
			transitions: []crmTransitionSpec{
				{code: "launch", name: "Launch", nameAr: "إطلاق", from: "planned", to: "active"},
				{code: "complete", name: "Close", nameAr: "إغلاق", from: "active", to: "completed"},
				{code: "cancel", name: "Cancel", nameAr: "إلغاء", from: "planned", to: "cancelled", requireComment: true},
			},
		},
	}
}

func crmSeedWorkflow(tx *gorm.DB, spec crmWorkflowSpec, ids map[string]uuid.UUID, roles crmRoles) error {
	typeID, ok := ids[spec.typeKey]
	if !ok {
		return fmt.Errorf("workflow %q names record type %q, which was not seeded", spec.code, spec.typeKey)
	}
	wf := models.Workflow{
		ID:           uuid.New(),
		Name:         spec.name,
		NameAr:       spec.nameAr,
		Code:         spec.code,
		Description:  spec.description,
		RecordType:   "platform",
		RecordTypeID: &typeID,
		IsActive:     true,
		IsDefault:    false,
	}
	if err := tx.Create(&wf).Error; err != nil {
		return fmt.Errorf("create workflow %q: %w", spec.code, err)
	}

	stateIDs := map[string]uuid.UUID{}
	for i, st := range spec.states {
		row := models.WorkflowState{
			ID: uuid.New(), WorkflowID: wf.ID,
			Name: st.name, NameAr: st.nameAr, Code: st.code,
			StateType: st.stateType, Color: st.color, SortOrder: i + 1,
			PositionX: 100 + i*220, PositionY: 200, IsActive: true,
		}
		if err := tx.Create(&row).Error; err != nil {
			return fmt.Errorf("create state %q of workflow %q: %w", st.code, spec.code, err)
		}
		stateIDs[st.code] = row.ID
	}

	for i, tr := range spec.transitions {
		from, ok := stateIDs[tr.from]
		if !ok {
			return fmt.Errorf("transition %q of workflow %q leaves state %q, which it does not declare", tr.code, spec.code, tr.from)
		}
		to, ok := stateIDs[tr.to]
		if !ok {
			return fmt.Errorf("transition %q of workflow %q enters state %q, which it does not declare", tr.code, spec.code, tr.to)
		}
		// Separation of duties: an approver-only move leaves the sales role
		// off, so the salesperson on the deal cannot make it.
		allowed := []models.Role{roles.admin, roles.salesManager, roles.sales}
		if tr.approverOnly {
			allowed = []models.Role{roles.admin, roles.salesManager}
		}
		row := models.WorkflowTransition{
			ID: uuid.New(), WorkflowID: wf.ID,
			Name: tr.name, NameAr: tr.nameAr, Code: tr.code,
			FromStateID: from, ToStateID: to,
			IsActive: true, SortOrder: i + 1,
			AllowedRoles: allowed,
		}
		if err := tx.Create(&row).Error; err != nil {
			return fmt.Errorf("create transition %q of workflow %q: %w", tr.code, spec.code, err)
		}
		if tr.requireComment {
			mandatory := true
			req := models.TransitionRequirement{
				ID: uuid.New(), TransitionID: row.ID,
				RequirementType: "comment",
				IsMandatory:     &mandatory,
				ErrorMessage:    "A note is required before this move.",
			}
			if err := tx.Create(&req).Error; err != nil {
				return fmt.Errorf("create the comment requirement of transition %q: %w", tr.code, err)
			}
		}
		for gi, g := range tr.requiredFields {
			fc := models.TransitionFieldChange{
				ID: uuid.New(), TransitionID: row.ID,
				FieldName: g.field, Label: g.label, LabelAr: g.labelAr,
				IsRequired: true, SortOrder: gi + 1,
			}
			if err := tx.Create(&fc).Error; err != nil {
				return fmt.Errorf("create the %q gate of transition %q: %w", g.field, tr.code, err)
			}
		}
	}

	// Keep the type's own WorkflowID in step with the binding, so the designer
	// shows the same workflow the engine resolves.
	if err := tx.Model(&models.PlatformRecordType{}).Where("id = ?", typeID).
		Update("workflow_id", wf.ID).Error; err != nil {
		return fmt.Errorf("bind workflow %q to record type %q: %w", spec.code, spec.typeKey, err)
	}
	return nil
}

// crmBrandDefaultSettingsWhenEnabled puts FoxCRM's own name, logo and colours
// on the branding row of a CRM deployment.
//
// The frontend's SettingsContext writes settings.primary_color straight into
// the --primary CSS variable, so whatever sits in this row beats the palette
// compiled into index.css. Shipped unchanged, that row says Automax, serves
// /epm-logo.png and paints the app #2563eb blue — on a FoxCRM install the fox
// never appears and the orange never lands.
//
// Three cases, in order:
//   - no row yet: create one. The row is otherwise created lazily by
//     settingsRepository.GetOrCreate on the first request, so seeding it here
//     is what keeps a fresh CRM install from flashing Automax branding at the
//     first person to open it.
//   - a row still holding the shipped Automax defaults: rewrite the branding
//     columns. This is what re-brands a database seeded before this existed.
//   - anything else: leave it alone. Once an administrator has set their own
//     branding it is theirs, and this never touches it again.
//
// Runs every boot rather than once behind a seed step, because on the first
// boot of an empty database there may be no row to brand yet.
func crmBrandDefaultSettingsWhenEnabled(db *gorm.DB, crmEnabled bool) {
	if !crmEnabled {
		return
	}
	if err := db.Transaction(crmBrandDefaultSettingsTx); err != nil {
		log.Printf("Warning: could not apply FoxCRM branding to the settings row: %v", err)
	}
}

// The branding FoxCRM ships with. primary_color is the logo's orange darkened
// to 42% lightness: the logo's own #ED411D reaches only 3.9:1 against white
// type and fails WCAG AA, while this reaches 5.5:1. The exact logo orange is
// kept as the accent, where it sits behind text rather than under it, and the
// logo's navy is the secondary.
const (
	crmBrandAppName        = "FoxCRM"
	crmBrandLogoURL        = "/foxcrm.png"
	crmBrandLogoSmallURL   = "/foxcrm-mark.png"
	crmBrandFaviconURL     = "/foxcrm-32.png"
	crmBrandLogoAltText    = "FoxCRM"
	crmBrandPrimaryColor   = "#C62E10"
	crmBrandSecondaryColor = "#0B1E3C"
	crmBrandAccentColor    = "#ED411D"
)

func crmBrandDefaultSettingsTx(tx *gorm.DB) error {
	var existing models.Settings
	err := tx.First(&existing).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("read settings: %w", err)
	}

	branding := map[string]any{
		"app_name":             crmBrandAppName,
		"app_tagline":          "Leads, accounts and opportunities in one place",
		"app_description":      "Track every lead from first contact to closed business, and keep the account, the contacts and the work against them together.",
		"logo_url":             crmBrandLogoURL,
		"logo_small_url":       crmBrandLogoSmallURL,
		"favicon_url":          crmBrandFaviconURL,
		"logo_alt_text":        crmBrandLogoAltText,
		"primary_color":        crmBrandPrimaryColor,
		"secondary_color":      crmBrandSecondaryColor,
		"accent_color":         crmBrandAccentColor,
		"copyright_text":       "FoxCRM. All rights reserved.",
		"feature1_title":       "One pipeline",
		"feature1_description": "Every opportunity by stage, value and expected close, with the approvals the discount needs.",
		"feature2_title":       "The whole account",
		"feature2_description": "Accounts, their contacts, and the calls, meetings and tasks against them in one record.",
		"feature3_title":       "Fields you control",
		"feature3_description": "Add fields, stages and gates to any record type without a release.",
	}

	if errors.Is(err, gorm.ErrRecordNotFound) {
		row := models.Settings{
			ID:                 uuid.New(),
			DateFormat:         "YYYY-MM-DD",
			TimeFormat:         "HH:mm:ss",
			DefaultLanguage:    "en",
			TotpEnabled:        false,
			ShowForgotPassword: true,
		}
		if err := tx.Create(&row).Error; err != nil {
			return fmt.Errorf("create settings: %w", err)
		}
		if err := tx.Model(&models.Settings{}).Where("id = ?", row.ID).Updates(branding).Error; err != nil {
			return fmt.Errorf("brand new settings: %w", err)
		}
		log.Println("CRM seed: branding set to FoxCRM")
		return nil
	}

	// Only the shipped Automax defaults are ours to replace.
	if existing.AppName != "Automax" || existing.LogoURL != "/epm-logo.png" {
		return nil
	}
	if err := tx.Model(&models.Settings{}).Where("id = ?", existing.ID).Updates(branding).Error; err != nil {
		return fmt.Errorf("rebrand settings: %w", err)
	}
	log.Println("CRM seed: replaced the default Automax branding with FoxCRM")
	return nil
}
