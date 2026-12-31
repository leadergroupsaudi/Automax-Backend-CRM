package database

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

// The demo dataset is generated from a development database rather than
// written by hand, which makes it exactly the kind of file that rots quietly:
// a record dropped from it leaves the links that pointed at it dangling, and
// nothing complains until a seeded report renders a blank column on somebody's
// first boot. These checks read the embedded file and need no database.

func demoDoc(t *testing.T) crmDemoDoc {
	t.Helper()
	var doc crmDemoDoc
	if err := json.Unmarshal(crmDemoDataJSON, &doc); err != nil {
		t.Fatalf("demo dataset does not parse: %v", err)
	}
	if len(doc.Records) == 0 {
		t.Fatal("demo dataset holds no records")
	}
	return doc
}

func TestDemoDatasetReferencesAreUnique(t *testing.T) {
	doc := demoDoc(t)
	seen := map[string]string{}
	for _, r := range doc.Records {
		if r.Reference == "" {
			t.Errorf("record of type %s has no reference", r.Type)
			continue
		}
		if prev, dup := seen[r.Reference]; dup {
			// The unique index on (record_type_id, reference) would reject the
			// second one and roll the whole example back.
			t.Errorf("reference %s is used by both a %s and a %s", r.Reference, prev, r.Type)
		}
		seen[r.Reference] = r.Type
	}
}

func TestDemoDatasetRecordPointersResolve(t *testing.T) {
	doc := demoDoc(t)
	known := map[string]bool{}
	for _, r := range doc.Records {
		known[r.Reference] = true
	}

	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch t2 := v.(type) {
		case string:
			if ref, ok := strings.CutPrefix(t2, "@ref:"); ok && !known[ref] {
				t.Errorf("%s points at record %s, which the dataset does not define", path, ref)
			}
		case []any:
			for _, item := range t2 {
				walk(path, item)
			}
		case map[string]any:
			for k, item := range t2 {
				walk(path+"."+k, item)
			}
		}
	}
	for _, r := range doc.Records {
		for k, v := range r.Values {
			walk(r.Reference+"."+k, v)
		}
	}

	for _, l := range doc.Links {
		if !known[l.FromRef] {
			t.Errorf("link %s starts at %s, which the dataset does not define", l.Key, l.FromRef)
		}
		if !known[l.ToRef] {
			t.Errorf("link %s ends at %s, which the dataset does not define", l.Key, l.ToRef)
		}
	}
}

// Every record carries a workflow state code. A record with no state sits in
// no stage, where no pipeline or funnel report would ever find it - which is
// the one thing this example exists to demonstrate.
func TestDemoDatasetRecordsCarryAState(t *testing.T) {
	for _, r := range demoDoc(t).Records {
		if r.State == "" {
			t.Errorf("%s (%s) has no workflow state", r.Reference, r.Type)
		}
	}
}

// The reference counters have to sit at or above the highest reference the
// example writes, or the next record a user creates is handed one that is
// already taken.
func TestDemoDatasetSequencesCoverItsReferences(t *testing.T) {
	doc := demoDoc(t)
	if len(doc.Sequences) == 0 {
		t.Fatal("demo dataset restores no reference sequences")
	}
	highest := map[string]int64{}
	for _, r := range doc.Records {
		parts := strings.Split(r.Reference, "-")
		n, ok := parseDemoTail(parts)
		if !ok {
			continue
		}
		prefix := parts[0]
		if n > highest[prefix] {
			highest[prefix] = n
		}
	}
	for prefix, want := range highest {
		var got int64 = -1
		for _, s := range doc.Sequences {
			if strings.HasPrefix(s.Scope, prefix+"-") {
				if s.Seq > got {
					got = s.Seq
				}
			}
		}
		if got < 0 {
			t.Errorf("references beginning %s- reach %d but no sequence is restored for them", prefix, want)
			continue
		}
		if got < want {
			t.Errorf("references beginning %s- reach %d but the restored sequence stops at %d", prefix, want, got)
		}
	}
}

