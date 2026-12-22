package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/pkg/i18n"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

const PlatformSupportRequestKey = "support_request"

type platformSupportRequestCapability struct {
	platformReservesNoKeys
	platformConstrainsNoWorkflow
}

type platformSupportRequestConfig struct {
	TaskTypeKey  string `json:"task_type_key"`
	AssistantKey string `json:"assistant_key"`
	NeededByKey  string `json:"needed_by_key"`
	OwnerKey     string `json:"owner_key"`
}

func NewPlatformSupportRequestCapability() Capability { return &platformSupportRequestCapability{} }

func (c *platformSupportRequestCapability) Key() string { return PlatformSupportRequestKey }

func (c *platformSupportRequestCapability) parse(cfg datatypes.JSON) (platformSupportRequestConfig, error) {
	var out platformSupportRequestConfig
	if len(bytes.TrimSpace(cfg)) == 0 {
		return out, fmt.Errorf("support_request: config is required (task_type_key, assistant_key)")
	}
	dec := json.NewDecoder(bytes.NewReader(cfg))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("support_request: bad config: %w", err)
	}
	out.TaskTypeKey = strings.TrimSpace(out.TaskTypeKey)
	out.AssistantKey = strings.TrimSpace(out.AssistantKey)
	if out.TaskTypeKey == "" || out.AssistantKey == "" {
		return out, fmt.Errorf("support_request: config needs task_type_key and assistant_key")
	}
	if out.NeededByKey == "" {
		out.NeededByKey = "needed_by"
	}
	if out.OwnerKey == "" {
		out.OwnerKey = "owner"
	}
	return out, nil
}

func platformSupportUserID(v any) *uuid.UUID {
	s := strings.TrimSpace(platformString(v))
	if s == "" {
		return nil
	}
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil {
		return nil
	}
	return &id
}

func (c *platformSupportRequestCapability) Validate(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]string, error) {
	conf, err := c.parse(cfg)
	if err != nil {
		return nil, err
	}
	stored, err := read.Record(ctx, rec.ID)
	if err != nil {
		return nil, fmt.Errorf("support_request: load stored record: %w", err)
	}
	if stored != nil {
		return nil, nil
	}
	if rec.ParentRecordID == nil {
		return map[string]string{"parent_record_id": i18n.T(ctx, "platform_support_needs_task")}, nil
	}
	task, err := read.Record(ctx, *rec.ParentRecordID)
	if err != nil {
		return nil, fmt.Errorf("support_request: load task: %w", err)
	}
	taskType, err := read.RecordType(ctx, conf.TaskTypeKey)
	if err != nil {
		return nil, fmt.Errorf("support_request: %w", err)
	}
	if taskType == nil {
		return nil, fmt.Errorf("support_request: task_type_key %q names no record type", conf.TaskTypeKey)
	}
	if task == nil || task.RecordTypeID != taskType.ID {
		return map[string]string{"parent_record_id": i18n.T(ctx, "platform_support_needs_task")}, nil
	}

	mine := platformFlattenStored(rec)
	errs := map[string]string{}

	if assistant := platformSupportUserID(mine[conf.AssistantKey]); assistant != nil {
		taskValues := platformFlattenStored(task)
		owner := platformSupportUserID(taskValues[conf.OwnerKey])
		if owner == nil {
			owner = task.AssignedUserID
		}
		if owner == nil {
			id := rec.CreatedByID
			owner = &id
		}
		headed, err := read.HeadedBodies(ctx, *assistant)
		if err != nil {
			return nil, fmt.Errorf("support_request: read the assistant's departments: %w", err)
		}
		switch {
		case *assistant == *owner || *assistant == rec.CreatedByID:
			errs[conf.AssistantKey] = i18n.T(ctx, "platform_support_assistant_self")
		case len(headed) == 0:
			errs[conf.AssistantKey] = i18n.T(ctx, "platform_support_assistant_not_head")
		default:
			reports, err := read.ReportsTo(ctx, *assistant, *owner)
			if err != nil {
				return nil, fmt.Errorf("support_request: check reporting line: %w", err)
			}
			if reports {
				errs[conf.AssistantKey] = i18n.T(ctx, "platform_support_assistant_reports")
				break
			}
			ownerHeaded, err := read.HeadedBodies(ctx, *owner)
			if err != nil {
				return nil, fmt.Errorf("support_request: read the owner's departments: %w", err)
			}
			if platformSupportSameBody(headed, ownerHeaded) {
				errs[conf.AssistantKey] = i18n.T(ctx, "platform_support_assistant_same_body")
			}
		}

		if due := platformParseDay(platformFlattenStored(task)["due_date"]); due != nil {
			if needed := platformParseDay(mine[conf.NeededByKey]); needed != nil && needed.After(*due) {
				errs[conf.NeededByKey] = i18n.Tf(ctx, "platform_support_needed_after_task", platformDay(due))
			}
		}
	}

	if len(errs) == 0 {
		return nil, nil
	}
	return errs, nil
}

func platformSupportSameBody(a, b []uuid.UUID) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

func (c *platformSupportRequestCapability) Derive(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) (map[string]any, error) {
	if _, err := c.parse(cfg); err != nil {
		return nil, err
	}
	return nil, nil
}

func (c *platformSupportRequestCapability) OnTransition(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, t *models.WorkflowTransition, cfg datatypes.JSON) error {
	return nil
}

func (c *platformSupportRequestCapability) Timers(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, cfg datatypes.JSON) ([]models.PlatformTimer, error) {
	return nil, nil
}
