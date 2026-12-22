package models

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// TestPlatformFieldKindsCoversEveryKindConstant is what makes PlatformFieldKinds an
// allow-list "built from the constants themselves" rather than a second
// hand-written list that drifts.
//
// PlatformFieldKinds names each PlatformKind* constant by identifier, so a change to a
// kind's VALUE travels automatically. The one drift a Go slice cannot prevent
// is declaring a new PlatformKind* constant and not adding it here — constants are
// not enumerable at runtime. So this parses the source and asserts the two
// sets are equal.
//
// The single-line mutation that makes it fail: delete any line from
// PlatformFieldKinds, or add an PlatformKind* constant without listing it.
func TestPlatformFieldKindsCoversEveryKindConstant(t *testing.T) {
	const src = "platform_record_type.go"
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, src, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", src, err)
	}

	declared := map[string]string{} // constant name -> its string value
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "PlatformKind") {
					continue
				}
				if i >= len(vs.Values) {
					t.Fatalf("%s has no value", name.Name)
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Fatalf("%s is not a string literal", name.Name)
				}
				declared[name.Name] = lit.Value[1 : len(lit.Value)-1]
			}
		}
	}
	if len(declared) == 0 {
		t.Fatalf("found no PlatformKind* constants in %s: the parse is looking in the wrong place", src)
	}

	inList := map[string]bool{}
	for _, k := range PlatformFieldKinds {
		if inList[k] {
			t.Errorf("PlatformFieldKinds lists %q twice", k)
		}
		inList[k] = true
	}

	for name, value := range declared {
		if !inList[value] {
			t.Errorf("constant %s (%q) is not in PlatformFieldKinds: the designer would reject a field kind the model declares", name, value)
		}
		if !IsPlatformFieldKind(value) {
			t.Errorf("IsPlatformFieldKind(%q) = false, want true", value)
		}
		delete(inList, value)
	}
	for leftover := range inList {
		t.Errorf("PlatformFieldKinds contains %q, which no PlatformKind* constant declares", leftover)
	}

	if len(declared) != len(PlatformFieldKinds) {
		t.Errorf("PlatformFieldKinds has %d entries, %s declares %d PlatformKind* constants", len(PlatformFieldKinds), src, len(declared))
	}

	if IsPlatformFieldKind("") || IsPlatformFieldKind("drop_down") {
		t.Error("IsPlatformFieldKind accepted a kind nothing declares")
	}
}