// parseDemoTail reads the numeric tail of a reference such as
// LEAD-2026-00015, returning false for anything that is not all digits.
func parseDemoTail(parts []string) (int64, bool) {
	tail := parts[len(parts)-1]
	if tail == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(tail, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// A link row and the field value behind it say the same thing twice: the
// record's `values` hold the target's id, and platform_record_links holds a
// row for it. The file is written with the rows derived from the values, so
// the only way they can disagree is an edit to one and not the other - and
// then a register shows the deal under one account while a report that reads
// the links shows it under another.
func TestDemoDatasetLinksRestateAValue(t *testing.T) {
	doc := demoDoc(t)
	byRef := map[string]crmDemoRecord{}
	for _, r := range doc.Records {
		byRef[r.Reference] = r
	}
	for _, l := range doc.Links {
		from, ok := byRef[l.FromRef]
		if !ok {
			continue // TestDemoDatasetRecordPointersResolve reports this
		}
		found := false
		for _, v := range from.Values {
			if s, isStr := v.(string); isStr && s == "@ref:"+l.ToRef {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("link %s ties %s to %s, but no field of %s names %s",
				l.Key, l.FromRef, l.ToRef, l.FromRef, l.ToRef)
		}
	}

	// Every crm_f_* link type is cardinality "one". Two rows of the same type
	// from the same record leave the engine to pick one, and it picks the
	// oldest - so the next edit of that field re-points the wrong row.
	seen := map[[2]string]bool{}
	for _, l := range doc.Links {
		k := [2]string{l.FromRef, l.Key}
		if seen[k] {
			t.Errorf("%s has two %s links", l.FromRef, l.Key)
		}
		seen[k] = true
	}
}

// The example exists to make the seeded reports say something. A pipeline
// where one account holds most of the deals, or they all close on one day,
// renders fine and demonstrates nothing: every grouping collapses to a single
// bar. These bounds are deliberately loose - they catch a dataset that has
// drifted back to a single customer, not one that is merely uneven.
func TestDemoDatasetSpreadsTheFunnel(t *testing.T) {
	doc := demoDoc(t)
	accounts, stages, closes := map[string]int{}, map[string]int{}, map[int]int{}
	total := 0
	for _, r := range doc.Records {
		if r.Type != "crm_opportunity" {
			continue
		}
		total++
		stages[r.State]++
		if a, ok := r.Values["account"].(string); ok {
			accounts[a]++
		}
		if r.DueDays != nil {
			closes[*r.DueDays]++
		}
	}
	if total == 0 {
		t.Fatal("the example holds no opportunities")
	}
	limit := total/3 + 1
	for account, n := range accounts {
		if n > limit {
			t.Errorf("%d of %d deals sit on account %s; no account should hold more than %d",
				n, total, account, limit)
		}
	}
	for day, n := range closes {
		if n > limit {
			t.Errorf("%d of %d deals close on day %+d; no single date should carry more than %d",
				n, total, day, limit)
		}
	}
	if len(stages) < 5 {
		t.Errorf("the deals occupy only %d stages (%v); a pipeline report needs the ladder", len(stages), stages)
	}

	leadStates := map[string]int{}
	for _, r := range doc.Records {
		if r.Type == "crm_lead" {
			leadStates[r.State]++
		}
	}
	if len(leadStates) < 5 {
		t.Errorf("the leads occupy only %d states (%v); the funnel report needs the stages", len(leadStates), leadStates)
	}
}

// "Closed deals - won and lost" has a column for why. A closed deal with no
// reason recorded leaves that column empty for its row, which reads as a
// report that cannot find the field rather than as data nobody filled in.
func TestDemoDatasetClosedDealsRecordWhy(t *testing.T) {
	for _, r := range demoDoc(t).Records {
		if r.Type != "crm_opportunity" {
			continue
		}
		switch r.State {
		case "won":
			if r.Values["win_reason"] == nil {
				t.Errorf("%s was won with no win_reason", r.Reference)
			}
			if r.Values["final_value"] == nil {
				t.Errorf("%s was won with no final_value", r.Reference)
			}
		case "lost":
			if r.Values["lost_reason"] == nil {
				t.Errorf("%s was lost with no lost_reason", r.Reference)
			}
		default:
			continue
		}
		if r.ClosedDays == nil {
			t.Errorf("%s is in a closed state but has no closed_days", r.Reference)
		}
	}
}

// due_time and closed_time are read with time.Parse at seed time; a typo in
// one would fail the whole example on somebody's first boot.
func TestDemoDatasetTimesOfDayParse(t *testing.T) {
	for _, r := range demoDoc(t).Records {
		if _, err := crmDemoClock(r.DueTime); err != nil {
			t.Errorf("%s due_time: %v", r.Reference, err)
		}
		if _, err := crmDemoClock(r.ClosedTime); err != nil {
			t.Errorf("%s closed_time: %v", r.Reference, err)
		}
		if r.DueTime != "" && r.DueDays == nil {
			t.Errorf("%s sets a due_time but no due_days, so the clock is dropped", r.Reference)
		}
		if r.ClosedTime != "" && r.ClosedDays == nil {
			t.Errorf("%s sets a closed_time but no closed_days, so the clock is dropped", r.Reference)
		}
	}
}
