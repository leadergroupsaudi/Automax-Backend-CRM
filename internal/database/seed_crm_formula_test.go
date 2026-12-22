package database

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/services/platformformula"
	"github.com/google/uuid"
)

// crmFormulaDep is one entry of a field's recompute_on, as this seed writes it.
type crmFormulaDep struct {
	Scope    string `json:"scope"`
	Type     string `json:"type"`
	Field    string `json:"field"`
	Optional bool   `json:"optional"`
}

// crmSampleValue is a value of the given kind for a field a formula requires.
// Dropdowns get the empty string rather than a real option because the point
// here is that the formula RESOLVES, not that it returns any one answer; the
// lead score's own answers are checked separately below.
func crmSampleValue(kind string) any {
	switch kind {
	case models.PlatformKindNumber, models.PlatformKindPercent:
		return 10.0
	case models.PlatformKindYesNo:
		return true
	default:
		return ""
	}
}

// crmFieldKinds maps every field key a type has — its own and the ones it
// inherits from crm_base, which every concrete CRM type hangs off — to its
// kind. A field a type overrides keeps the override's kind, which is the rule
// services.ResolveEffectiveFields applies.
func crmFieldKinds(spec crmTypeSpec) map[string]string {
	out := map[string]string{}
	for _, f := range spec.fields {
		out[f.key] = f.kind
	}
	for _, f := range crmBaseFieldDefs(uuid.Nil) {
		if _, overridden := out[f.Key]; !overridden {
			out[f.Key] = f.Kind
		}
	}
	return out
}

// Every formula this seed configures must compile and run against exactly the
// values its own recompute_on declares — no more. A name the declaration does
// not cover is absent from the env, and the evaluator reports it rather than
// guessing, so this catches both a typo in a formula and a dependency nobody
// remembered to declare.
//
// The env is built the way services.RecomputeDerived builds it: a required
// dependency has a value, an optional one that has none stands in as its
// kind's empty value. That behaviour itself is covered by the services tests;
// what is covered here is the configuration.
func TestEveryCRMFormulaRunsAgainstItsDeclaredDependencies(t *testing.T) {
	ev := platformformula.New(0)

	checked := 0
	for _, spec := range crmTypeSpecs() {
		kinds := crmFieldKinds(spec)
		for _, f := range spec.fields {
			if f.provenance != models.PlatformProvenanceDerived {
				if f.formula != "" {
					t.Errorf("%s.%s has a formula but is not derived", spec.key, f.key)
				}
				continue
			}
			if f.formula == "" {
				// Documented as not computable yet; it must say why.
				if f.help == "" {
					t.Errorf("%s.%s is derived with no formula and no help text saying why", spec.key, f.key)
				}
				if f.recomputeOn != "" {
					t.Errorf("%s.%s declares dependencies but has no formula to use them", spec.key, f.key)
				}
				continue
			}
			if f.recomputeOn == "" {
				t.Errorf("%s.%s has a formula but declares no dependencies, so it can only name nothing", spec.key, f.key)
				continue
			}

			var deps []crmFormulaDep
			if err := json.Unmarshal([]byte(f.recomputeOn), &deps); err != nil {
				t.Errorf("%s.%s: recompute_on is not valid JSON: %v", spec.key, f.key, err)
				continue
			}
			env := map[string]any{}
			for _, d := range deps {
				if d.Scope != "own" {
					t.Errorf("%s.%s declares a %q dependency; this seed configures own-scope formulas only", spec.key, f.key, d.Scope)
					continue
				}
				kind, ok := kinds[d.Field]
				if !ok {
					t.Errorf("%s.%s depends on %q, which the type does not have", spec.key, f.key, d.Field)
					continue
				}
				if d.Optional {
					v, ok := platformEmptyValueForTest(kind)
					if !ok {
						t.Errorf("%s.%s marks %q optional, but kind %q has no empty value", spec.key, f.key, d.Field, kind)
						continue
					}
					env[d.Field] = v
					continue
				}
				env[d.Field] = crmSampleValue(kind)
			}

			if _, err := ev.Eval(f.formula, env); err != nil {
				if errors.Is(err, platformformula.ErrUnresolvedReference) {
					t.Errorf("%s.%s names a value its recompute_on does not declare: %v\n  formula: %s", spec.key, f.key, err, f.formula)
				} else {
					t.Errorf("%s.%s: %v\n  formula: %s", spec.key, f.key, err, f.formula)
				}
				continue
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("no formulas were checked, so this test proves nothing")
	}
	t.Logf("%d configured formulas compiled and ran against their declared dependencies", checked)
}

// platformEmptyValueForTest mirrors services.platformEmptyValue, which is
// unexported in a package this one cannot import (services imports database).
func platformEmptyValueForTest(kind string) (any, bool) {
	switch kind {
	case models.PlatformKindText, models.PlatformKindLongText, models.PlatformKindDropdown,
		models.PlatformKindEmail, models.PlatformKindPhone, models.PlatformKindURL,
		models.PlatformKindLink, models.PlatformKindUser, models.PlatformKindOrgUnit,
		models.PlatformKindExternalBody, models.PlatformKindWorkflowState:
		return "", true
	case models.PlatformKindNumber, models.PlatformKindPercent:
		return 0.0, true
	case models.PlatformKindYesNo:
		return false, true
	}
	return nil, false
}

// The names a formula computes have to be the ones a person would write down.
func TestLeadAndContactNamesReadAsNames(t *testing.T) {
	ev := platformformula.New(0)
	lead := crmFullName("first_name_en", "middle_name", "last_name_en")

	for _, tc := range []struct {
		name string
		env  map[string]any
		want string
	}{
		{"all three parts", map[string]any{"first_name_en": "Faisal", "middle_name": "Nasser", "last_name_en": "Al Harbi"}, "Faisal Nasser Al Harbi"},
		{"no middle name", map[string]any{"first_name_en": "Faisal", "middle_name": "", "last_name_en": "Al Harbi"}, "Faisal Al Harbi"},
		{"first name alone", map[string]any{"first_name_en": "Faisal", "middle_name": "", "last_name_en": ""}, "Faisal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ev.Eval(lead, tc.env)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("name = %q, want %q", got, tc.want)
			}
			if s, _ := got.(string); strings.Contains(s, "  ") {
				t.Errorf("name has a double space where a part was left out: %q", got)
			}
		})
	}
}

