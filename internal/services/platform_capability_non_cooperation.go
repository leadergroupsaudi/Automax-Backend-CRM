package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/pkg/i18n"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

const PlatformNonCooperationKey = "non_cooperation"

type platformNonCooperationConfig struct {
	Transitions    []string `json:"transitions"`
	RequestKey     string   `json:"request_key"`
	ContactKey     string   `json:"contact_key"`
	RequestTypeKey string   `json:"request_type_key"`
	ApprovedStates []string `json:"approved_states"`
	OwnerKey       string   `json:"owner_key"`
}

type platformNonCooperationCapability struct {
	platformConfigOnlyCapability
}

func NewPlatformNonCooperationCapability() Capability {
	return &platformNonCooperationCapability{platformConfigOnlyCapability{key: PlatformNonCooperationKey, parse: func(cfg datatypes.JSON) error {
		_, err := platformParseNonCooperation(cfg)
		return err
	}}}
}

func platformParseNonCooperation(cfg datatypes.JSON) (platformNonCooperationConfig, error) {
	var conf platformNonCooperationConfig
	if err := platformDecodeConfig(cfg, &conf); err != nil {
		return conf, fmt.Errorf("%s: %w", PlatformNonCooperationKey, err)
	}
	if len(conf.Transitions) == 0 || conf.RequestKey == "" || conf.ContactKey == "" || conf.RequestTypeKey == "" || len(conf.ApprovedStates) == 0 {
		return conf, fmt.Errorf("%s: transitions, request_key, contact_key, request_type_key and approved_states are required", PlatformNonCooperationKey)
	}
	if conf.OwnerKey == "" {
		conf.OwnerKey = "owner"
	}
	return conf, nil
}

func platformSupportContactPrefix(reference string) string {
	return fmt.Sprintf("Contact recorded (%s, ", reference)
}

func platformTaskOwner(task *models.PlatformRecord, ownerKey string) uuid.UUID {
	if id := platformSupportUserID(platformFlattenStored(task)[ownerKey]); id != nil {
		return *id
	}
	if task.AssignedUserID != nil {
		return *task.AssignedUserID
	}
	return task.CreatedByID
}

func (c *platformNonCooperationCapability) OnTransition(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, t *models.WorkflowTransition, cfg datatypes.JSON) error {
	conf, err := platformParseNonCooperation(cfg)
	if err != nil || t == nil || platformIsSystemRun(ctx) || !platformHas(conf.Transitions, t.Code) {
		return err
	}
	actor, _ := ctx.Value(platformActorCtxKey{}).(*models.User)
	if actor == nil || actor.ID != platformTaskOwner(rec, conf.OwnerKey) {
		return platformValidationError(map[string]string{"transition": i18n.T(ctx, "platform_noncoop_owner_only")})
	}
	bag := platformDecodeValues(rec.Values)
	reqID := platformSupportUserID(bag[conf.RequestKey])
	if reqID == nil {
		return platformValidationError(map[string]string{conf.RequestKey: i18n.T(ctx, "platform_noncoop_request_missing")})
	}
	req, err := read.Record(ctx, *reqID)
	if err != nil {
		return fmt.Errorf("%s: load support request: %w", PlatformNonCooperationKey, err)
	}
	reqType, err := read.RecordType(ctx, conf.RequestTypeKey)
	if err != nil {
		return fmt.Errorf("%s: %w", PlatformNonCooperationKey, err)
	}
	if reqType == nil {
		return fmt.Errorf("%s: request_type_key %q names no record type", PlatformNonCooperationKey, conf.RequestTypeKey)
	}
	if req == nil || req.RecordTypeID != reqType.ID || req.ParentRecordID == nil || *req.ParentRecordID != rec.ID {
		return platformValidationError(map[string]string{conf.RequestKey: i18n.T(ctx, "platform_noncoop_request_not_this_task")})
	}
	state, err := read.StateCode(ctx, req.StateID)
	if err != nil {
		return fmt.Errorf("%s: read support request state: %w", PlatformNonCooperationKey, err)
	}
	if !platformHas(conf.ApprovedStates, state) {
		return platformValidationError(map[string]string{conf.RequestKey: i18n.Tf(ctx, "platform_noncoop_request_not_approved", req.Reference)})
	}
	entries, err := read.History(ctx, rec.ID, rec.RecordTypeID)
	if err != nil {
		return fmt.Errorf("%s: read task history: %w", PlatformNonCooperationKey, err)
	}
	prefix := platformSupportContactPrefix(req.Reference)
	var contact *models.PlatformRecordHistoryEntry
	for i := range entries {
		if strings.HasPrefix(entries[i].Comment, prefix) {
			contact = &entries[i]
			break
		}
	}
	if contact == nil {
		return platformValidationError(map[string]string{conf.RequestKey: i18n.Tf(ctx, "platform_noncoop_no_contact", req.Reference)})
	}
	bag[conf.ContactKey] = fmt.Sprintf("%s: %s", contact.CreatedAt.UTC().Format("2006-01-02 15:04 UTC"), contact.Comment)
	raw, err := json.Marshal(bag)
	if err != nil {
		return fmt.Errorf("%s: encode values: %w", PlatformNonCooperationKey, err)
	}
	rec.Values = raw
	return nil
}

func (c *platformNonCooperationCapability) CheckUpdate(ctx context.Context, rec *models.PlatformRecord, before, after, submitted map[string]any, cfg datatypes.JSON) (map[string]string, error) {
	conf, err := platformParseNonCooperation(cfg)
	if err != nil {
		return nil, err
	}
	errs := map[string]string{}
	for _, k := range []string{conf.RequestKey, conf.ContactKey} {
		if _, sent := submitted[k]; sent && platformComparable(before[k]) != platformComparable(after[k]) {
			errs[k] = i18n.T(ctx, "platform_noncoop_set_by_report")
		}
	}
	return errs, nil
}
