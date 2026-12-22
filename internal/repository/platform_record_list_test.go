package repository

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// platformListRec creates one record in the given type with a values bag.
func platformListRec(t *testing.T, repo PlatformRecordRepository, typeID uuid.UUID, ref string, mutate func(*models.PlatformRecord)) *models.PlatformRecord {
	t.Helper()
	rec := platformNewTestRecord(typeID, ref)
	rec.Values = datatypes.JSON([]byte(`{}`))
	if mutate != nil {
		mutate(rec)
	}
	if err := repo.Create(context.Background(), rec); err != nil {
		t.Fatalf("create %s: %v", ref, err)
	}
	return rec
}

func platformRefs(recs []models.PlatformRecord) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = r.Reference
	}
	return out
}

// platformAdmin is the filter base for tests that are not about visibility.
func platformAdmin() models.PlatformRecordFilter { return models.PlatformRecordFilter{IsAdmin: true} }

func TestListFiltersByJSONBFieldValue(t *testing.T) {
	db := platformRecordDB(t)
	repo := NewPlatformRecordRepository(db)
	typeID := uuid.New()
	platformListRec(t, repo, typeID, "R-1", func(r *models.PlatformRecord) { r.Values = datatypes.JSON(`{"topic":"housing","n":1}`) })
	platformListRec(t, repo, typeID, "R-2", func(r *models.PlatformRecord) { r.Values = datatypes.JSON(`{"topic":"water","n":2}`) })
	platformListRec(t, repo, typeID, "R-3", func(r *models.PlatformRecord) { r.Values = datatypes.JSON(`{"topic":"housing","n":2}`) })

	f := platformAdmin()
	f.Values = map[string]any{"topic": "housing"}
	got, total, err := repo.List(context.Background(), &f)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if want := []string{"R-3", "R-1"}; !reflect.DeepEqual(platformRefs(got), want) || total != 2 {
		t.Errorf("topic=housing: refs %v total %d, want %v total 2", platformRefs(got), total, want)
	}

	f = platformAdmin()
	f.Values = map[string]any{"topic": "housing", "n": 2}
	got, _, err = repo.List(context.Background(), &f)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if want := []string{"R-3"}; !reflect.DeepEqual(platformRefs(got), want) {
		t.Errorf("topic=housing,n=2: refs %v, want %v (keys must AND)", platformRefs(got), want)
	}

	// The predicate must be containment on the quoted column: that is the
	// operator the GIN index on "values" (jsonb_ops, pinned by the schema
	// tests) can serve. "values" is reserved, so it must be quoted by hand.
	f = platformAdmin()
	f.Values = map[string]any{"topic": "housing"}
	q, err := applyPlatformRecordFilters(db.Session(&gorm.Session{DryRun: true}).Model(&models.PlatformRecord{}), &f)
	if err != nil {
		t.Fatalf("build filters: %v", err)
	}
	if sql := q.Find(&[]models.PlatformRecord{}).Statement.SQL.String(); !strings.Contains(sql, `"values" @> `) {
		t.Errorf("values filter SQL = %s, want a quoted \"values\" @> containment", sql)
	}
}

