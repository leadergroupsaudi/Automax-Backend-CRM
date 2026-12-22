package database

import (
	"fmt"
	"log"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// The CRM MVP 0 configuration: Lead, Account, Contact, Deal and Task as record
// types on the platform engine, with their fields, typed links and workflows.
//
// EVERY LINE OF THIS FILE IS CONFIGURATION, NOT SCHEMA. Nothing here adds a
// database column or a migration: the five types are rows in
// platform_record_types, their fields are rows in platform_field_defs, and
// their values live in the platform_records values jsonb. That is the whole
// claim the CRM proposal rests on, and it is why an administrator can reshape
// any of this in the visual type designer afterwards without a release.
//
// WHY A SEED AND NOT THE DESIGNER. The designer is how a CLIENT changes their
// own configuration. It is not how a PRODUCT ships a baseline: a type built by
// hand lives in one database, cannot be reproduced on the next install, and
// cannot be covered by a test. This file is the baseline; the designer is what
// happens to it afterwards.
//
// The field set is taken from the CRM 2.0 feature list's 41 MVP 0 rows, every
// one of which is marked "Automax config". Where that list names a field it is
// used verbatim: account type prospect/customer/partner, contact role
// decision-maker/influencer, preferred channel, parent/child accounts through
// typed links, deal value/close date/probability, deal type
// new/upsell/cross-sell/renewal, competitor, a win/loss reason required on the
// closing transition, and a disqualify reason required to disqualify a lead.
//
// ASSUMPTION, STATED BECAUSE IT IS NOT YET CHECKED. The CRM 1.0 estate has to
// land in these objects one day, and the proposal is explicit that designing
// Account and Deal without a 1.0 data sample in front of you is how migration
// becomes impossible later. No such sample was available when this was
// written. The shape below follows the feature list; it should be held against
// real 1.0 data before MVP 1 commits to it.

const (
	crmSeedStepKey = "crm_mvp0_types"

	crmBaseTypeKey    = "crm_base"
	crmLeadTypeKey    = "crm_lead"
	crmAccountTypeKey = "crm_account"
	crmContactTypeKey = "crm_contact"
	crmDealTypeKey    = "crm_deal"
	crmTaskTypeKey    = "crm_task"

	crmSalesRoleCode        = "crm_sales"
	crmSalesManagerRoleCode = "crm_sales_manager"
)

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
	log.Printf("CRM seed applied: %s, %s, %s, %s and %s record types",
		crmLeadTypeKey, crmAccountTypeKey, crmContactTypeKey, crmDealTypeKey, crmTaskTypeKey)
}

