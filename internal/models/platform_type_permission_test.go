package models

import (
	"reflect"
	"testing"
)

// TestPlatformTypePermissionCodeRoundTrip pins the builder and the parser to each
// other. The route gate builds a code and asks whether the caller holds it;
// the register's list filter takes the codes the caller holds and asks which
// type keys they name. If those two disagree by one character, one surface
// refuses everybody and the other filters nobody — and neither says so.
func TestPlatformTypePermissionCodeRoundTrip(t *testing.T) {
	keys := []string{"platform_directive", "platform_decision_record", "platform_incoming_correspondence"}
	for _, action := range []string{PlatformTypePermissionView, PlatformTypePermissionCreate, PlatformTypePermissionUpdate} {
		codes := make([]string, 0, len(keys))
		for _, k := range keys {
			codes = append(codes, PlatformTypePermissionCode(k, action))
		}
		if got := PlatformTypeKeysFromPermissionCodes(codes, action); !reflect.DeepEqual(got, keys) {
			t.Errorf("round trip for %q = %v, want %v", action, got, keys)
		}
	}
}

// TestPlatformTypePermissionCodeSpelling states the format literally, once. Every
// other assertion in this change is written against PlatformTypePermissionCode, so
// without this one a change to the format would move the gate, the filter and
// the seed together — away from the codes already granted in live databases.
func TestPlatformTypePermissionCodeSpelling(t *testing.T) {
	if got, want := PlatformTypePermissionCode("platform_directive", PlatformTypePermissionView), "platform:platform_directive:view"; got != want {
		t.Errorf("PlatformTypePermissionCode = %q, want %q (the spelling seeded by platformSeedTypePermissions)", got, want)
	}
	if got, want := PlatformTypePermissionCode("platform_directive", PlatformTypePermissionUpdate), "platform:platform_directive:update"; got != want {
		t.Errorf("PlatformTypePermissionCode = %q, want %q", got, want)
	}
}

// TestPlatformTypeKeysIgnoresModuleLevelCodes is the one that matters for the LIST
// filter. "platform:view" ends with ":view"; read carelessly it names a record type
// called "view" — and since every Platform user holds eo:view, a filter built from
// that would be satisfied by a type key nobody granted.
func TestPlatformTypeKeysIgnoresModuleLevelCodes(t *testing.T) {
	held := []string{
		"platform:view", "platform:create", "platform:update", "platform:transition", "platform:types:manage",
		"queries:view", "users:view", "", "platform:", "platform::view",
		PlatformTypePermissionCode("platform_directive", PlatformTypePermissionView),
	}
	got := PlatformTypeKeysFromPermissionCodes(held, PlatformTypePermissionView)
	if want := []string{"platform_directive"}; !reflect.DeepEqual(got, want) {
		t.Errorf("keys = %v, want %v: only a per-type code names a type", got, want)
	}
}

// TestPlatformTypeKeysSeparatesActions: holding update must not be read as holding
// view. The register's filter asks for view only.
func TestPlatformTypeKeysSeparatesActions(t *testing.T) {
	held := []string{
		PlatformTypePermissionCode("platform_directive", PlatformTypePermissionUpdate),
		PlatformTypePermissionCode("platform_decision_record", PlatformTypePermissionView),
	}
	if got, want := PlatformTypeKeysFromPermissionCodes(held, PlatformTypePermissionView), []string{"platform_decision_record"}; !reflect.DeepEqual(got, want) {
		t.Errorf("view keys = %v, want %v", got, want)
	}
	if got, want := PlatformTypeKeysFromPermissionCodes(held, PlatformTypePermissionUpdate), []string{"platform_directive"}; !reflect.DeepEqual(got, want) {
		t.Errorf("update keys = %v, want %v", got, want)
	}
	if got := PlatformTypeKeysFromPermissionCodes(nil, PlatformTypePermissionView); len(got) != 0 {
		t.Errorf("keys for a caller holding nothing = %v, want none", got)
	}
}

// TestUserPermissionCodesMirrorsHasPermission: the filter is fed from
// PermissionCodes and the gate asks HasPermission. An inactive permission is
// not held by either.
func TestUserPermissionCodesMirrorsHasPermission(t *testing.T) {
	u := &User{Roles: []Role{
		{Permissions: []Permission{
			{Code: "platform:view", IsActive: true},
			{Code: "platform:platform_directive:view", IsActive: true},
			{Code: "platform:platform_decision_record:view", IsActive: false},
		}},
		{Permissions: []Permission{{Code: "platform:platform_directive:view", IsActive: true}}},
	}}
	got := u.PermissionCodes()
	if want := []string{"platform:view", "platform:platform_directive:view"}; !reflect.DeepEqual(got, want) {
		t.Errorf("PermissionCodes = %v, want %v (de-duplicated, inactive dropped)", got, want)
	}
	for _, code := range got {
		if !u.HasPermission(code) {
			t.Errorf("PermissionCodes returned %q but HasPermission says no", code)
		}
	}
	if u.HasPermission("platform:platform_decision_record:view") {
		t.Error("HasPermission accepted an inactive permission")
	}
	// A super admin holds everything, and holds it through HasPermission
	// rather than through this list: the list is what they ARE granted.
	if (&User{IsSuperAdmin: true}).HasPermission("platform:anything:view") != true {
		t.Error("super admin must hold every code")
	}
}
