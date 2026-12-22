package services

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/services/platformformula"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

type platformFakeDeps struct {
	children  map[string][]models.PlatformRecord // by type key
	ancestors map[string]*models.PlatformRecord  // by direction
	err       error
	calls     int
}

func (f *platformFakeDeps) Children(_ context.Context, _ uuid.UUID, key string) ([]models.PlatformRecord, error) {
	f.calls++
	return f.children[key], f.err
}

func (f *platformFakeDeps) Ancestor(_ context.Context, _ *models.PlatformRecord, direction string) (*models.PlatformRecord, error) {
	f.calls++
	return f.ancestors[direction], f.err
}

func platformRec(values string) models.PlatformRecord {
	return models.PlatformRecord{ID: uuid.New(), Values: datatypes.JSON(values)}
}

func platformDerivedField(key, formula string, recomputeOn any) models.PlatformFieldDef {
	b, _ := json.Marshal(recomputeOn)
	return models.PlatformFieldDef{Key: key, Provenance: models.PlatformProvenanceDerived, Formula: formula, RecomputeOn: datatypes.JSON(b)}
}

func platformOwn(fields ...string) []map[string]any {
	var out []map[string]any
	for _, f := range fields {
		out = append(out, map[string]any{"scope": "own", "field": f})
	}
	return out
}

func TestRecomputeOwnFields(t *testing.T) {
	rec := platformRec(`{"visit_date":"2026-03-10","notice_days":1}`)
	fields := []models.PlatformFieldDef{
		platformDerivedField("freeze_date", "visit_date - days(2)", platformOwn("visit_date")),
		platformDerivedField("short_notice", "notice_days < 2", platformOwn("notice_days")),
	}
	got, err := RecomputeDerived(context.Background(), fields, &rec, &platformFakeDeps{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC)
	if d, ok := got["freeze_date"].(time.Time); !ok || !d.Equal(want) {
		t.Errorf("freeze_date = %v, want %v", got["freeze_date"], want)
	}
	if got["short_notice"] != true {
		t.Errorf("short_notice = %v, want true", got["short_notice"])
	}
}

func TestRecomputeChildAggregate(t *testing.T) {
	parent := platformRec(`{}`)
	on := []map[string]any{{"scope": "child", "type": "execution_plan_stage", "field": "weeks", "aggregates": []string{"sum", "min", "max", "avg"}}}
	fields := []models.PlatformFieldDef{
		platformDerivedField("total_weeks", "children_execution_plan_stage_sum_weeks", on),
		platformDerivedField("shortest", "children_execution_plan_stage_min_weeks", on),
		platformDerivedField("longest", "children_execution_plan_stage_max_weeks", on),
		platformDerivedField("average", "children_execution_plan_stage_avg_weeks", on),
		platformDerivedField("stage_count", "children_execution_plan_stage_count", on),
	}

	t.Run("numeric children, null and missing skipped", func(t *testing.T) {
		deps := &platformFakeDeps{children: map[string][]models.PlatformRecord{
			"execution_plan_stage": {platformRec(`{"weeks":2}`), platformRec(`{"weeks":3.5}`), platformRec(`{"weeks":null}`), platformRec(`{}`)},
		}}
		got, err := RecomputeDerived(context.Background(), fields, &parent, deps)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := map[string]float64{"total_weeks": 5.5, "shortest": 2, "longest": 3.5, "average": 2.75, "stage_count": 4}
		for key, w := range want {
			if got[key] != w {
				t.Errorf("%s = %v, want %v", key, got[key], w)
			}
		}
	})

	t.Run("no numeric children: count resolves, aggregates unresolved", func(t *testing.T) {
		deps := &platformFakeDeps{children: map[string][]models.PlatformRecord{
			"execution_plan_stage": {platformRec(`{}`), platformRec(`{"weeks":null}`)},
		}}
		got, err := RecomputeDerived(context.Background(), fields, &parent, deps)
		if !errors.Is(err, platformformula.ErrUnresolvedReference) {
			t.Fatalf("err = %v, want ErrUnresolvedReference", err)
		}
		if got["stage_count"] != 2.0 {
			t.Errorf("stage_count = %v, want 2", got["stage_count"])
		}
		for _, k := range []string{"total_weeks", "shortest", "longest", "average"} {
			if _, set := got[k]; set {
				t.Errorf("%s must be unset, got %v", k, got[k])
			}
		}
	})

	t.Run("no children at all", func(t *testing.T) {
		got, err := RecomputeDerived(context.Background(), fields, &parent, &platformFakeDeps{})
		if !errors.Is(err, platformformula.ErrUnresolvedReference) {
			t.Fatalf("err = %v, want ErrUnresolvedReference", err)
		}
		if got["stage_count"] != 0.0 {
			t.Errorf("stage_count = %v, want 0", got["stage_count"])
		}
		if _, set := got["average"]; set {
			t.Errorf("average must be unset, got %v", got["average"])
		}
	})
}

func TestRecomputeAncestorField(t *testing.T) {
	parent := platformRec(`{"acknowledged_on":"2026-04-01"}`)
	child := platformRec(`{}`)
	on := []map[string]any{{"scope": "ancestor", "type": "office_direction", "field": "acknowledged_on"}}
	fields := []models.PlatformFieldDef{platformDerivedField("parent_ack_deadline", "ancestor_office_direction_acknowledged_on + weeks(1)", on)}

	t.Run("ancestor present", func(t *testing.T) {
		deps := &platformFakeDeps{ancestors: map[string]*models.PlatformRecord{"office_direction": &parent}}
		got, err := RecomputeDerived(context.Background(), fields, &child, deps)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := time.Date(2026, 4, 8, 0, 0, 0, 0, time.UTC)
		if d, ok := got["parent_ack_deadline"].(time.Time); !ok || !d.Equal(want) {
			t.Errorf("got %v, want %v", got["parent_ack_deadline"], want)
		}
	})
	t.Run("no ancestor is unresolved, not zero", func(t *testing.T) {
		got, err := RecomputeDerived(context.Background(), fields, &child, &platformFakeDeps{})
		if !errors.Is(err, platformformula.ErrUnresolvedReference) {
			t.Fatalf("err = %v, want ErrUnresolvedReference", err)
		}
		if _, set := got["parent_ack_deadline"]; set {
			t.Errorf("field must be unset, got %v", got["parent_ack_deadline"])
		}
	})
}

func TestRecomputeSkipsFieldWithUnresolvedReference(t *testing.T) {
	// "notice_days" is JSON null and "other" is absent: neither may reach the
	// env as a nil key, or the formula would be treated as resolved. Each bad
	// field runs alone beside a good one so its own error is what is asserted.
	rec := platformRec(`{"visit_date":"2026-03-10","notice_days":null}`)
	good := platformDerivedField("freeze_date", "visit_date - days(2)", platformOwn("visit_date"))
	cases := map[string]models.PlatformFieldDef{
		"json null value": platformDerivedField("bad", "notice_days + 1", platformOwn("notice_days")),
		"absent value":    platformDerivedField("bad", "other * 2", platformOwn("other")),
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := RecomputeDerived(context.Background(), []models.PlatformFieldDef{bad, good}, &rec, &platformFakeDeps{})
			if !errors.Is(err, platformformula.ErrUnresolvedReference) {
				t.Fatalf("err = %v, want ErrUnresolvedReference", err)
			}
			if _, set := got["bad"]; set {
				t.Errorf("bad must be unset, got %v", got["bad"])
			}
			if _, ok := got["freeze_date"]; !ok {
				t.Errorf("freeze_date should still be computed, got %v", got)
			}
		})
	}
}

