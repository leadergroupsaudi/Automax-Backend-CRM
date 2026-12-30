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