func TestListFiltersByRecordTypeAndState(t *testing.T) {
	db := platformRecordDB(t)
	repo := NewPlatformRecordRepository(db)
	typeA, typeB := uuid.New(), uuid.New()
	stateX, stateY := uuid.New(), uuid.New()
	platformListRec(t, repo, typeA, "A-X", func(r *models.PlatformRecord) { r.StateID = &stateX })
	platformListRec(t, repo, typeA, "A-Y", func(r *models.PlatformRecord) { r.StateID = &stateY })
	platformListRec(t, repo, typeB, "B-X", func(r *models.PlatformRecord) { r.StateID = &stateX })

	list := func(mutate func(*models.PlatformRecordFilter)) []string {
		f := platformAdmin()
		mutate(&f)
		got, _, err := repo.List(context.Background(), &f)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		refs := platformRefs(got)
		// order-insensitive comparison
		m := map[string]bool{}
		for _, r := range refs {
			m[r] = true
		}
		out := []string{}
		for _, r := range []string{"A-X", "A-Y", "B-X"} {
			if m[r] {
				out = append(out, r)
			}
		}
		return out
	}
	cases := []struct {
		name   string
		mutate func(*models.PlatformRecordFilter)
		want   []string
	}{
		{"type A", func(f *models.PlatformRecordFilter) { f.RecordTypeID = []string{typeA.String()} }, []string{"A-X", "A-Y"}},
		{"state X", func(f *models.PlatformRecordFilter) { f.StateID = []string{stateX.String()} }, []string{"A-X", "B-X"}},
		{"type A and state X", func(f *models.PlatformRecordFilter) {
			f.RecordTypeID = []string{typeA.String()}
			f.StateID = []string{stateX.String()}
		}, []string{"A-X"}},
		{"types A and B", func(f *models.PlatformRecordFilter) { f.RecordTypeID = []string{typeA.String(), typeB.String()} }, []string{"A-X", "A-Y", "B-X"}},
		{"no filter", func(f *models.PlatformRecordFilter) {}, []string{"A-X", "A-Y", "B-X"}},
	}
	for _, c := range cases {
		if got := list(c.mutate); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestListSearchAndPeriod(t *testing.T) {
	db := platformRecordDB(t)
	repo := NewPlatformRecordRepository(db)
	typeID := uuid.New()
	due1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	due2 := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	platformListRec(t, repo, typeID, "S-1", func(r *models.PlatformRecord) { r.SubjectEn = "Road works"; r.DueDate = &due1 })
	platformListRec(t, repo, typeID, "S-2", func(r *models.PlatformRecord) { r.SubjectEn = "100% budget"; r.DueDate = &due2 })

	f := platformAdmin()
	f.Search = "road"
	got, _, err := repo.List(context.Background(), &f)
	if err != nil || !reflect.DeepEqual(platformRefs(got), []string{"S-1"}) {
		t.Errorf("search road: %v err %v", platformRefs(got), err)
	}
	f = platformAdmin()
	f.Search = "100%" // a wildcard in the term matches literally
	got, _, _ = repo.List(context.Background(), &f)
	if !reflect.DeepEqual(platformRefs(got), []string{"S-2"}) {
		t.Errorf("search 100%%: %v", platformRefs(got))
	}
	f = platformAdmin()
	f.Search = "%"
	if got, _, _ = repo.List(context.Background(), &f); len(got) != 1 {
		t.Errorf("search %%: got %v, want only the record containing a literal %%", platformRefs(got))
	}
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	f = platformAdmin()
	f.DueFrom = &from
	got, _, _ = repo.List(context.Background(), &f)
	if !reflect.DeepEqual(platformRefs(got), []string{"S-2"}) {
		t.Errorf("due_from: %v", platformRefs(got))
	}
}

func TestListPaginatesWithoutMutatingTheFilter(t *testing.T) {
	db := platformRecordDB(t)
	repo := NewPlatformRecordRepository(db)
	typeID := uuid.New()
	for _, ref := range []string{"P-1", "P-2", "P-3", "P-4", "P-5"} {
		platformListRec(t, repo, typeID, ref, nil)
	}

	f := platformAdmin() // Page and Limit zero: defaults apply
	got, total, err := repo.List(context.Background(), &f)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 5 || total != 5 {
		t.Errorf("defaults: %d rows total %d, want 5 and 5", len(got), total)
	}
	if f.Page != 0 || f.Limit != 0 {
		t.Errorf("List wrote defaults back into the filter: page %d limit %d", f.Page, f.Limit)
	}

	f = platformAdmin()
	f.Page, f.Limit, f.SortBy, f.SortDir = 2, 2, "reference", "asc"
	before := f
	got, total, err = repo.List(context.Background(), &f)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if want := []string{"P-3", "P-4"}; !reflect.DeepEqual(platformRefs(got), want) || total != 5 {
		t.Errorf("page 2 of 2: %v total %d, want %v total 5", platformRefs(got), total, want)
	}
	if !reflect.DeepEqual(f, before) {
		t.Errorf("List mutated the filter: %+v, was %+v", f, before)
	}

	// Reusing the filter for page 3 gives the last row, not a stale page.
	f.Page = 3
	got, _, _ = repo.List(context.Background(), &f)
	if want := []string{"P-5"}; !reflect.DeepEqual(platformRefs(got), want) {
		t.Errorf("page 3: %v, want %v", platformRefs(got), want)
	}

	// An out-of-range limit falls back to the default instead of fetching everything.
	f = platformAdmin()
	f.Limit = 1000
	got, _, _ = repo.List(context.Background(), &f)
	if len(got) != 5 || f.Limit != 1000 {
		t.Errorf("limit 1000: %d rows, filter limit %d", len(got), f.Limit)
	}
}

func TestListSortByIsAllowlisted(t *testing.T) {
	db := platformRecordDB(t)
	repo := NewPlatformRecordRepository(db)
	typeID := uuid.New()
	platformListRec(t, repo, typeID, "O-2", nil)
	platformListRec(t, repo, typeID, "O-1", nil)

	for _, bad := range []string{
		"values", "id; DROP TABLE platform_records", "reference DESC; --",
		"(SELECT 1)", "subject_ar", "created_at, reference", "REFERENCE",
	} {
		f := platformAdmin()
		f.SortBy = bad
		if _, _, err := repo.List(context.Background(), &f); err == nil {
			t.Errorf("sort_by %q was accepted, want an error", bad)
		}
	}
	f := platformAdmin()
	f.SortDir = "asc; DROP TABLE platform_records"
	if _, _, err := repo.List(context.Background(), &f); err == nil {
		t.Errorf("sort_dir injection was accepted")
	}
	if !db.Migrator().HasTable("platform_records") {
		t.Fatalf("platform_records is gone")
	}

	for _, c := range []struct{ by, dir, first string }{
		{"reference", "asc", "O-1"}, {"reference", "desc", "O-2"},
		{"reference", "", "O-2"}, {"created_at", "asc", "O-2"}, {"", "", "O-1"},
		{"updated_at", "desc", "O-1"},
	} {
		f := platformAdmin()
		f.SortBy, f.SortDir = c.by, c.dir
		got, _, err := repo.List(context.Background(), &f)
		if err != nil || len(got) != 2 || got[0].Reference != c.first {
			t.Errorf("sort %q %q: %v err %v, want first %s", c.by, c.dir, platformRefs(got), err, c.first)
		}
	}
}

func TestListAppliesRowLevelVisibility(t *testing.T) {
	db := platformRecordDB(t)
	repo := NewPlatformRecordRepository(db)
	// The type is CATALOGUED and its view code is held throughout: §7.11's
	// per-type gate is a separate clause (TestPlatformRecordListFiltersByTypePermission)
	// and this test is about visible_to. A caller holding no per-type code
	// sees an empty register whatever visible_to says, which would make every
	// assertion below pass for the wrong reason.
	typeID := platformCatalogueType(t, db, "platform_directive")
	held := []string{models.PlatformTypePermissionCode("platform_directive", models.PlatformTypePermissionView)}
	bodyA, bodyB := uuid.New(), uuid.New()
	platformListRec(t, repo, typeID, "OPEN", func(r *models.PlatformRecord) { r.Sensitivity = "public" })
	platformListRec(t, repo, typeID, "FOR-A", func(r *models.PlatformRecord) {
		r.Values = datatypes.JSON(`{"visible_to":"` + bodyA.String() + `"}`)
	})
	platformListRec(t, repo, typeID, "FOR-B", func(r *models.PlatformRecord) {
		r.Values = datatypes.JSON(`{"visible_to":"` + bodyB.String() + `"}`)
	})

	as := func(admin bool, bodies ...uuid.UUID) ([]string, int64) {
		f := models.PlatformRecordFilter{IsAdmin: admin, VisibleToDepartmentIDs: bodies, PermissionCodes: held, SortBy: "reference", SortDir: "asc"}
		got, total, err := repo.List(context.Background(), &f)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		return platformRefs(got), total
	}
	check := func(name string, got []string, total int64, want ...string) {
		t.Helper()
		if !reflect.DeepEqual(got, want) || total != int64(len(want)) {
			t.Errorf("%s: %v total %d, want %v", name, got, total, want)
		}
	}
	g, n := as(false, bodyA)
	check("body A", g, n, "FOR-A", "OPEN")
	g, n = as(false, bodyB)
	check("body B", g, n, "FOR-B", "OPEN")
	g, n = as(false, bodyA, bodyB)
	check("both bodies", g, n, "FOR-A", "FOR-B", "OPEN")
	g, n = as(false)
	check("no bodies", g, n, "OPEN")
	g, n = as(false, uuid.New())
	check("unrelated body", g, n, "OPEN")
	g, n = as(true)
	check("admin", g, n, "FOR-A", "FOR-B", "OPEN")

	// A filter cannot be used to reach a restricted row.
	f := models.PlatformRecordFilter{VisibleToDepartmentIDs: []uuid.UUID{bodyA}, PermissionCodes: held, Values: map[string]any{"visible_to": bodyB.String()}}
	if got, total, _ := repo.List(context.Background(), &f); len(got) != 0 || total != 0 {
		t.Errorf("values filter on visible_to leaked %v", platformRefs(got))
	}
}

func TestListCreatorAlwaysSeesTheirRestrictedRecord(t *testing.T) {
	db := platformRecordDB(t)
	repo := NewPlatformRecordRepository(db)
	// Catalogued and granted for the same reason as the test above: this one
	// is about the creator clause, not about §7.11's per-type gate.
	typeID := platformCatalogueType(t, db, "platform_directive")
	referred, office, stranger := uuid.New(), uuid.New(), uuid.New()
	// The Office issues a referral restricted to another body.
	platformListRec(t, repo, typeID, "REFERRAL", func(r *models.PlatformRecord) {
		r.CreatedByID = office
		r.Values = datatypes.JSON(`{"visible_to":"` + referred.String() + `"}`)
	})
	platformListRec(t, repo, typeID, "OPEN", nil)

	list := func(f models.PlatformRecordFilter) []string {
		f.SortBy, f.SortDir = "reference", "asc"
		f.PermissionCodes = []string{models.PlatformTypePermissionCode("platform_directive", models.PlatformTypePermissionView)}
		got, total, err := repo.List(context.Background(), &f)
		if err != nil || total != int64(len(got)) {
			t.Fatalf("list: total %d len %d err %v", total, len(got), err)
		}
		return platformRefs(got)
	}
	// Creator, in no referred body: sees it.
	if got := list(models.PlatformRecordFilter{UserID: office, VisibleToDepartmentIDs: []uuid.UUID{uuid.New()}}); !reflect.DeepEqual(got, []string{"OPEN", "REFERRAL"}) {
		t.Errorf("creator: %v, want OPEN and REFERRAL", got)
	}
	// Unrelated user, in neither set: does not.
	if got := list(models.PlatformRecordFilter{UserID: stranger}); !reflect.DeepEqual(got, []string{"OPEN"}) {
		t.Errorf("stranger: %v, want OPEN only", got)
	}
	// An unset UserID is not a creator of anything.
	if got := list(models.PlatformRecordFilter{}); !reflect.DeepEqual(got, []string{"OPEN"}) {
		t.Errorf("zero filter: %v, want OPEN only", got)
	}
	// The referred body still sees it.
	if got := list(models.PlatformRecordFilter{UserID: stranger, VisibleToDepartmentIDs: []uuid.UUID{referred}}); !reflect.DeepEqual(got, []string{"OPEN", "REFERRAL"}) {
		t.Errorf("referred body: %v", got)
	}
}
