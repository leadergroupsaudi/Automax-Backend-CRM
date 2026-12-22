package database

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/automax/backend/internal/models"
)

// These tests read the CRM seed's SPECS, not a database. Everything they check
// is a mistake that compiles: a gate naming a field the type does not have, a
// capability config in the wrong shape, a transition leaving a state nobody
// declared. Each of those seeds cleanly and fails later at runtime, on the
// first user who tries the move.

func crmAllFieldKeys(t *testing.T, spec crmTypeSpec) map[string]bool {
	t.Helper()
	keys := map[string]bool{}
	// Inherited fields are as real as the type's own: a gate may name one.
	for _, f := range crmBaseFieldDefs(models.PlatformRecordType{}.ID) {
		keys[f.Key] = true
	}
	for _, f := range spec.fields {
		keys[f.key] = true
	}
	return keys
}

func TestCRMTypeKeysAndPrefixesAreUnique(t *testing.T) {
	seenKey, seenPrefix := map[string]bool{}, map[string]bool{}
	for _, spec := range crmTypeSpecs() {
		if seenKey[spec.key] {
			t.Errorf("record type key %q is declared twice", spec.key)
		}
		seenKey[spec.key] = true
		if seenPrefix[spec.prefix] {
			t.Errorf("reference prefix %q is used by two types", spec.prefix)
		}
		seenPrefix[spec.prefix] = true
		if spec.prefix == "" || spec.pattern == "" {
			t.Errorf("type %q must have both a reference prefix and a pattern; a type cannot be numbered without one", spec.key)
		}
		if !strings.HasPrefix(spec.pattern, spec.prefix) {
			t.Errorf("type %q: pattern %q does not start with its prefix %q", spec.key, spec.pattern, spec.prefix)
		}
	}
}

func TestCRMFieldConfigIsValidJSON(t *testing.T) {
	for _, spec := range crmTypeSpecs() {
		for _, f := range spec.fields {
			if f.config == "" {
				continue
			}
			if !json.Valid([]byte(f.config)) {
				t.Errorf("type %q field %q: config is not JSON: %s", spec.key, f.key, f.config)
				continue
			}
			if f.kind != models.PlatformKindDropdown && f.kind != models.PlatformKindMultiSelect {
				continue
			}
			// A dropdown draws its choices from EXACTLY ONE place: a fixed
			// list in config.options, or a lookup category named by
			// config.option_source + config.lookup_category_code. Declaring
			// both is the
			// engine's §7.3 conflict, which the form reports as a defect;
			// declaring neither renders an empty picker that reads as
			// "nothing to choose" rather than "this field is broken".
			var cfg struct {
				Options []struct {
					Value string `json:"value"`
					Label string `json:"label"`
				} `json:"options"`
				OptionSource string `json:"option_source"`
				Code         string `json:"lookup_category_code"`
			}
			if err := json.Unmarshal([]byte(f.config), &cfg); err != nil {
				t.Errorf("type %q field %q: config does not parse: %s", spec.key, f.key, f.config)
				continue
			}
			fixed, sourced := len(cfg.Options) > 0, cfg.OptionSource != ""
			switch {
			case fixed && sourced:
				t.Errorf("type %q field %q declares both a fixed list and an option source: %s",
					spec.key, f.key, f.config)
			case !fixed && !sourced:
				t.Errorf("type %q field %q is a dropdown with no usable options: %s",
					spec.key, f.key, f.config)
			case sourced && cfg.Code == "":
				t.Errorf("type %q field %q names an option source but no category code: %s",
					spec.key, f.key, f.config)
			}
			for _, o := range cfg.Options {
				if o.Value == "" || o.Label == "" {
					t.Errorf("type %q field %q has an option with a blank value or label", spec.key, f.key)
				}
			}
		}
	}
}

// Every option source a dropdown names must be a category this seed creates,
// or the field renders the engine's "that list does not exist" notice.
func TestEveryOptionSourceIsSeeded(t *testing.T) {
	seeded := map[string]bool{}
	for _, l := range crmLookupSpecs() {
		seeded[l.code] = true
	}
	for _, spec := range crmTypeSpecs() {
		for _, f := range spec.fields {
			if f.config == "" {
				continue
			}
			var cfg struct {
				OptionSource string `json:"option_source"`
				Code         string `json:"lookup_category_code"`
			}
			if json.Unmarshal([]byte(f.config), &cfg) != nil || cfg.OptionSource == "" {
				continue
			}
			if !seeded[cfg.Code] {
				t.Errorf("type %q field %q draws on lookup category %q, which crmLookupSpecs does not create",
					spec.key, f.key, cfg.Code)
			}
		}
	}
}

