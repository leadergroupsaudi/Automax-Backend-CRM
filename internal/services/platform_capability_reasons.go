package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/pkg/i18n"
	"gorm.io/datatypes"
)

const (
	PlatformLateReasonKey      = "late_reason"
	PlatformReasonedChangesKey = "reasoned_changes"
)

type platformUpdateGuard interface {
	CheckUpdate(ctx context.Context, rec *models.PlatformRecord, before, after, submitted map[string]any, cfg datatypes.JSON) (map[string]string, error)
}

func platformCapabilitiesCheckUpdate(ctx context.Context, caps []PlatformEnabledCapability, rec *models.PlatformRecord, before, after, submitted map[string]any) (map[string]string, error) {
	out := map[string]string{}
	if platformIsSystemRun(ctx) {
		return out, nil
	}
	for _, c := range caps {
		guard, ok := c.Capability.(platformUpdateGuard)
		if !ok {
			continue
		}
		errs, err := guard.CheckUpdate(ctx, rec, before, after, submitted, c.Config)
		if err != nil {
			return nil, fmt.Errorf("capability %q: %w", c.Key(), err)
		}
		out = platformMergeFieldErrors(out, errs)
	}
	return out, nil
}

func platformDecodeConfig(cfg datatypes.JSON, into any) error {
	if len(bytes.TrimSpace(cfg)) == 0 {
		return fmt.Errorf("config is required")
	}
	dec := json.NewDecoder(bytes.NewReader(cfg))
	dec.DisallowUnknownFields()
	return dec.Decode(into)
}

func platformFilled(v any) bool {
	if v == nil {
		return false
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s) != ""
	}
	return true
}

func PlatformRecordLate(rec *models.PlatformRecord) bool {
	if rec == nil || rec.DueDate == nil || rec.ClosedAt != nil {
		return false
	}
	return platformSLANow().UTC().Format("2006-01-02") > platformDueDay(rec.DueDate)
}

type platformLateReasonConfig struct {
	ReasonKey   string   `json:"reason_key"`
	ActionKey   string   `json:"action_key"`
	Transitions []string `json:"transitions"`
}

type platformLateReasonCapability struct {
	platformConfigOnlyCapability
}

func NewPlatformLateReasonCapability() Capability {
	return &platformLateReasonCapability{platformConfigOnlyCapability{key: PlatformLateReasonKey, parse: func(cfg datatypes.JSON) error {
		_, err := platformParseLateReason(cfg)
		return err
	}}}
}

func platformParseLateReason(cfg datatypes.JSON) (platformLateReasonConfig, error) {
	var conf platformLateReasonConfig
	if err := platformDecodeConfig(cfg, &conf); err != nil {
		return conf, fmt.Errorf("%s: %w", PlatformLateReasonKey, err)
	}
	if conf.ReasonKey == "" || conf.ActionKey == "" {
		return conf, fmt.Errorf("%s: reason_key and action_key are required", PlatformLateReasonKey)
	}
	return conf, nil
}

func platformLateReasonErrors(ctx context.Context, conf platformLateReasonConfig, rec *models.PlatformRecord, values map[string]any) map[string]string {
	if !PlatformRecordLate(rec) {
		return nil
	}
	day := platformDueDay(rec.DueDate)
	errs := map[string]string{}
	if !platformFilled(values[conf.ReasonKey]) {
		errs[conf.ReasonKey] = i18n.Tf(ctx, "platform_late_reason_missing", day)
	}
	if !platformFilled(values[conf.ActionKey]) {
		errs[conf.ActionKey] = i18n.Tf(ctx, "platform_late_action_missing", day)
	}
	return errs
}

func (c *platformLateReasonCapability) CheckUpdate(ctx context.Context, rec *models.PlatformRecord, before, after, submitted map[string]any, cfg datatypes.JSON) (map[string]string, error) {
	conf, err := platformParseLateReason(cfg)
	if err != nil {
		return nil, err
	}
	return platformLateReasonErrors(ctx, conf, rec, after), nil
}

func (c *platformLateReasonCapability) OnTransition(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, t *models.WorkflowTransition, cfg datatypes.JSON) error {
	conf, err := platformParseLateReason(cfg)
	if err != nil || t == nil || platformIsSystemRun(ctx) || !platformHas(conf.Transitions, t.Code) {
		return err
	}
	return platformValidationError(platformLateReasonErrors(ctx, conf, rec, platformFlattenStored(rec)))
}

