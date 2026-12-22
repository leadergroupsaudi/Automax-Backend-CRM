package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/services/platformformula"
	"github.com/google/uuid"
)

// DependencyLoader fetches the records a derived field may depend on. It is
// key-based (record type key), unlike the id-based repository; an adapter
// between the two lives with the caller.
type DependencyLoader interface {
	// Children returns the direct children of parentID whose type key is recordTypeKey.
	Children(ctx context.Context, parentID uuid.UUID, recordTypeKey string) ([]models.PlatformRecord, error)
	// Ancestor returns the nearest ancestor of rec whose record type key is
	// direction, or nil (with no error) if there is none.
	Ancestor(ctx context.Context, rec *models.PlatformRecord, direction string) (*models.PlatformRecord, error)
}

// ErrPlatformDeriveCycle is reported for derived fields that depend on each other in a loop.
var ErrPlatformDeriveCycle = errors.New("derived fields form a dependency cycle")

// A derived field's recompute_on is a JSON array of dependency objects:
//
//	{"scope":"own",      "field":"visit_date"}
//	{"scope":"child",    "type":"execution_plan_stage", "field":"weeks", "aggregates":["sum"]}
//	{"scope":"ancestor", "type":"office_direction",     "field":"acknowledged_on"}
//
// "own" reads the record's own values (a derived field listed here is
// computed first). "child" aggregates a field over the record's children of
// one type; aggregates default to ["sum"] and may be sum, min, max, avg.
// "ancestor" reads a field of the nearest ancestor of the named type.
//
// Env keys the formula author writes (all lower-case):
//
//	own:      <field>                              e.g. visit_date
//	child:    children_<type>_<aggregate>_<field>  e.g. children_execution_plan_stage_sum_weeks
//	          children_<type>_count                number of children of that type (always set)
//	ancestor: ancestor_<type>_<field>              e.g. ancestor_office_direction_acknowledged_on
//
// An own dependency may add "optional": true, and then a field with no value
// enters the env as its kind's empty value instead of being left out. That is
// how a formula names a field nobody is obliged to fill in: a full name is
// first + middle + last, and most people have no middle name, so without this
// every such formula fails on most records. It is own-scope only — a child
// aggregate or an ancestor read has no single field whose emptiness this
// could stand for — and only for the kinds that have an unambiguous empty
// value: text and its relatives, numbers, and yes/no. A date has none (the
// zero time is a real date in year 1, and arithmetic on it is nonsense), so
// declaring one optional is a configuration error rather than a silent zero.
//
// Keys with no value are otherwise omitted from the env, never set to nil, so a
// formula over missing data yields platformformula.ErrUnresolvedReference. Child aggregates
// skip children lacking a numeric value; if none has one the aggregate key is
// omitted. String values shaped like YYYY-MM-DD or RFC 3339 become time.Time.
type platformDependency struct {
	Scope      string   `json:"scope"`
	Type       string   `json:"type"`
	Field      string   `json:"field"`
	Aggregates []string `json:"aggregates"`
	Optional   bool     `json:"optional"`
}

const (
	platformScopeOwn      = "own"
	platformScopeChild    = "child"
	platformScopeAncestor = "ancestor"
)

