package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/pkg/i18n"
	"gorm.io/datatypes"
)

const PlatformNonCoopMeetingKey = "noncoop_meeting"

const (
	platformNonCoopReported    = "reported"
	platformNonCoopSummoned    = "summoned"
	platformNonCoopResolved    = "resolved"
	platformNonCoopNotResolved = "not_resolved"
	platformNonCoopEscalated   = "escalated"
	platformNonCoopHEDirected  = "he_directed"
)

type platformNonCoopMeetingConfig struct {
	StatusKey    string   `json:"status_key"`
	RequestKey   string   `json:"request_key"`
	AssistantKey string   `json:"assistant_key"`
	OwnerKey     string   `json:"owner_key"`
	DateKey      string   `json:"date_key"`
	SummonedKey  string   `json:"summoned_key"`
	AttendedKey  string   `json:"attended_key"`
	OutcomeKey   string   `json:"outcome_key"`
	Report       []string `json:"report_transitions"`
	Summon       []string `json:"summon_transitions"`
	Outcome      []string `json:"outcome_transitions"`
	Escalate     []string `json:"escalate_transitions"`
	StatementKey string   `json:"statement_key"`
	OpinionKey   string   `json:"opinion_key"`
	DirectionKey string   `json:"direction_key"`
	DirDateKey   string   `json:"direction_date_key"`
	RecorderKey  string   `json:"recorder_key"`
	RecordedKey  string   `json:"recorded_at_key"`
	Direction    []string `json:"direction_transitions"`
}

func (c platformNonCoopMeetingConfig) raisesToHE() bool { return len(c.Direction) > 0 }

func (c platformNonCoopMeetingConfig) caseKeys() []string {
	keys := []string{c.DateKey, c.SummonedKey, c.AttendedKey, c.OutcomeKey}
	if c.raisesToHE() {
		keys = append(keys, c.StatementKey, c.OpinionKey, c.DirectionKey, c.DirDateKey, c.RecorderKey, c.RecordedKey)
	}
	return keys
}

type platformTransitionGate interface {
	Offers(rec *models.PlatformRecord, t *models.WorkflowTransition, cfg datatypes.JSON) (bool, error)
}

func platformCapabilitiesOffer(caps []PlatformEnabledCapability, rec *models.PlatformRecord, t *models.WorkflowTransition) (bool, error) {
	for _, c := range caps {
		gate, ok := c.Capability.(platformTransitionGate)
		if !ok {
			continue
		}
		offered, err := gate.Offers(rec, t, c.Config)
		if err != nil {
			return false, fmt.Errorf("capability %q: %w", c.Key(), err)
		}
		if !offered {
			return false, nil
		}
	}
	return true, nil
}

type platformNonCoopMeetingCapability struct {
	platformConfigOnlyCapability
}

func NewPlatformNonCoopMeetingCapability() Capability {
	return &platformNonCoopMeetingCapability{platformConfigOnlyCapability{key: PlatformNonCoopMeetingKey, parse: func(cfg datatypes.JSON) error {
		_, err := platformParseNonCoopMeeting(cfg)
		return err
	}}}
}

func platformParseNonCoopMeeting(cfg datatypes.JSON) (platformNonCoopMeetingConfig, error) {
	var conf platformNonCoopMeetingConfig
	if err := platformDecodeConfig(cfg, &conf); err != nil {
		return conf, fmt.Errorf("%s: %w", PlatformNonCoopMeetingKey, err)
	}
	for _, k := range []string{conf.StatusKey, conf.RequestKey, conf.AssistantKey, conf.DateKey, conf.SummonedKey, conf.AttendedKey, conf.OutcomeKey} {
		if k == "" {
			return conf, fmt.Errorf("%s: status_key, request_key, assistant_key, date_key, summoned_key, attended_key and outcome_key are required", PlatformNonCoopMeetingKey)
		}
	}
	if len(conf.Report) == 0 || len(conf.Summon) == 0 || len(conf.Outcome) == 0 || len(conf.Escalate) == 0 {
		return conf, fmt.Errorf("%s: report, summon, outcome and escalate transitions are required", PlatformNonCoopMeetingKey)
	}
	if conf.raisesToHE() {
		for _, k := range []string{conf.StatementKey, conf.OpinionKey, conf.DirectionKey, conf.DirDateKey, conf.RecorderKey, conf.RecordedKey} {
			if k == "" {
				return conf, fmt.Errorf("%s: statement_key, opinion_key, direction_key, direction_date_key, recorder_key and recorded_at_key are required with direction_transitions", PlatformNonCoopMeetingKey)
			}
		}
	}
	if conf.OwnerKey == "" {
		conf.OwnerKey = "owner"
	}
	return conf, nil
}

