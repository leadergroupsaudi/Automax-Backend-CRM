package handlers

import (
	"sync"
	"testing"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/services"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// The capability registry is process-wide and seals itself, so it is filled
// exactly once for this package's tests.
var platformTrackerCapsOnce sync.Once

func platformTrackerRegisterCaps() {
	platformTrackerCapsOnce.Do(services.RegisterPlatformCapabilities)
}

func platformTrackerType(key string, caps string, abstract bool) models.PlatformRecordType {
	if caps == "" {
		caps = "[]"
	}
	return models.PlatformRecordType{
		ID:           uuid.New(),
		Key:          key,
		IsAbstract:   abstract,
		Capabilities: datatypes.JSON(caps),
	}
}

// Which registers feed the follow-up list is read from each TYPE, so a
// deployment whose registers are not the Executive Office's still has one.
// Before this, the list named two type keys in Go and answered zero records
// for every deployment that did not seed them.
func TestTheFollowUpListIsGatheredFromTheTypesThatSayTheyAreOne(t *testing.T) {
	platformTrackerRegisterCaps()

	for _, tc := range []struct {
		name string
		rt   models.PlatformRecordType
		want bool
	}{
		{
			name: "a type marked as a follow-up is one",
			rt:   platformTrackerType("crm_task", `[{"key":"tracker_item"}]`, false),
			want: true,
		},
		{
			name: "the mark survives alongside other capabilities",
			rt:   platformTrackerType("crm_meeting", `[{"key":"tracker_item"},{"key":"due_warning","config":{"days":[1]}}]`, false),
			want: true,
		},
		{
			// A due date is not a commitment: an opportunity's is the date it
			// is expected to close, which nobody promised to act on.
			name: "a type that only warns about its due date is not one",
			rt:   platformTrackerType("crm_opportunity", `[{"key":"due_warning","config":{"days":[7,3]}}]`, false),
			want: false,
		},
		{
			name: "an unmarked type is not one",
			rt:   platformTrackerType("crm_account", "", false),
			want: false,
		},
		{
			// Nothing is ever filed against an abstract type, so it would
			// contribute an empty register and a name nobody recognises.
			name: "an abstract type is never one, even marked",
			rt:   platformTrackerType("crm_base", `[{"key":"tracker_item"}]`, true),
			want: false,
		},
		{
			// The two keys the handler used to name. An Executive Office
			// database that predates the capability must keep the list it
			// already had, before anything re-seeds it.
			name: "an unmarked EO assignment is still one",
			rt:   platformTrackerType(platformTrackerAssignmentType, "", false),
			want: true,
		},
		{
			name: "an unmarked EO task is still one",
			rt:   platformTrackerType(platformTrackerTaskType, "", false),
			want: true,
		},
		{
			// It must not take the whole list down with it.
			name: "a type whose capabilities do not parse is left out, not fatal",
			rt:   platformTrackerType("crm_broken", `{"key":"tracker_item"}`, false),
			want: false,
		},
		{
			name: "a type naming a capability nothing registered is left out",
			rt:   platformTrackerType("crm_unknown", `[{"key":"no_such_capability"}]`, false),
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := platformIsTrackerItem(tc.rt); got != tc.want {
				t.Fatalf("platformIsTrackerItem(%q) = %v, want %v", tc.rt.Key, got, tc.want)
			}
		})
	}
}
