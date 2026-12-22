package models

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// Spec §7.11 names three visibility mechanisms: the sensitivity label,
// row-level visible_to, and PER-TYPE PERMISSIONS. This file is the third one's
// vocabulary — the code `eo:<type_key>:<action>` — and it is deliberately the
// ONLY place that spelling is written.
//
// Three surfaces consume it and they must agree exactly:
//
//   - internal/database/seed_platform_engine.go writes the rows an administrator
//     ticks;
//   - middleware.PlatformTypePermission answers 403 on the record routes;
//   - repository.applyPlatformRecordTypePermissions filters the register's LIST.
//
// A second copy of the format string is how Plan 1 shipped a Critical: the
// Referral seed wrote row-level visibility under `visibility` while the engine
// read `visible_to`, so every Referral was unrestricted while the code LOOKED
// enforced. A gate that builds a code nobody holds refuses everyone; a filter
// that builds a code everybody holds filters nothing. Both failures are silent,
// and both are prevented by there being one function.
const (
	PlatformTypePermissionView   = "view"
	PlatformTypePermissionCreate = "create"
	PlatformTypePermissionUpdate = "update"
)

// PlatformPermissionViewAllBodies is the module-level permission that lifts §7.11's
// ROW-LEVEL body restriction (a record's visible_to) for the caller. It is
// the oversight role's grant (decided with the client, 2026-11-25).
//
// THE CODE SAYS "view" BUT THE LIFT IS NOT VIEW-ONLY. It lifts the body
// restriction on EVERY path that builds a record filter (platformScopeFilter ->
// applyPlatformRecordVisibility): list, search, children, the single-record
// visibility probe AND the lookup that locates a record for update, transition
// or delete. Whether the holder can WRITE is decided separately, by the
// per-type update/create codes and the module codes; a holder of those AND this
// permission can write to a record restricted to another body. Head of Office
// is view-only, so nothing live reaches that today. The code is already
// seeded live and is NOT renamed; this comment is the accurate description.
//
// IT COMPOSES; IT DOES NOT SUBSTITUTE. It is not a per-type code and grants
// no register: the caller must still hold eo:<type_key>:view for every
// register it reads, and this only removes the body restriction inside those.
// Its shape (eo:records:view_all_bodies) is deliberately not eo:<key>:view, so
// PlatformTypeKeysFromPermissionCodes cannot read it as a grant on a type.
const PlatformPermissionViewAllBodies = "platform:records:view_all_bodies"

const PlatformPermissionViewAllClassifications = "platform:records:view_all_classifications"

func PlatformCanViewAllClassifications(codes []string) bool {
	for _, c := range codes {
		if c == PlatformPermissionViewAllClassifications {
			return true
		}
	}
	return false
}

// PlatformCanViewAllBodies reports whether the caller's permission codes include
// PlatformPermissionViewAllBodies. It is the one place the handler asks, so the flag
// on the filter is derived from the code and never set independently.
func PlatformCanViewAllBodies(codes []string) bool {
	for _, c := range codes {
		if c == PlatformPermissionViewAllBodies {
			return true
		}
	}
	return false
}

// platformTypePermissionPrefix and the separator are split out so the builder and
// the parser below cannot disagree about them.
const platformTypePermissionPrefix = "platform:"
const platformTypePermissionSep = ":"

// PlatformTypePermissionCode is the permission code that grants `action` on records
// of the record type `typeKey` — e.g. ("platform_directive", "view") is
// "platform:platform_directive:view".
func PlatformTypePermissionCode(typeKey, action string) string {
	return platformTypePermissionPrefix + typeKey + platformTypePermissionSep + action
}

// PlatformTypeKeysFromPermissionCodes is PlatformTypePermissionCode read backwards: given
// every permission code a caller holds, it returns the record-type KEYS they
// hold `action` on.
//
// The register's list filter needs the inverse rather than the builder,
// because it must restrict a query to a set of types without first knowing
// which types exist. Deriving the keys in Go and matching them against
// platform_record_types.key keeps the code format out of SQL entirely: a string
// literal 'eo:' || key || ':view' inside a WHERE clause would be a second
// spelling that no compiler, and no test of this function, could keep in step.
//
// A module-level code (eo:view, eo:types:manage) is not a per-type code and is
// skipped: neither has the shape eo:<key>:<action> for a key that is a single
// segment. A key containing a colon could not be told apart from a longer code
// and is rejected for that reason — platform_record_types.key is a snake_case
// identifier, so this excludes nothing real.
func PlatformTypeKeysFromPermissionCodes(codes []string, action string) []string {
	suffix := platformTypePermissionSep + action
	seen := make(map[string]bool, len(codes))
	out := make([]string, 0, len(codes))
	for _, code := range codes {
		if !strings.HasPrefix(code, platformTypePermissionPrefix) {
			continue
		}
		// The suffix is checked on the REMAINDER, not on the whole code. The
		// module-level code "platform:view" ends with ":view" as a whole string, so
		// checking the code itself would read it as a grant on a record type
		// named "view" — which every Platform user holds, and which would make the
		// register's filter match a type key it was never told about.
		rest := strings.TrimPrefix(code, platformTypePermissionPrefix)
		if !strings.HasSuffix(rest, suffix) {
			continue
		}
		key := strings.TrimSuffix(rest, suffix)
		if key == "" || strings.Contains(key, platformTypePermissionSep) {
			continue
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, key)
	}
	return out
}