func platformNonCoopStatus(conf platformNonCoopMeetingConfig, values map[string]any) string {
	return strings.TrimSpace(platformString(values[conf.StatusKey]))
}

func platformNonCoopOffered(conf platformNonCoopMeetingConfig, status, code string) bool {
	switch {
	case platformHas(conf.Report, code):
		if conf.raisesToHE() {
			return status == "" || status == platformNonCoopResolved || status == platformNonCoopHEDirected
		}
		return status == "" || status == platformNonCoopResolved || status == platformNonCoopEscalated
	case platformHas(conf.Direction, code):
		return status == platformNonCoopEscalated
	case platformHas(conf.Summon, code):
		return status == platformNonCoopReported
	case platformHas(conf.Outcome, code):
		return status == platformNonCoopSummoned
	case platformHas(conf.Escalate, code):
		return status == platformNonCoopNotResolved
	}
	return true
}

func (c *platformNonCoopMeetingCapability) Offers(rec *models.PlatformRecord, t *models.WorkflowTransition, cfg datatypes.JSON) (bool, error) {
	conf, err := platformParseNonCoopMeeting(cfg)
	if err != nil || t == nil {
		return err == nil, err
	}
	return platformNonCoopOffered(conf, platformNonCoopStatus(conf, platformFlattenStored(rec)), t.Code), nil
}

func platformUserIDSet(v any) map[string]bool {
	out := map[string]bool{}
	add := func(x any) {
		if id := platformSupportUserID(x); id != nil {
			out[id.String()] = true
		}
	}
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			add(e)
		}
	case []string:
		for _, e := range x {
			add(e)
		}
	default:
		add(v)
	}
	return out
}