// Every link field must point at a record type this seed creates. A link whose
// target_type_key names nothing resolves to no picker at all.
func TestEveryLinkTargetIsSeeded(t *testing.T) {
	seeded := map[string]bool{}
	for _, spec := range crmTypeSpecs() {
		seeded[spec.key] = true
	}
	for _, spec := range crmTypeSpecs() {
		for _, f := range spec.fields {
			if f.config == "" {
				continue
			}
			var cfg struct {
				Target string `json:"target_type_key"`
			}
			if json.Unmarshal([]byte(f.config), &cfg) != nil || cfg.Target == "" {
				continue
			}
			if !seeded[cfg.Target] {
				t.Errorf("type %q field %q links to record type %q, which this seed does not create",
					spec.key, f.key, cfg.Target)
			}
		}
	}
}

func TestCRMCapabilitiesUseTheKeyConfigShape(t *testing.T) {
	for _, spec := range crmTypeSpecs() {
		if spec.capabilities == "" {
			continue
		}
		var entries []struct {
			Key    string          `json:"key"`
			Config json.RawMessage `json:"config"`
		}
		if err := json.Unmarshal([]byte(spec.capabilities), &entries); err != nil {
			t.Errorf("type %q: capabilities are not a [{key,config}] list: %v", spec.key, err)
			continue
		}
		if len(entries) == 0 {
			t.Errorf("type %q declares an empty capability list; leave the field unset instead", spec.key)
		}
		for _, e := range entries {
			if e.Key == "" {
				t.Errorf("type %q enables a capability with no key", spec.key)
			}
			if len(e.Config) == 0 || !json.Valid(e.Config) {
				t.Errorf("type %q capability %q has no valid config", spec.key, e.Key)
			}
		}
	}
}

func TestCRMWorkflowsReferenceDeclaredStatesAndTypes(t *testing.T) {
	types := map[string]crmTypeSpec{}
	for _, spec := range crmTypeSpecs() {
		types[spec.key] = spec
	}
	for _, wf := range crmWorkflowSpecs() {
		spec, ok := types[wf.typeKey]
		if !ok {
			t.Errorf("workflow %q is bound to record type %q, which is not seeded", wf.code, wf.typeKey)
			continue
		}
		states := map[string]bool{}
		initials := 0
		for _, st := range wf.states {
			if states[st.code] {
				t.Errorf("workflow %q declares state %q twice", wf.code, st.code)
			}
			states[st.code] = true
			if st.stateType == "initial" {
				initials++
			}
		}
		if initials != 1 {
			t.Errorf("workflow %q has %d initial states; a record is created into exactly one", wf.code, initials)
		}
		fields := crmAllFieldKeys(t, spec)
		for _, tr := range wf.transitions {
			if !states[tr.from] {
				t.Errorf("workflow %q transition %q leaves state %q, which it does not declare", wf.code, tr.code, tr.from)
			}
			if !states[tr.to] {
				t.Errorf("workflow %q transition %q enters state %q, which it does not declare", wf.code, tr.code, tr.to)
			}
			for _, g := range tr.requiredFields {
				if !fields[g.field] {
					t.Errorf("workflow %q transition %q gates on field %q, which record type %q does not have",
						wf.code, tr.code, g.field, wf.typeKey)
				}
			}
		}
	}
}