// RecomputeDerived evaluates every derived field that has a formula and
// returns key -> value for those that resolved. Fields that fail (unresolved
// reference, loader error, bad config, cycle) are left out of the map and
// their errors are joined into the returned error, so callers can save the
// map and still surface the problems.
func RecomputeDerived(ctx context.Context, fields []models.PlatformFieldDef, rec *models.PlatformRecord, deps DependencyLoader) (map[string]any, error) {
	result := map[string]any{}

	derived := map[string]*models.PlatformFieldDef{}
	kinds := map[string]string{}
	var order []string
	for i := range fields {
		f := &fields[i]
		kinds[f.Key] = f.Kind
		if f.Provenance == models.PlatformProvenanceDerived && strings.TrimSpace(f.Formula) != "" {
			derived[f.Key] = f
			order = append(order, f.Key)
		}
	}

	var errs []error
	parsed := map[string][]platformDependency{}
	var valid []string
	for _, key := range order {
		var d []platformDependency
		if raw := derived[key].RecomputeOn; len(raw) > 0 {
			if err := json.Unmarshal(raw, &d); err != nil {
				errs = append(errs, fmt.Errorf("derived field %q: invalid recompute_on: %w", key, err))
				continue
			}
		}
		if err := platformCheckDeps(d, kinds); err != nil {
			errs = append(errs, fmt.Errorf("derived field %q: %w", key, err))
			continue
		}
		parsed[key] = d
		valid = append(valid, key)
	}

	sorted, cyclic := platformSortDerived(valid, parsed, derived)
	for _, key := range cyclic {
		errs = append(errs, fmt.Errorf("derived field %q: %w", key, ErrPlatformDeriveCycle))
	}

	own := platformOwnEnv(rec, derived)
	ev := platformformula.New(0)
	children := map[string][]models.PlatformRecord{}
	ancestors := map[string]*models.PlatformRecord{}

	for _, key := range sorted {
		env := map[string]any{}
		for k, v := range own {
			env[k] = v
		}
		for k, v := range result {
			env[k] = v
		}
		var depErr error
		for _, d := range parsed[key] {
			if d.Scope == platformScopeOwn {
				if _, present := env[d.Field]; !present && d.Optional {
					// Checked when the dependency was parsed, so the kind is
					// known to have one.
					v, _ := platformEmptyValue(kinds[d.Field])
					env[d.Field] = v
				}
				continue
			}
			if deps == nil {
				depErr = errors.New("no dependency loader configured for a child or ancestor dependency")
				break
			}
			switch d.Scope {
			case platformScopeChild:
				kids, ok := children[d.Type]
				if !ok {
					var err error
					kids, err = deps.Children(ctx, rec.ID, d.Type)
					if err != nil {
						depErr = fmt.Errorf("load %q children: %w", d.Type, err)
						break
					}
					children[d.Type] = kids
				}
				platformAddChildAggregates(env, kids, d)
			case platformScopeAncestor:
				anc, ok := ancestors[d.Type]
				if !ok {
					var err error
					anc, err = deps.Ancestor(ctx, rec, d.Type)
					if err != nil {
						depErr = fmt.Errorf("load %q ancestor: %w", d.Type, err)
						break
					}
					ancestors[d.Type] = anc
				}
				if anc != nil {
					if v, ok := platformValuesOf(anc)[d.Field]; ok {
						env["ancestor_"+d.Type+"_"+d.Field] = v
					}
				}
			}
			if depErr != nil {
				break
			}
		}
		if depErr != nil {
			errs = append(errs, fmt.Errorf("derived field %q: %w", key, depErr))
			continue
		}
		v, err := ev.Eval(derived[key].Formula, env)
		if err != nil {
			errs = append(errs, fmt.Errorf("derived field %q: %w", key, err))
			continue
		}
		result[key] = v
	}
	return result, errors.Join(errs...)
}