func (c *platformNonCoopMeetingCapability) OnTransition(ctx context.Context, read PlatformCapabilityReader, rec *models.PlatformRecord, t *models.WorkflowTransition, cfg datatypes.JSON) error {
	conf, err := platformParseNonCoopMeeting(cfg)
	if err != nil || t == nil {
		return err
	}
	code := t.Code
	if !platformHas(conf.Report, code) && !platformHas(conf.Summon, code) && !platformHas(conf.Outcome, code) && !platformHas(conf.Escalate, code) && !platformHas(conf.Direction, code) {
		return nil
	}
	bag := platformDecodeValues(rec.Values)
	stored, err := read.Record(ctx, rec.ID)
	if err != nil {
		return fmt.Errorf("%s: load stored record: %w", PlatformNonCoopMeetingKey, err)
	}
	status := ""
	if stored != nil {
		status = platformNonCoopStatus(conf, platformFlattenStored(stored))
	}
	if !platformNonCoopOffered(conf, status, code) {
		return platformValidationError(map[string]string{"transition": i18n.T(ctx, "platform_noncoop_step_not_open")})
	}
	switch {
	case platformHas(conf.Report, code):
		for _, k := range conf.caseKeys() {
			delete(bag, k)
		}
		bag[conf.StatusKey] = platformNonCoopReported
	case platformHas(conf.Summon, code):
		summoned := platformUserIDSet(bag[conf.SummonedKey])
		var missing []string
		if !summoned[platformTaskOwner(rec, conf.OwnerKey).String()] {
			missing = append(missing, i18n.T(ctx, "platform_noncoop_party_owner"))
		}
		if reqID := platformSupportUserID(bag[conf.RequestKey]); reqID != nil {
			req, err := read.Record(ctx, *reqID)
			if err != nil {
				return fmt.Errorf("%s: load support request: %w", PlatformNonCoopMeetingKey, err)
			}
			if req != nil {
				if a := platformSupportUserID(platformFlattenStored(req)[conf.AssistantKey]); a != nil && !summoned[a.String()] {
					missing = append(missing, i18n.T(ctx, "platform_noncoop_party_assistant"))
				}
			}
		}
		if len(missing) > 0 {
			return platformValidationError(map[string]string{conf.SummonedKey: i18n.Tf(ctx, "platform_noncoop_summon_both", strings.Join(missing, i18n.T(ctx, "platform_change_kind_join")))})
		}
		delete(bag, conf.AttendedKey)
		delete(bag, conf.OutcomeKey)
		bag[conf.StatusKey] = platformNonCoopSummoned
	case platformHas(conf.Outcome, code):
		summoned := platformUserIDSet(bag[conf.SummonedKey])
		for id := range platformUserIDSet(bag[conf.AttendedKey]) {
			if !summoned[id] {
				return platformValidationError(map[string]string{conf.AttendedKey: i18n.T(ctx, "platform_noncoop_attended_not_summoned")})
			}
		}
		outcome := strings.TrimSpace(platformString(bag[conf.OutcomeKey]))
		if outcome != platformNonCoopResolved && outcome != platformNonCoopNotResolved {
			return platformValidationError(map[string]string{conf.OutcomeKey: i18n.T(ctx, "platform_noncoop_outcome_missing")})
		}
		bag[conf.StatusKey] = outcome
	case platformHas(conf.Escalate, code):
		if conf.raisesToHE() {
			actor, _ := ctx.Value(platformActorCtxKey{}).(*models.User)
			if actor == nil || actor.ID == platformTaskOwner(rec, conf.OwnerKey) {
				return platformValidationError(map[string]string{"transition": i18n.T(ctx, "platform_noncoop_owner_cannot_raise")})
			}
			errs := map[string]string{}
			if !platformFilled(bag[conf.StatementKey]) {
				errs[conf.StatementKey] = i18n.T(ctx, "platform_noncoop_statement_missing")
			}
			if !platformFilled(bag[conf.OpinionKey]) {
				errs[conf.OpinionKey] = i18n.T(ctx, "platform_noncoop_opinion_missing")
			}
			if err := platformValidationError(errs); err != nil {
				return err
			}
		}
		bag[conf.StatusKey] = platformNonCoopEscalated
	case platformHas(conf.Direction, code):
		actor, _ := ctx.Value(platformActorCtxKey{}).(*models.User)
		if actor == nil {
			return fmt.Errorf("%s: no acting user to record H.E.'s direction", PlatformNonCoopMeetingKey)
		}
		if !platformFilled(bag[conf.DirectionKey]) {
			return platformValidationError(map[string]string{conf.DirectionKey: i18n.T(ctx, "platform_noncoop_direction_missing")})
		}
		bag[conf.RecorderKey] = actor.ID.String()
		bag[conf.RecordedKey] = platformSLANow().UTC().Format(time.RFC3339)
		bag[conf.StatusKey] = platformNonCoopHEDirected
	}
	raw, err := json.Marshal(bag)
	if err != nil {
		return fmt.Errorf("%s: encode values: %w", PlatformNonCoopMeetingKey, err)
	}
	rec.Values = raw
	return nil
}

func (c *platformNonCoopMeetingCapability) CheckUpdate(ctx context.Context, rec *models.PlatformRecord, before, after, submitted map[string]any, cfg datatypes.JSON) (map[string]string, error) {
	conf, err := platformParseNonCoopMeeting(cfg)
	if err != nil {
		return nil, err
	}
	errs := map[string]string{}
	for _, k := range conf.caseKeys() {
		if _, sent := submitted[k]; sent && platformComparable(before[k]) != platformComparable(after[k]) {
			errs[k] = i18n.T(ctx, "platform_noncoop_meeting_by_step")
		}
	}
	return errs, nil
}