type platformReasonedChangesConfig struct {
	ReasonKey string   `json:"reason_key"`
	DateKeys  []string `json:"date_keys"`
	OwnerKeys []string `json:"owner_keys"`
	ScopeKeys []string `json:"scope_keys"`
}

type platformReasonedChangesCapability struct {
	platformConfigOnlyCapability
}

func NewPlatformReasonedChangesCapability() Capability {
	return &platformReasonedChangesCapability{platformConfigOnlyCapability{key: PlatformReasonedChangesKey, parse: func(cfg datatypes.JSON) error {
		_, err := platformParseReasonedChanges(cfg)
		return err
	}}}
}

func platformParseReasonedChanges(cfg datatypes.JSON) (platformReasonedChangesConfig, error) {
	var conf platformReasonedChangesConfig
	if err := platformDecodeConfig(cfg, &conf); err != nil {
		return conf, fmt.Errorf("%s: %w", PlatformReasonedChangesKey, err)
	}
	if conf.ReasonKey == "" || len(conf.DateKeys)+len(conf.OwnerKeys)+len(conf.ScopeKeys) == 0 {
		return conf, fmt.Errorf("%s: reason_key and at least one watched key are required", PlatformReasonedChangesKey)
	}
	return conf, nil
}

func platformComparable(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		s := strings.TrimSpace(x)
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t.UTC().Format("2006-01-02")
		}
		if len(s) >= 10 {
			if t, err := time.Parse("2006-01-02", s[:10]); err == nil && (len(s) == 10 || s[10] == 'T' || s[10] == ' ') {
				return t.Format("2006-01-02")
			}
		}
		return s
	case time.Time:
		return x.UTC().Format("2006-01-02")
	case *time.Time:
		if x == nil {
			return ""
		}
		return x.UTC().Format("2006-01-02")
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func (c *platformReasonedChangesCapability) CheckUpdate(ctx context.Context, rec *models.PlatformRecord, before, after, submitted map[string]any, cfg datatypes.JSON) (map[string]string, error) {
	conf, err := platformParseReasonedChanges(cfg)
	if err != nil {
		return nil, err
	}
	var changed []string
	for _, group := range []struct {
		keys []string
		key  string
	}{{conf.DateKeys, "platform_change_kind_date"}, {conf.OwnerKeys, "platform_change_kind_owner"}, {conf.ScopeKeys, "platform_change_kind_scope"}} {
		for _, k := range group.keys {
			old := platformComparable(before[k])
			if old != "" && old != platformComparable(after[k]) {
				changed = append(changed, i18n.T(ctx, group.key))
				break
			}
		}
	}
	if len(changed) == 0 {
		return nil, nil
	}
	given := submitted[conf.ReasonKey]
	if platformFilled(given) && platformComparable(given) != platformComparable(before[conf.ReasonKey]) {
		return nil, nil
	}
	return map[string]string{conf.ReasonKey: i18n.Tf(ctx, "platform_change_reason_missing", strings.Join(changed, i18n.T(ctx, "platform_change_kind_join")))}, nil
}

func platformLateOnlyFieldKeys(caps []PlatformEnabledCapability, rec *models.PlatformRecord, transitionCode string) map[string]bool {
	if PlatformRecordLate(rec) {
		return nil
	}
	var keys map[string]bool
	for _, c := range caps {
		if c.Key() != PlatformLateReasonKey {
			continue
		}
		var conf platformLateReasonConfig
		if err := platformDecodeConfig(c.Config, &conf); err != nil {
			continue
		}
		for _, code := range conf.Transitions {
			if code != transitionCode {
				continue
			}
			if keys == nil {
				keys = map[string]bool{}
			}
			for _, k := range []string{conf.ReasonKey, conf.ActionKey} {
				if k != "" {
					keys[k] = true
				}
			}
		}
	}
	return keys
}

func platformWithoutFieldChanges(changes []models.TransitionFieldChange, keys map[string]bool) []models.TransitionFieldChange {
	if len(keys) == 0 {
		return changes
	}
	out := make([]models.TransitionFieldChange, 0, len(changes))
	for _, fc := range changes {
		if !keys[fc.FieldName] {
			out = append(out, fc)
		}
	}
	return out
}