// platformEmptyValue is what an optional own field stands in as when it has no
// value. The second result is false for a kind that has no sensible empty
// value, which is most of them: a date, a file, anything multi-valued.
func platformEmptyValue(kind string) (any, bool) {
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

func platformCheckDeps(deps []platformDependency, kinds map[string]string) error {
	for _, d := range deps {
		if d.Field == "" && d.Scope != platformScopeChild {
			return fmt.Errorf("recompute_on %q entry needs a field", d.Scope)
		}
		if d.Optional && d.Scope != platformScopeOwn {
			return fmt.Errorf("recompute_on %q entry cannot be optional; only an own field can be", d.Scope)
		}
		switch d.Scope {
		case platformScopeOwn:
			if d.Optional {
				if _, ok := platformEmptyValue(kinds[d.Field]); !ok {
					return fmt.Errorf("field %q is of kind %q, which has no empty value, so it cannot be optional", d.Field, kinds[d.Field])
				}
			}
		case platformScopeChild, platformScopeAncestor:
			if d.Type == "" {
				return fmt.Errorf("recompute_on %q entry needs a type", d.Scope)
			}
			if d.Scope == platformScopeChild {
				for _, a := range d.aggs() {
					switch a {
					case "sum", "min", "max", "avg":
					default:
						return fmt.Errorf("unknown aggregate %q", a)
					}
				}
			}
		default:
			return fmt.Errorf("unknown recompute_on scope %q", d.Scope)
		}
	}
	return nil
}

func (d platformDependency) aggs() []string {
	if len(d.Aggregates) == 0 {
		return []string{"sum"}
	}
	return d.Aggregates
}

// platformSortDerived orders keys so a field follows the derived fields it lists as
// own dependencies (Kahn's algorithm, ties in input order). Keys that are in a
// cycle, or depend on one, are returned separately.
func platformSortDerived(keys []string, parsed map[string][]platformDependency, derived map[string]*models.PlatformFieldDef) (sorted, cyclic []string) {
	remaining := map[string]map[string]bool{}
	for _, k := range keys {
		need := map[string]bool{}
		for _, d := range parsed[k] {
			if d.Scope == platformScopeOwn {
				if _, ok := derived[d.Field]; ok {
					need[d.Field] = true
				}
			}
		}
		remaining[k] = need
	}
	done := map[string]bool{}
	for progress := true; progress; {
		progress = false
		for _, k := range keys {
			if done[k] {
				continue
			}
			ready := true
			for dep := range remaining[k] {
				if !done[dep] {
					ready = false
					break
				}
			}
			if ready {
				done[k] = true
				sorted = append(sorted, k)
				progress = true
			}
		}
	}
	for _, k := range keys {
		if !done[k] {
			cyclic = append(cyclic, k)
		}
	}
	return sorted, cyclic
}

// platformValuesOf is a record's values as a formula environment, keyed by field
// key and spanning BOTH the real platform_records columns and the values jsonb.
//
// It reads the flattened view rather than rec.Values alone because the 17
// inherited fields are columns: spec §7.5's Referral deadline is "counted
// back from the parent letter's external deadline", which reads an ancestor's
// due_date — a column. A jsonb-only environment resolves no such formula and,
// because an unresolved reference is reported rather than raised, the field
// would simply never be computed.
//
// Empty values are omitted rather than set to nil, so a formula over missing
// data yields platformformula.ErrUnresolvedReference. Date-shaped strings become
// time.Time; identifiers become their string form, which is comparable in a
// formula where a [16]byte array is not.
func platformValuesOf(rec *models.PlatformRecord) map[string]any {
	out := map[string]any{}
	for k, v := range platformFlattenStored(rec) {
		if env := platformEnvValue(v); env != nil {
			out[k] = env
		}
	}
	return out
}

func platformEnvValue(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		if strings.TrimSpace(x) == "" {
			return nil
		}
		return platformCoerce(x)
	case time.Time:
		if x.IsZero() {
			return nil
		}
		return x
	case *time.Time:
		if x == nil {
			return nil
		}
		return *x
	case uuid.UUID:
		if x == uuid.Nil {
			return nil
		}
		return x.String()
	case *uuid.UUID:
		if x == nil {
			return nil
		}
		return x.String()
	case []any:
		if len(x) == 0 {
			return nil
		}
		return x
	}
	return v
}

// platformOwnEnv is the record's own values minus derived fields, whose stored
// values are stale by definition; they re-enter the env as they are computed.
func platformOwnEnv(rec *models.PlatformRecord, derived map[string]*models.PlatformFieldDef) map[string]any {
	env := platformValuesOf(rec)
	for k := range derived {
		delete(env, k)
	}
	return env
}

func platformCoerce(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return v
}

func platformAddChildAggregates(env map[string]any, kids []models.PlatformRecord, d platformDependency) {
	env["children_"+d.Type+"_count"] = float64(len(kids))
	if d.Field == "" {
		return
	}
	var nums []float64
	for i := range kids {
		if f, ok := platformValuesOf(&kids[i])[d.Field].(float64); ok {
			nums = append(nums, f)
		}
	}
	if len(nums) == 0 {
		return
	}
	for _, a := range d.aggs() {
		var r float64
		switch a {
		case "sum", "avg":
			for _, n := range nums {
				r += n
			}
			if a == "avg" {
				r /= float64(len(nums))
			}
		case "min":
			r = math.Inf(1)
			for _, n := range nums {
				r = math.Min(r, n)
			}
		case "max":
			r = math.Inf(-1)
			for _, n := range nums {
				r = math.Max(r, n)
			}
		}
		env["children_"+d.Type+"_"+a+"_"+d.Field] = r
	}
}