// The approval capability stamps the transition CODES its config names. A code
// that no transition carries means the stamp never fires, and nothing reports
// it: discount approval would simply never be recorded.
func TestCRMApprovalCapabilityNamesRealTransitions(t *testing.T) {
	codesByType := map[string]map[string]bool{}
	for _, wf := range crmWorkflowSpecs() {
		if codesByType[wf.typeKey] == nil {
			codesByType[wf.typeKey] = map[string]bool{}
		}
		for _, tr := range wf.transitions {
			codesByType[wf.typeKey][tr.code] = true
		}
	}
	for _, spec := range crmTypeSpecs() {
		if spec.capabilities == "" {
			continue
		}
		var entries []struct {
			Key    string `json:"key"`
			Config struct {
				StampKey    string   `json:"stamp_key"`
				Transitions []string `json:"transitions"`
			} `json:"config"`
		}
		if err := json.Unmarshal([]byte(spec.capabilities), &entries); err != nil {
			t.Fatalf("type %q: %v", spec.key, err)
		}
		for _, e := range entries {
			if e.Key != "approval" {
				continue
			}
			if len(e.Config.Transitions) == 0 {
				t.Errorf("type %q enables approval with no transitions; its config is required", spec.key)
			}
			for _, code := range e.Config.Transitions {
				if !codesByType[spec.key][code] {
					t.Errorf("type %q stamps approval on transition %q, which its workflow does not declare", spec.key, code)
				}
			}
			// The stamp key is reserved: a field of that key would be removed
			// by the capability, so declaring one is always a mistake.
			for _, f := range spec.fields {
				if f.key == e.Config.StampKey {
					t.Errorf("type %q declares field %q, which the approval capability reserves as its stamp key", spec.key, f.key)
				}
			}
		}
	}
}

// A conditional field with no rule makes ValidateRecordValues return a hard
// error, so EVERY save of that type fails. The seed uses only always/never,
// and this keeps it that way.
func TestCRMFieldsAreNeverConditionalWithoutARule(t *testing.T) {
	for _, spec := range crmTypeSpecs() {
		for _, f := range spec.fields {
			if f.required == models.PlatformRequiredConditional {
				t.Errorf("type %q field %q is conditional, but the CRM seed carries no required_rule for it; every save of %q would fail",
					spec.key, f.key, spec.key)
			}
			switch f.required {
			case models.PlatformRequiredAlways, models.PlatformRequiredNever, models.PlatformRequiredConditional, models.PlatformRequiredAtState:
			default:
				t.Errorf("type %q field %q has required mode %q, which is not one the engine knows", spec.key, f.key, f.required)
			}
		}
	}
}

// EVERY concrete type must have a workflow, because a record's state is not
// optional: the engine creates each record in its type's initial state and
// ResolveWorkflowForType refuses a type with none, so a type without one can
// be configured but never hold a record.
//
// What the matrix decides is not WHETHER a type has a workflow but whether it
// has a LIFECYCLE. Lead, Opportunity, Task, Meeting and Campaign have stages a
// salesperson moves a record through. The other six get one resting state and
// no transitions, which is what "this record has no stages" looks like when
// state is mandatory — and it must stay that way, because a second state on
// one of them is a stage picker on a form that has no stages.
func TestEveryCRMTypeHasAWorkflowAndOnlyTheRightOnesHaveStages(t *testing.T) {
	wantLifecycle := map[string]bool{
		crmLeadTypeKey: true, crmOpportunityTypeKey: true, crmTaskTypeKey: true,
		crmMeetingTypeKey: true, crmCampaignTypeKey: true,
	}
	byType := map[string]crmWorkflowSpec{}
	for _, wf := range crmWorkflowSpecs() {
		if _, dup := byType[wf.typeKey]; dup {
			t.Errorf("record type %q is bound to two workflows; the engine refuses anything but exactly one", wf.typeKey)
		}
		byType[wf.typeKey] = wf
	}

	for _, spec := range crmTypeSpecs() {
		if spec.key == crmBaseTypeKey {
			continue // abstract: holds no records, so it needs no state
		}
		wf, ok := byType[spec.key]
		if !ok {
			t.Errorf("record type %q has no workflow, so no record of it could ever be created", spec.key)
			continue
		}
		initials := 0
		for _, st := range wf.states {
			if st.stateType == "initial" {
				initials++
			}
		}
		if initials != 1 {
			t.Errorf("record type %q has %d initial states; the engine needs exactly one", spec.key, initials)
		}
		if wantLifecycle[spec.key] {
			if len(wf.states) < 2 || len(wf.transitions) == 0 {
				t.Errorf("record type %q has a lifecycle in the matrix but its workflow has %d states and %d transitions",
					spec.key, len(wf.states), len(wf.transitions))
			}
			continue
		}
		if len(wf.states) != 1 || len(wf.transitions) != 0 {
			t.Errorf("record type %q has no lifecycle in the matrix, so its workflow must be one resting state and no transitions; got %d states and %d transitions",
				spec.key, len(wf.states), len(wf.transitions))
		}
	}
}

