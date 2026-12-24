package services

import (
	"context"

	"github.com/automax/backend/internal/models"
	"gorm.io/datatypes"
)

// PlatformTrackerItemKey marks a record type whose records are FOLLOW-UPS:
// work somebody has committed to do by a date, which belongs in the one list
// that crosses every register (GET /platform-records/tracker).
const PlatformTrackerItemKey = models.PlatformTrackerItemCapability

// platformTrackerItemCapability is a marker. It runs no behaviour, and that is
// deliberate: which registers feed the follow-up list is CONFIGURATION, and the
// capabilities blob is the only per-type configuration the engine has. The
// alternative was the list of type keys the tracker used to carry in Go —
// "platform_assignment" and "platform_task" — which is why the follow-up list
// was empty in every deployment that did not seed those two types, this one
// included: the page was in the navigation and answered 0 records, forever.
//
// Marking it instead of naming it means a deployment that adds a register with
// deadlines gets it in the list by configuring the type, not by editing a
// constant and rebuilding.
//
// It still has to be REGISTERED, because a record type enabling a capability
// nothing registered is refused — which is what makes a typo here loud.
type platformTrackerItemCapability struct {
	platformConstrainsNoWorkflow
}

func NewPlatformTrackerItemCapability() Capability {
	return &platformTrackerItemCapability{}
}

func (c *platformTrackerItemCapability) Key() string { return PlatformTrackerItemKey }

func (c *platformTrackerItemCapability) Derive(context.Context, PlatformCapabilityReader, *models.PlatformRecord, datatypes.JSON) (map[string]any, error) {
	return nil, nil
}

func (c *platformTrackerItemCapability) Validate(context.Context, PlatformCapabilityReader, *models.PlatformRecord, datatypes.JSON) (map[string]string, error) {
	return nil, nil
}

func (c *platformTrackerItemCapability) OnTransition(context.Context, PlatformCapabilityReader, *models.PlatformRecord, *models.WorkflowTransition, datatypes.JSON) error {
	return nil
}

func (c *platformTrackerItemCapability) Timers(context.Context, PlatformCapabilityReader, *models.PlatformRecord, datatypes.JSON) ([]models.PlatformTimer, error) {
	return nil, nil
}

// It writes nothing, so it reserves nothing.
func (c *platformTrackerItemCapability) ReservedKeys(datatypes.JSON) ([]string, error) {
	return nil, nil
}
