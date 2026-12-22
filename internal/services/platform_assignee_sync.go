package services

import (
	"github.com/automax/backend/internal/models"
	"github.com/google/uuid"
)

var platformAssigneeSourceKeys = map[string][]string{
	"platform_assignment": {"assignment_owner", "supporting_user"},
	"platform_task":       {"owner"},
}

func platformSyncAssignee(typeKey string, before map[string]any, rec *models.PlatformRecord) {
	keys, ok := platformAssigneeSourceKeys[typeKey]
	if !ok || rec == nil {
		return
	}
	values := platformDecodeValues(rec.Values)
	var owner, was *uuid.UUID
	for _, key := range keys {
		if owner = platformNoticeID(values[key]); owner != nil {
			break
		}
	}
	if owner == nil {
		return
	}
	for _, key := range keys {
		if was = platformNoticeID(before[key]); was != nil {
			break
		}
	}
	changed := before == nil || !platformNoticeSameID(was, owner)
	if changed || rec.AssignedUserID == nil {
		id := *owner
		rec.AssignedUserID = &id
	}
}