func crmSeedTx(tx *gorm.DB) error {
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
		ReferencePattern: "CRM-YYYY-NNNN",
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
	config                    string // JSON; empty means {}
	help                      string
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

func crmTypeSpecs() []crmTypeSpec {
	req := models.PlatformRequiredAlways
	never := models.PlatformRequiredNever
	text, long := models.PlatformKindText, models.PlatformKindLongText
	drop, num := models.PlatformKindDropdown, models.PlatformKindNumber
	pct, date := models.PlatformKindPercent, models.PlatformKindDate
	email, phone, url := models.PlatformKindEmail, models.PlatformKindPhone, models.PlatformKindURL

	return []crmTypeSpec{
		{
			key: crmLeadTypeKey, name: "Lead", nameAr: "عميل محتمل", icon: "user-plus",
			prefix: "LEAD", pattern: "LEAD-YYYY-NNNN",
			fields: []crmFieldSpec{
				{key: "company_name", label: "Company", labelAr: "الشركة", kind: text, required: req},
				{key: "contact_name", label: "Contact name", labelAr: "اسم جهة الاتصال", kind: text, required: req},
				{key: "job_title", label: "Job title", labelAr: "المسمى الوظيفي", kind: text, required: never},
				{key: "mobile", label: "Mobile", labelAr: "الجوال", kind: phone, required: req},
				{key: "email", label: "Email", labelAr: "البريد الإلكتروني", kind: email, required: never},
				{key: "lead_source", label: "Lead source", labelAr: "مصدر العميل المحتمل", kind: drop, required: req,
					config: crmDropdown(
						[2]string{"web_form", "Web form"}, [2]string{"inbound_call", "Inbound call"},
						[2]string{"whatsapp", "WhatsApp"}, [2]string{"email", "Email"},
						[2]string{"campaign", "Campaign"}, [2]string{"referral", "Referral"},
						[2]string{"event", "Event"}, [2]string{"partner", "Partner"},
						[2]string{"other", "Other"}),
					help: "Where the lead came from. UTM capture lands on this field in MVP 2."},
				{key: "industry", label: "Industry", labelAr: "القطاع", kind: text, required: never},
				{key: "estimated_value", label: "Estimated value", labelAr: "القيمة التقديرية", kind: num, required: never},
				// Required on the DISQUALIFY transition, not on the form: the
				// feature list's "disqualify reason required" row. A field
				// required at a state is the engine's stage gate, and the
				// transition declares it, so it is `never` here.
				{key: "disqualify_reason", label: "Disqualify reason", labelAr: "سبب الاستبعاد", kind: long, required: never},
				{key: "notes", label: "Notes", labelAr: "ملاحظات", kind: long, required: never},
			},
		},
		{
			key: crmAccountTypeKey, name: "Account", nameAr: "حساب", icon: "building-2",
			prefix: "ACC", pattern: "ACC-YYYY-NNNN",
			fields: []crmFieldSpec{
				{key: "account_type", label: "Account type", labelAr: "نوع الحساب", kind: drop, required: req,
					config: crmDropdown(
						[2]string{"prospect", "Prospect"}, [2]string{"customer", "Customer"},
						[2]string{"partner", "Partner"}),
					help: "Aligned to the FoxERP Customer master; the integration reads this field."},
				{key: "industry", label: "Industry", labelAr: "القطاع", kind: text, required: never},
				{key: "website", label: "Website", labelAr: "الموقع الإلكتروني", kind: url, required: never},
				{key: "main_phone", label: "Main phone", labelAr: "الهاتف الرئيسي", kind: phone, required: never},
				{key: "main_email", label: "Main email", labelAr: "البريد الرئيسي", kind: email, required: never},
				{key: "tax_number", label: "VAT number", labelAr: "الرقم الضريبي", kind: text, required: never},
				{key: "city", label: "City", labelAr: "المدينة", kind: text, required: never},
				{key: "billing_address", label: "Billing address", labelAr: "عنوان الفوترة", kind: long, required: never},
			},
		},
		{
			key: crmContactTypeKey, name: "Contact", nameAr: "جهة اتصال", icon: "user",
			prefix: "CON", pattern: "CON-YYYY-NNNN",
			fields: []crmFieldSpec{
				{key: "job_title", label: "Job title", labelAr: "المسمى الوظيفي", kind: text, required: never},
				{key: "contact_role", label: "Role in the deal", labelAr: "الدور في الصفقة", kind: drop, required: never,
					config: crmDropdown(
						[2]string{"decision_maker", "Decision maker"}, [2]string{"influencer", "Influencer"},
						[2]string{"economic_buyer", "Economic buyer"}, [2]string{"technical_buyer", "Technical buyer"},
						[2]string{"gatekeeper", "Gatekeeper"}, [2]string{"user", "End user"})},
				{key: "preferred_channel", label: "Preferred channel", labelAr: "قناة التواصل المفضلة", kind: drop, required: never,
					config: crmDropdown(
						[2]string{"phone", "Phone"}, [2]string{"whatsapp", "WhatsApp"},
						[2]string{"email", "Email"}, [2]string{"sms", "SMS"}),
					help: "Read by the Cintrix omnichannel router from MVP 1."},
				{key: "mobile", label: "Mobile", labelAr: "الجوال", kind: phone, required: req},
				{key: "email", label: "Email", labelAr: "البريد الإلكتروني", kind: email, required: never},
				{key: "linkedin", label: "LinkedIn", labelAr: "لينكدإن", kind: url, required: never},
			},
		},
		{
			key: crmDealTypeKey, name: "Deal", nameAr: "صفقة", icon: "handshake",
			prefix: "DEAL", pattern: "DEAL-YYYY-NNNN",
			// The approval capability is what makes discount approval
			// configuration rather than code: it seals a stamp on the named
			// transition, which crmSeedWorkflow creates below. The stamp key
			// is RESERVED by the capability, which is why no field named
			// discount_approval is declared here — the capability declares
			// discount_approval_authority and discount_approval_delegation_note
			// itself, and a field of the reserved key would be removed.
			capabilities: `[` +
				`{"key":"approval","config":{"stamp_key":"discount_approval","transitions":["approve_discount"]}},` +
				`{"key":"due_warning","config":{"days":[3,7]}}]`,
			fields: []crmFieldSpec{
				{key: "deal_value", label: "Deal value", labelAr: "قيمة الصفقة", kind: num, required: req},
				{key: "currency", label: "Currency", labelAr: "العملة", kind: drop, required: never,
					config: crmDropdown([2]string{"SAR", "SAR"}, [2]string{"USD", "USD"}, [2]string{"EUR", "EUR"})},
				{key: "expected_close_date", label: "Expected close date", labelAr: "تاريخ الإغلاق المتوقع", kind: date, required: req},
				{key: "probability", label: "Probability", labelAr: "الاحتمالية", kind: pct, required: never,
					help: "Feeds the weighted pipeline report in MVP 1."},
				{key: "deal_type", label: "Deal type", labelAr: "نوع الصفقة", kind: drop, required: req,
					config: crmDropdown(
						[2]string{"new", "New business"}, [2]string{"upsell", "Upsell"},
						[2]string{"cross_sell", "Cross-sell"}, [2]string{"renewal", "Renewal"})},
				{key: "competitor", label: "Competitor", labelAr: "المنافس", kind: text, required: never},
				{key: "discount_percent", label: "Discount %", labelAr: "نسبة الخصم", kind: pct, required: never},
				{key: "next_step", label: "Next step", labelAr: "الخطوة التالية", kind: text, required: never},
				// Both are gates on the closing transitions, not form fields.
				{key: "win_reason", label: "Win reason", labelAr: "سبب الفوز", kind: long, required: never},
				{key: "loss_reason", label: "Loss reason", labelAr: "سبب الخسارة", kind: long, required: never},
			},
		},
		{
			key: crmTaskTypeKey, name: "Task", nameAr: "مهمة", icon: "check-square",
			prefix: "TASK", pattern: "TASK-YYYY-NNNN",
			capabilities: `[{"key":"due_warning","config":{"days":[1,3]}}]`,
			fields: []crmFieldSpec{
				{key: "task_type", label: "Task type", labelAr: "نوع المهمة", kind: drop, required: req,
					config: crmDropdown(
						[2]string{"call", "Call"}, [2]string{"meeting", "Meeting"},
						[2]string{"email", "Email"}, [2]string{"follow_up", "Follow-up"},
						[2]string{"demo", "Demo"}, [2]string{"other", "Other"})},
				{key: "outcome", label: "Outcome", labelAr: "النتيجة", kind: long, required: never},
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
		def := models.PlatformFieldDef{
			ID:           uuid.New(),
			RecordTypeID: t.ID,
			Key:          f.key,
			Label:        f.label,
			LabelAr:      f.labelAr,
			Kind:         f.kind,
			Config:       datatypes.JSON(cfg),
			Provenance:   models.PlatformProvenanceUser,
			RequiredMode: f.required,
			SortOrder:    100 + i,
			HelpText:     f.help,
		}
		if err := tx.Create(&def).Error; err != nil {
			return nil, fmt.Errorf("create field %q on %q: %w", f.key, spec.key, err)
		}
	}
	return &t, nil
}

// ── Typed links ─────────────────────────────────────────────────────────────

// crmSeedLinkTypes creates the relationships between the five types.
//
// These ARE the CRM's structure. The feature list's "Multiple contacts per
// organization", "Parent / child hierarchy" and the Account-to-Deal spine are
// all link types, not foreign keys, which is why an administrator can add
// another relationship later without a migration.
func crmSeedLinkTypes(tx *gorm.DB, ids map[string]uuid.UUID) error {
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
			Key: "crm_account_deals", Label: "Deals", LabelAr: "الصفقات",
			SourceTypeIDs: j(crmAccountTypeKey), TargetTypeIDs: j(crmDealTypeKey),
			Cardinality: many,
		},
		{
			Key: "crm_deal_contacts", Label: "Deal contacts", LabelAr: "جهات اتصال الصفقة",
			SourceTypeIDs: j(crmDealTypeKey), TargetTypeIDs: j(crmContactTypeKey),
			Cardinality: many,
		},
		{
			// Lead conversion writes these three links in one step in MVP 1.
			// They are seeded now so the relationship exists before the
			// conversion code that uses it.
			Key: "crm_lead_converted", Label: "Converted to", LabelAr: "حُوِّل إلى",
			SourceTypeIDs: j(crmLeadTypeKey),
			TargetTypeIDs: j(crmAccountTypeKey, crmContactTypeKey, crmDealTypeKey),
			Cardinality:   many,
		},
		{
			// A task hangs off anything. This is what makes the activity
			// timeline on an Account or a Deal possible without a table per
			// relationship.
			Key: "crm_task_on", Label: "Task on", LabelAr: "مهمة على",
			SourceTypeIDs: j(crmTaskTypeKey),
			TargetTypeIDs: j(crmLeadTypeKey, crmAccountTypeKey, crmContactTypeKey, crmDealTypeKey),
			Cardinality:   many,
		},
	}
	for i := range links {
		links[i].ID = uuid.New()
		if err := tx.Create(&links[i]).Error; err != nil {
			return fmt.Errorf("create link type %q: %w", links[i].Key, err)
		}
	}
	return nil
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

func crmWorkflowSpecs() []crmWorkflowSpec {
	const initial, normal, terminal = "initial", "normal", "terminal"
	return []crmWorkflowSpec{
		{
			typeKey: crmLeadTypeKey, code: "crm_lead", name: "Lead lifecycle", nameAr: "دورة حياة العميل المحتمل",
			description: "New -> Contacted -> Qualified -> Converted, or Disqualified with a reason.",
			states: []crmStateSpec{
				{"new", "New", "جديد", initial, "#3b82f6"},
				{"contacted", "Contacted", "تم التواصل", normal, "#8b5cf6"},
				{"qualified", "Qualified", "مؤهل", normal, "#22c55e"},
				{"converted", "Converted", "تم التحويل", terminal, "#16a34a"},
				{"disqualified", "Disqualified", "مستبعد", terminal, "#64748b"},
			},
			transitions: []crmTransitionSpec{
				{code: "contact", name: "Mark contacted", nameAr: "تسجيل التواصل", from: "new", to: "contacted"},
				{code: "qualify", name: "Qualify", nameAr: "تأهيل", from: "contacted", to: "qualified"},
				{code: "convert", name: "Convert", nameAr: "تحويل", from: "qualified", to: "converted"},
				// The feature list's "disqualify reason required" row, as a gate.
				{code: "disqualify", name: "Disqualify", nameAr: "استبعاد", from: "new", to: "disqualified",
					requiredFields: []crmGateSpec{{"disqualify_reason", "Why is this lead disqualified?", "سبب استبعاد العميل المحتمل"}}},
				{code: "disqualify_contacted", name: "Disqualify", nameAr: "استبعاد", from: "contacted", to: "disqualified",
					requiredFields: []crmGateSpec{{"disqualify_reason", "Why is this lead disqualified?", "سبب استبعاد العميل المحتمل"}}},
			},
		},
		{
			typeKey: crmDealTypeKey, code: "crm_deal", name: "Deal pipeline", nameAr: "مسار الصفقة",
			description: "Qualification -> Proposal -> Negotiation -> Won or Lost, with a reason required to close either way.",
			states: []crmStateSpec{
				{"qualification", "Qualification", "التأهيل", initial, "#3b82f6"},
				{"proposal", "Proposal", "العرض", normal, "#8b5cf6"},
				{"negotiation", "Negotiation", "التفاوض", normal, "#f59e0b"},
				{"won", "Won", "مكسوبة", terminal, "#16a34a"},
				{"lost", "Lost", "مفقودة", terminal, "#ef4444"},
			},
			transitions: []crmTransitionSpec{
				// Moving to Proposal gates on the numbers being there, which
				// is what stops a pipeline report from being built on blanks.
				{code: "propose", name: "Send proposal", nameAr: "إرسال العرض", from: "qualification", to: "proposal",
					requiredFields: []crmGateSpec{
						{"deal_value", "Deal value", "قيمة الصفقة"},
						{"expected_close_date", "Expected close date", "تاريخ الإغلاق المتوقع"},
					}},
				{code: "negotiate", name: "Move to negotiation", nameAr: "الانتقال للتفاوض", from: "proposal", to: "negotiation"},
				// The approval capability seals its stamp on THIS code; the
				// Deal type's capability config names it.
				{code: "approve_discount", name: "Approve discount", nameAr: "اعتماد الخصم", from: "negotiation", to: "negotiation",
					requiredFields: []crmGateSpec{{"discount_percent", "Discount %", "نسبة الخصم"}},
					requireComment: true, approverOnly: true},
				{code: "win", name: "Mark won", nameAr: "تسجيل الفوز", from: "negotiation", to: "won",
					requiredFields: []crmGateSpec{{"win_reason", "Why was this won?", "سبب الفوز"}}},
				{code: "lose", name: "Mark lost", nameAr: "تسجيل الخسارة", from: "negotiation", to: "lost",
					requiredFields: []crmGateSpec{{"loss_reason", "Why was this lost?", "سبب الخسارة"}}},
				{code: "lose_early", name: "Mark lost", nameAr: "تسجيل الخسارة", from: "proposal", to: "lost",
					requiredFields: []crmGateSpec{{"loss_reason", "Why was this lost?", "سبب الخسارة"}}},
			},
		},
		{
			typeKey: crmTaskTypeKey, code: "crm_task", name: "Task lifecycle", nameAr: "دورة حياة المهمة",
			description: "Open -> In progress -> Done, or Cancelled.",
			states: []crmStateSpec{
				{"open", "Open", "مفتوحة", initial, "#3b82f6"},
				{"in_progress", "In progress", "قيد التنفيذ", normal, "#f59e0b"},
				{"done", "Done", "منجزة", terminal, "#16a34a"},
				{"cancelled", "Cancelled", "ملغاة", terminal, "#64748b"},
			},
			transitions: []crmTransitionSpec{
				{code: "start", name: "Start", nameAr: "بدء", from: "open", to: "in_progress"},
				{code: "complete", name: "Complete", nameAr: "إنجاز", from: "in_progress", to: "done",
					requiredFields: []crmGateSpec{{"outcome", "Outcome", "النتيجة"}}},
				{code: "cancel", name: "Cancel", nameAr: "إلغاء", from: "open", to: "cancelled",
					requireComment: true},
			},
		},
		{
			typeKey: crmAccountTypeKey, code: "crm_account", name: "Account status", nameAr: "حالة الحساب",
			description: "Active -> Inactive.",
			states: []crmStateSpec{
				{"active", "Active", "نشط", initial, "#16a34a"},
				{"inactive", "Inactive", "غير نشط", terminal, "#64748b"},
			},
			transitions: []crmTransitionSpec{
				{code: "deactivate", name: "Deactivate", nameAr: "إلغاء التنشيط", from: "active", to: "inactive",
					requireComment: true},
			},
		},
		{
			typeKey: crmContactTypeKey, code: "crm_contact", name: "Contact status", nameAr: "حالة جهة الاتصال",
			description: "Active -> Left the company.",
			states: []crmStateSpec{
				{"active", "Active", "نشط", initial, "#16a34a"},
				{"left", "Left the company", "غادر الشركة", terminal, "#64748b"},
			},
			transitions: []crmTransitionSpec{
				{code: "mark_left", name: "Mark as left", nameAr: "تسجيل المغادرة", from: "active", to: "left",
					requireComment: true},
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