func TestRecomputeReportsLoaderAndConfigErrors(t *testing.T) {
	rec := platformRec(`{"x":1}`)
	loadErr := errors.New("db down")
	child := []map[string]any{{"scope": "child", "type": "stage", "field": "w"}}
	cases := map[string]struct {
		field models.PlatformFieldDef
		deps  *platformFakeDeps
		want  error
	}{
		"loader error":      {platformDerivedField("a", "children_stage_sum_w", child), &platformFakeDeps{err: loadErr}, loadErr},
		"unknown scope":     {platformDerivedField("a", "x", []map[string]any{{"scope": "sideways", "field": "x"}}), &platformFakeDeps{}, nil},
		"unknown aggregate": {platformDerivedField("a", "x", []map[string]any{{"scope": "child", "type": "s", "field": "w", "aggregates": []string{"median"}}}), &platformFakeDeps{}, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := RecomputeDerived(context.Background(), []models.PlatformFieldDef{tc.field}, &rec, tc.deps)
			if err == nil {
				t.Fatal("expected an error")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want it to wrap %v", err, tc.want)
			}
			if len(got) != 0 {
				t.Errorf("no field should be set, got %v", got)
			}
		})
	}
}

func TestRecomputeNilLoaderIsAnErrorNotAPanic(t *testing.T) {
	rec := platformRec(`{}`)
	on := []map[string]any{{"scope": "ancestor", "type": "office_direction", "field": "x"}}
	fields := []models.PlatformFieldDef{platformDerivedField("a", "ancestor_office_direction_x", on)}
	got, err := RecomputeDerived(context.Background(), fields, &rec, nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	if len(got) != 0 {
		t.Errorf("no field should be set, got %v", got)
	}
}

func TestRecomputeIsOrderIndependent(t *testing.T) {
	rec := platformRec(`{"base":10,"a":999}`)
	// "b" reads derived "a", but may arrive first; a stale stored "a" must not be used.
	a := platformDerivedField("a", "base * 2", platformOwn("base"))
	b := platformDerivedField("b", "a + 1", platformOwn("a"))
	for name, fields := range map[string][]models.PlatformFieldDef{"b before a": {b, a}, "a before b": {a, b}} {
		t.Run(name, func(t *testing.T) {
			got, err := RecomputeDerived(context.Background(), fields, &rec, &platformFakeDeps{})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got["a"] != 20.0 || got["b"] != 21.0 {
				t.Errorf("got a=%v b=%v, want 20 and 21", got["a"], got["b"])
			}
		})
	}

	t.Run("cycle is reported, independent field still computed", func(t *testing.T) {
		x := platformDerivedField("x", "y + 1", platformOwn("y"))
		y := platformDerivedField("y", "x + 1", platformOwn("x"))
		ok := platformDerivedField("ok", "base", platformOwn("base"))
		got, err := RecomputeDerived(context.Background(), []models.PlatformFieldDef{x, y, ok}, &rec, &platformFakeDeps{})
		if !errors.Is(err, ErrPlatformDeriveCycle) {
			t.Fatalf("err = %v, want ErrPlatformDeriveCycle", err)
		}
		if _, set := got["x"]; set {
			t.Error("x must be unset")
		}
		if _, set := got["ok"]; !set {
			t.Error("ok should still be computed")
		}
	})
}