// SEPARATION OF DUTIES. A transition an approval capability stamps must be
// approver-only, so the sales role is left off it. Without this, the
// salesperson asking for a discount can approve it on their own deal: the
// engine seals the stamp, the audit trail records an approval, and nothing
// anywhere reports that the approver and the requester were the same person.
//
// This is a spec-level check on purpose. The binding happens in
// crmSeedWorkflow, which needs a database; the DECISION is in the spec, and
// that is where it can regress silently.
func TestApprovalTransitionsAreApproverOnly(t *testing.T) {
	type key struct{ typeKey, code string }
	approverOnly := map[key]bool{}
	declared := map[key]bool{}
	for _, wf := range crmWorkflowSpecs() {
		for _, tr := range wf.transitions {
			k := key{wf.typeKey, tr.code}
			declared[k] = true
			approverOnly[k] = tr.approverOnly
		}
	}

	checked := 0
	for _, spec := range crmTypeSpecs() {
		if spec.capabilities == "" {
			continue
		}
		var entries []struct {
			Key    string `json:"key"`
			Config struct {
				Transitions []string `json:"transitions"`
			} `json:"config"`
		}
		if err := json.Unmarshal([]byte(spec.capabilities), &entries); err != nil {
			t.Fatalf("type %q: %v", spec.key, err)
		}
		for _, e := range entries {
			if e.Key != "approval" {
				continue
			}
			for _, code := range e.Config.Transitions {
				k := key{spec.key, code}
				if !declared[k] {
					t.Errorf("type %q stamps approval on transition %q, which its workflow does not declare", spec.key, code)
					continue
				}
				checked++
				if !approverOnly[k] {
					t.Errorf("type %q: transition %q is stamped by the approval capability but is not approverOnly, so the %q role can approve its own request",
						spec.key, code, crmSalesRoleCode)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no approval-stamped transition was checked; this test would pass on a seed that lost its approval capability entirely")
	}
}

// A pattern the engine's parser refuses makes its type UNCREATABLE: every
// create calls allocateReference first, so the record never reaches the
// database and nothing but a 500 shows the configuration is wrong. This is
// how `CON-NNNNN` was caught — the matrix numbers six of the eleven types
// without a year, and the engine's own-sequence grammar required one.
//
// It checks against platformPatternRenders, the hand-kept mirror of
// services.parsePlatformPattern in seed_platform_pilot_test.go (package
// services imports package database, so a test here cannot call the real
// parser). Mutation: change crm_contact's pattern to `CON-NNNNN-X`.
func TestEveryCRMReferencePatternCanBeRendered(t *testing.T) {
	for _, spec := range crmTypeSpecs() {
		if err := platformPatternRenders(spec.pattern, ""); err != nil {
			t.Errorf("type %q: pattern %q cannot be rendered, so no record of it could ever be created: %v",
				spec.key, spec.pattern, err)
		}
	}
	// The abstract base holds no records, but a concrete type that inherits
	// its pattern would, so the base's pattern must render too.
	if err := platformPatternRenders(crmBaseReferencePattern, ""); err != nil {
		t.Errorf("CRM base: pattern %q cannot be rendered: %v", crmBaseReferencePattern, err)
	}
}

// The option source must be named by the key the OPTION RESOLVER reads.
//
// This is the test the seed needed and did not have. Nothing in Go reads
// either spelling: a dropdown configured with the wrong key parses, validates,
// seeds and renders — with an empty list. The failure is only visible in the
// browser, on a field nobody may be looking at. Pinning it here costs one
// assertion; the alternative cost it already incurred was every lookup-backed
// CRM dropdown shipping empty.
//
// The canonical spelling is `lookup_category_code`, which is what
// src/hooks/useLookupValues.ts requires and what the EO pilot seed already
// writes (seed_platform_pilot.go). Mutation: change crmFromList back to `code`.
func TestLookupDropdownsUseTheKeyTheResolverReads(t *testing.T) {
	sourced := 0
	for _, spec := range crmTypeSpecs() {
		for _, f := range spec.fields {
			if f.config == "" {
				continue
			}
			var cfg map[string]any
			if json.Unmarshal([]byte(f.config), &cfg) != nil {
				continue
			}
			if cfg["option_source"] != "lookup_category" {
				continue
			}
			sourced++
			code, _ := cfg["lookup_category_code"].(string)
			if strings.TrimSpace(code) == "" {
				t.Errorf("type %q field %q names a lookup source with no lookup_category_code; the resolver reads that key and nothing else, so the dropdown renders empty: %s",
					spec.key, f.key, f.config)
			}
			if _, stale := cfg["code"]; stale {
				t.Errorf("type %q field %q still carries the unread `code` key: %s", spec.key, f.key, f.config)
			}
		}
	}
	if sourced == 0 {
		t.Fatal("no lookup-backed dropdown found; this test would pass vacuously")
	}
	t.Logf("%d lookup-backed dropdowns name their category with the key the resolver reads", sourced)
}

// Every single-link field must name a link type this seed creates, and that
// link type must allow exactly the relationship the field describes.
//
// Without a link_type_key a link field writes a record id into the values bag
// and no row into platform_record_links — the picker works, the value shows,
// and every relationship read built on links sees nothing. Nothing errors, so
// only a test catches it. Mutation: drop the link_type_key line from
// crmWithFieldLinkType.
func TestEveryLinkFieldIsBackedByALinkType(t *testing.T) {
	// The generated link types, keyed as the seed will create them.
	generated := map[string]crmFieldLinkTypeSpec{}
	for _, fl := range crmFieldLinkTypes() {
		if _, dup := generated[fl.key]; dup {
			t.Errorf("two fields generate the same link type key %q; the engine finds a field's link by (link type, record), so they would collide", fl.key)
		}
		generated[fl.key] = fl
	}
	// A field may instead name a relationship the seed declares by hand.
	// Only the polymorphic one does, and it is listed here so a new spelling
	// has to be added deliberately rather than typed into a config string.
	declared := map[string]bool{crmTaskOnLinkKey: true}

	linkFields, polymorphic := 0, 0
	for _, spec := range crmTypeSpecs() {
		for _, f := range spec.fields {
			if f.kind != models.PlatformKindLink {
				continue
			}
			linkFields++
			written, err := crmWithFieldLinkType(f.config, spec.key, f.key)
			if err != nil {
				t.Errorf("type %q field %q: %v", spec.key, f.key, err)
				continue
			}
			var full map[string]any
			if json.Unmarshal([]byte(written), &full) != nil {
				t.Errorf("type %q field %q: written config does not parse: %s", spec.key, f.key, written)
				continue
			}
			key, _ := full["link_type_key"].(string)
			if strings.TrimSpace(key) == "" {
				t.Errorf("type %q field %q names no link type; it would store an id and create no link", spec.key, f.key)
				continue
			}
			// Every CRM relationship is re-pointable. A deal moves to another
			// account; the engine's default would refuse that for ever.
			if full["relink"] != true {
				t.Errorf("type %q field %q is not re-pointable; the engine fixes a link once saved unless the field opts in", spec.key, f.key)
			}

			if declared[key] {
				// Polymorphic: no single target type, so there is nothing to
				// cross-check beyond the relationship existing.
				polymorphic++
				if _, hasTarget := full["target_type_key"]; hasTarget {
					t.Errorf("type %q field %q names link type %q AND a target type; one of them is a lie", spec.key, f.key, key)
				}
				continue
			}

			fl, ok := generated[key]
			if !ok {
				t.Errorf("type %q field %q names link type %q, which neither crmFieldLinkTypes generates nor crmSeedLinkTypes declares", spec.key, f.key, key)
				continue
			}
			if fl.sourceTypeKey != spec.key {
				t.Errorf("link type %q is sourced from %q but backs a field on %q", key, fl.sourceTypeKey, spec.key)
			}
			target, _ := full["target_type_key"].(string)
			if target == "" {
				t.Errorf("type %q field %q names no target_type_key", spec.key, f.key)
				continue
			}
			if fl.targetTypeKey != target {
				t.Errorf("link type %q targets %q but field %q.%q picks %q", key, fl.targetTypeKey, spec.key, f.key, target)
			}
		}
	}
	if linkFields == 0 {
		t.Fatal("no single-link field found; this test would pass vacuously")
	}
	t.Logf("%d link fields are backed by a re-pointable link type (%d of them polymorphic)", linkFields, polymorphic)
}