// The lead score is a percentage, so the best possible answers must come to
// 100 and no answers at all to 0 — otherwise the number on the register means
// nothing without the formula in front of you.
func TestLeadScoreIsAPercentageOfTheBestAnswers(t *testing.T) {
	ev := platformformula.New(0)
	formula := crmLeadScore()
	keys := []string{"q_need", "q_budget", "q_authority", "q_timeline", "q_fit", "q_requirement"}

	env := map[string]any{}
	for _, k := range keys {
		env[k] = ""
	}
	if got, err := ev.Eval(formula, env); err != nil || got != 0.0 {
		t.Fatalf("score with nothing answered = %v, %v; want 0", got, err)
	}

	best := map[string]any{
		"q_need": "confirmed", "q_budget": "confirmed", "q_authority": "decision_maker",
		"q_timeline": "immediate", "q_fit": "high", "q_requirement": "clearly_defined",
	}
	if got, err := ev.Eval(formula, best); err != nil || got != 100.0 {
		t.Fatalf("score with the best answers = %v, %v; want 100", got, err)
	}

	// A partly qualified lead lands in between, not at one end.
	middling := map[string]any{
		"q_need": "potential", "q_budget": "estimated", "q_authority": "influencer",
		"q_timeline": "3_6_months", "q_fit": "medium", "q_requirement": "partially_defined",
	}
	v, err := ev.Eval(formula, middling)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	f, _ := v.(float64)
	if f <= 0 || f >= 100 {
		t.Errorf("a partly qualified lead scored %v; want something between 0 and 100", v)
	}
}

// Every answer a formula compares a dropdown to must be one of that dropdown's
// own option values. Nothing at runtime says otherwise: the engine does not
// check a stored value against the field's option list, and expr compares a
// value to an unknown string perfectly happily — so a renamed or mistyped
// option code does not fail, it silently scores zero for everyone. Mutation:
// change q_timeline's "1_3_months" in crmLeadScore to "1-3_months".
func TestFormulaAnswersAreRealDropdownOptions(t *testing.T) {
	comparison := regexp.MustCompile(`([a-z_][a-z0-9_]*) == "([^"]*)"`)

	for _, spec := range crmTypeSpecs() {
		options := map[string]map[string]bool{}
		for _, f := range spec.fields {
			if f.kind != models.PlatformKindDropdown && f.kind != models.PlatformKindMultiSelect {
				continue
			}
			var cfg struct {
				Options []struct {
					Value string `json:"value"`
				} `json:"options"`
				OptionSource string `json:"option_source"`
			}
			if f.config == "" || json.Unmarshal([]byte(f.config), &cfg) != nil {
				continue
			}
			// A field whose options come from a lookup category is filled in
			// at seed time from the lookup table, not from this config.
			if cfg.OptionSource != "" {
				continue
			}
			vals := map[string]bool{}
			for _, o := range cfg.Options {
				vals[o.Value] = true
			}
			options[f.key] = vals
		}

		for _, f := range spec.fields {
			if f.formula == "" {
				continue
			}
			for _, m := range comparison.FindAllStringSubmatch(f.formula, -1) {
				field, answer := m[1], m[2]
				// Comparing to "" is the did-they-fill-it-in test, not an answer.
				if answer == "" {
					continue
				}
				vals, ok := options[field]
				if !ok {
					continue // not a dropdown on this type; nothing to check against
				}
				if !vals[answer] {
					t.Errorf("%s.%s: formula compares %s to %q, which is not one of its options",
						spec.key, f.key, field, answer)
				}
			}
		}
	}
}
