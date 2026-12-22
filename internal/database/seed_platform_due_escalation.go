package database

import (
	"encoding/json"
	"fmt"
	"log"

	"github.com/automax/backend/internal/models"
	"gorm.io/gorm"
)

const (
	platformDueEscalationStepKey       = "dir_drf_due_escalation"
	platformDueEscalationCapabilityKey = "due_escalation"
	// days after the due date for escalation levels 1, 2 and 3 (CFF 5.5)
	platformDueEscalationConfig = `{"days":[3,7,14]}`
)

// platformEnableDueEscalation turns due_escalation on for decisions and assignments, and sets the
// level timers for the open records already there. It runs after the DIR/DRF rework, because
// that rewrites their capabilities.
func platformEnableDueEscalation(tx *gorm.DB) error {
	var conf struct {
		Days []int `json:"days"`
	}
	if err := json.Unmarshal([]byte(platformDueEscalationConfig), &conf); err != nil {
		return fmt.Errorf("read %s config: %w", platformDueEscalationCapabilityKey, err)
	}
	for _, typeKey := range platformDueAlertTypeKeys {
		typeID, added, err := platformAddCapability(tx, typeKey, platformDueEscalationCapabilityKey, platformDueEscalationConfig)
		if err != nil {
			return err
		}
		if !added {
			continue
		}
		var timers int64
		for i, days := range conf.Days {
			payload, err := json.Marshal(map[string]any{"level": i + 1, "days": conf.Days})
			if err != nil {
				return fmt.Errorf("encode %s payload: %w", platformDueEscalationCapabilityKey, err)
			}
			res := tx.Exec(`INSERT INTO platform_timers (id, record_id, record_type_id, fire_at, capability_key, payload, status, created_at)
				SELECT gen_random_uuid(), r.id, r.record_type_id, r.due_date + make_interval(days => ?), ?, CAST(? AS jsonb), ?, NOW()
				FROM platform_records r
				WHERE r.record_type_id = ? AND r.deleted_at IS NULL AND r.closed_at IS NULL AND r.due_date IS NOT NULL`,
				days, platformDueEscalationCapabilityKey, string(payload), models.PlatformTimerPending, typeID)
			if res.Error != nil {
				return fmt.Errorf("set escalation level %d on existing %s records: %w", i+1, typeKey, res.Error)
			}
			timers += res.RowsAffected
		}
		log.Printf("EO DIR/DRF seed: %s now enables %s (%d level timer(s) set)", typeKey, platformDueEscalationCapabilityKey, timers)
	}
	return nil
}