// ── the rows themselves ─────────────────────────────────────────────────────
//
// TWO WRITERS, ONE CONSTRUCTOR. The boot seed
// (database.platformSeedTypePermissions) writes these rows for every type it seeds,
// and the type designer writes them for a type an administrator creates at
// runtime (repository.platformRecordTypeRepository.Create). Until Plan 3's A2 fix
// round the designer wrote NOTHING, and with the per-type gate enforcing, a
// type created through the designer was invisible to every non-super-admin —
// admin and executive_office included — until the next server restart. Spec
// §7.13's headline is "a new process is a configuration change rather than a
// release"; a configuration change that needs a restart to take effect is a
// release.
//
// So the two writers share this constructor and the role list below, rather
// than the designer growing a second copy that is right on the day it is
// written. What a designer-created type gets is, by construction, what a
// seeded type gets.

// PlatformTypePermissionAction is one of spec §7.11's three actions together with
// the words the administrator reads in the permissions UI.
type PlatformTypePermissionAction struct{ Action, Verb, VerbAr string }

// PlatformTypePermissionActions is §7.11's three actions, in the order the codes are
// written.
var PlatformTypePermissionActions = []PlatformTypePermissionAction{
	{PlatformTypePermissionView, "View", "عرض"},
	{PlatformTypePermissionCreate, "Create", "إنشاء"},
	{PlatformTypePermissionUpdate, "Update", "تحديث"},
}

// PlatformTypePermissionRoleCodes are the roles a new record type's codes are
// granted to. It is ONE list because the seed and the designer must grant the
// same set: a designer that invented its own would make a runtime-created type
// reachable by a different population than a seeded one, which is a
// configuration difference nobody could see in the UI.
//
// Which roles belong here is a question for whoever changes the seed, not for
// a caller: this is read, never parameterised.
var PlatformTypePermissionRoleCodes = []string{"admin", "executive_office"}

// PlatformTypePermissionEnforcedEN and PlatformTypePermissionEnforcedAR are appended to
// every per-type permission's description, in both languages.
//
// WHY THE WORDING IS PART OF THE ROW. The permissions UI shows the
// administrator this Description and nothing else. Through Plan 1 and Plan 2
// the sentence here said the opposite — "NOT YET ENFORCED… granting it
// records an intention and applies no control" — because nothing consulted
// these codes. Task A2 wired the control and the sentence had to go in the
// same change: a box that says it enforces nothing while enforcing something
// is the same defect pointing the other way.
//
// It names BOTH surfaces. An administrator revoking a view code needs to know
// the register narrows, not only that one request is refused.
//
// THE ARABIC WAS WRITTEN BY AN IMPLEMENTER, NOT SUPPLIED BY THE CLIENT, and it
// awaits the spec §9 sign-off round like every other Arabic string in the Platform
// seed. docs/superpowers/eo-plan1-carry-forward.md names it so the sign-off
// round can find it.
const (
	PlatformTypePermissionEnforcedEN = "ENFORCED: a caller who does not hold this code is refused records of this type, and the register lists only the types whose view code they hold."
	PlatformTypePermissionEnforcedAR = "مُطبَّق: يُرفض وصول من لا يملك هذا الرمز إلى سجلات هذا النوع، ولا يعرض السجل إلا الأنواع التي يملك رمز عرضها."
)

// PlatformTypePermissionsFor builds the three permission rows a concrete record type
// needs, in the order PlatformTypePermissionActions lists them.
//
// Permission.Name is uniquely indexed, so it is built from the type KEY —
// which platform_record_types.key already makes unique — and not from the display
// Name, which two types may share. The display name goes in the description,
// where a collision is harmless. The Code is derived from the same key, so the
// uniqueness of the two agrees.
//
// IsActive is deliberately left zero: the column defaults to true, and the
// seed has always relied on that. Setting it here would make a designer-written
// row differ from a seeded one in a column HasPermission reads.
func PlatformTypePermissionsFor(t PlatformRecordType) []Permission {
	out := make([]Permission, 0, len(PlatformTypePermissionActions))
	for _, a := range PlatformTypePermissionActions {
		out = append(out, Permission{
			ID:            uuid.New(),
			Name:          fmt.Sprintf("EO %s %s", a.Verb, t.Key),
			Code:          PlatformTypePermissionCode(t.Key, a.Action),
			Module:        "platform",
			Action:        fmt.Sprintf("%s:%s", t.Key, a.Action),
			ActionAr:      a.VerbAr,
			Description:   fmt.Sprintf("%s executive-office records of type %s (%s). %s", a.Verb, t.Name, t.Key, PlatformTypePermissionEnforcedEN),
			DescriptionAr: fmt.Sprintf("%s سجلات المكتب التنفيذي من نوع %s. %s", a.VerbAr, t.NameAr, PlatformTypePermissionEnforcedAR),
		})
	}
	return out
}
