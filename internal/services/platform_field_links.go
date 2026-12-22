package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/automax/backend/internal/models"
	"github.com/automax/backend/internal/repository"
	"github.com/automax/backend/pkg/i18n"
)

type platformFieldLinkConfig struct {
	LinkTypeKey string `json:"link_type_key"`
	// Relink lets the field be re-pointed after it is saved. Without it a
	// field-backed link is FIXED once set, which is what an EO deployment
	// wants of "the earlier decision this one follows" and is wrong for a CRM,
	// where a deal legitimately moves to a different account. Opt-in per
	// field, so no existing configuration changes behaviour.
	Relink bool `json:"relink"`
}

// platformFieldLinkRelinks reports whether a link field may be re-pointed
// after it is saved.
func platformFieldLinkRelinks(f models.PlatformFieldDef) bool {
	if f.Kind != models.PlatformKindLink || len(f.Config) == 0 {
		return false
	}
	var c platformFieldLinkConfig
	if err := json.Unmarshal(f.Config, &c); err != nil {
		return false
	}
	return c.Relink
}

func platformFieldLinkTypeKey(f models.PlatformFieldDef) string {
	if f.Kind != models.PlatformKindLink || len(f.Config) == 0 {
		return ""
	}
	var c platformFieldLinkConfig
	if err := json.Unmarshal(f.Config, &c); err != nil {
		return ""
	}
	return strings.TrimSpace(c.LinkTypeKey)
}

// platformFieldLinks returns the link rows a save must CREATE and the ids it
// must REMOVE first. A removal only ever arises from a field that declares
// `relink`: every other field keeps the engine's fixed-once-set rule, and a
// change to one is refused rather than rewritten.
//
// `pending` is the parent link the same request is about to write, or nil. A
// create supplies it because that row does not exist yet and cannot be read
// back: without it this pass and the parent-link pass each decide against an
// empty set, and a create that files a record under a parent through the very
// relationship one of its fields names writes TWO rows for one relationship —
// under any cardinality, since neither pass can see the other's row. The
// engine then has no way to tell which row the field owns: it takes the oldest
// (LinksFrom orders by created_at), which is the parent link, so the next edit
// of that field re-points or deletes the record's parent link instead of its
// own.
func platformFieldLinks(ctx context.Context, r repository.PlatformRecordRepository, rt repository.PlatformRecordTypeRepository, fields []models.PlatformFieldDef, rec *models.PlatformRecord, isNew bool, pending *models.PlatformRecordLink, actor *models.User) ([]*models.PlatformRecordLink, []uuid.UUID, error) {
	values := platformFlattenStored(rec)
	var existing []models.PlatformRecordLink
	if isNew {
		if pending != nil {
			existing = []models.PlatformRecordLink{*pending}
		}
	} else {
		var err error
		if existing, err = r.LinksFrom(ctx, rec.ID); err != nil {
			return nil, nil, err
		}
	}
	errs := map[string]string{}
	var out []*models.PlatformRecordLink
	var remove []uuid.UUID
	for _, f := range fields {
		key := platformFieldLinkTypeKey(f)
		if key == "" {
			continue
		}
		raw := strings.TrimSpace(fmt.Sprint(values[f.Key]))
		if platformIsEmpty(values[f.Key]) {
			raw = ""
		}
		var current *models.PlatformRecordLink
		for i := range existing {
			if existing[i].LinkTypeKey == key && existing[i].FromRecordID == rec.ID {
				current = &existing[i]
				break
			}
		}
		// Is this row the record's FILING — the parent link written when the
		// record was created under another one? A link type can be both a
		// field's and a parent's (crm_task_on files a task under the account
		// it is about; platform_directive_previous files a directive under
		// the one it follows), and then the two are the same relationship
		// stated two ways. The row cannot say which, so the record's own
		// parent pointer is what tells them apart.
		isFiling := current != nil && rec.ParentRecordID != nil &&
			current.ToRecordID == *rec.ParentRecordID

		if current != nil {
			if raw == current.ToRecordID.String() {
				// The field names the record the parent link already ties this
				// one to. One row says it; writing a second would say it twice.
				continue
			}
			if isFiling && raw == "" {
				// An empty field is not an instruction to unfile the record.
				// The create form leaves link fields blank, so a record filed
				// under a parent through this relationship reaches its first
				// edit with the field empty and the link set by the filing —
				// and reading that as "the user cleared it" either deletes the
				// record's parent link behind an unrelated edit, or, on a
				// field that cannot be re-pointed, refuses every edit the
				// record will ever have.
				continue
			}
			if isNew {
				// A create whose parent link and whose field both claim this
				// relationship, for two different records. Nothing here can be
				// re-pointed — there is no saved link yet, only two inputs of
				// one request that disagree — and writing both is what leaves
				// the record with a relationship the engine cannot read back.
				// An empty field is not a disagreement: it leaves the parent
				// link standing, which is why it is excused below.
				if raw != "" {
					errs[f.Key] = i18n.T(ctx, "platform_field_link_parent_conflict")
				}
				continue
			}
			if !platformFieldLinkRelinks(f) {
				errs[f.Key] = i18n.T(ctx, "platform_field_link_fixed")
				continue
			}
			// Re-pointed, or cleared. The old row goes whether or not a new
			// one replaces it: a field left empty must not keep the link it
			// used to have, or the record's links would contradict its values.
			remove = append(remove, current.ID)
			if raw == "" {
				continue
			}
			// ValidateLink counts the OUTGOING links of this type to decide a
			// one-to-one cardinality. The row being replaced is still in
			// `existing`, so it would count itself and refuse every re-point.
			existing = platformLinksWithout(existing, current.ID)
		} else if raw == "" {
			continue
		}
		targetID, err := uuid.Parse(raw)
		if err != nil {
			errs[f.Key] = i18n.T(ctx, "platform_field_link_target_missing")
			continue
		}
		target, err := r.GetAnyByID(ctx, targetID)
		if err != nil {
			return nil, nil, err
		}
		if target == nil {
			errs[f.Key] = i18n.T(ctx, "platform_field_link_target_missing")
			continue
		}
		lt, err := rt.GetLinkTypeByKey(ctx, key)
		if err != nil {
			return nil, nil, err
		}
		if lt == nil {
			return nil, nil, fmt.Errorf("field %q names link type %q, which does not exist", f.Key, key)
		}
		if err := ValidateLink(lt, rec, target, existing); err != nil {
			errs[f.Key] = i18n.T(ctx, "platform_field_link_target_invalid")
			continue
		}
		if isFiling {
			// The field moved the relationship the record is filed under, so
			// the filing moves with it. Leaving parent_record_id behind would
			// put the record in one record's children tab while every reader
			// that follows links — a timeline, a closure guard — saw another.
			rec.ParentRecordID = &target.ID
		}
		out = append(out, &models.PlatformRecordLink{
			ID:               uuid.New(),
			FromRecordID:     rec.ID,
			FromRecordTypeID: rec.RecordTypeID,
			ToRecordID:       target.ID,
			ToRecordTypeID:   target.RecordTypeID,
			LinkTypeKey:      lt.Key,
			CreatedByID:      &actor.ID,
		})
	}
	if err := platformValidationError(errs); err != nil {
		return nil, nil, err
	}
	return out, remove, nil
}

// platformLinksWithout is `links` with the row of that id left out.
func platformLinksWithout(links []models.PlatformRecordLink, id uuid.UUID) []models.PlatformRecordLink {
	out := make([]models.PlatformRecordLink, 0, len(links))
	for _, l := range links {
		if l.ID != id {
			out = append(out, l)
		}
	}
	return out
}
