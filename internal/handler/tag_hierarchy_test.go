package handler

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/tabslate-dev/tabslate-server/internal/model"
)

func hierarchyParent(value string) *string { return &value }
func hierarchyTag(id, name, parent string) model.Tag {
	return model.Tag{ID: id, Name: name, ParentID: hierarchyParent(parent)}
}

func TestTagHierarchyParentJSON(t *testing.T) {
	for _, tt := range []struct {
		input string
		want  *string
	}{
		{`{"name":"A"}`, nil}, {`{"name":"A","parent_id":""}`, hierarchyParent("")}, {`{"name":"A","parent_id":"p"}`, hierarchyParent("p")},
	} {
		var request model.TagRequest
		var tag model.Tag
		if err := json.Unmarshal([]byte(tt.input), &request); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(tt.input), &tag); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(request.ParentID, tt.want) || !reflect.DeepEqual(tag.ParentID, tt.want) {
			t.Fatalf("%s: request=%v tag=%v", tt.input, request.ParentID, tag.ParentID)
		}
		encoded, err := json.Marshal(tag)
		if err != nil {
			t.Fatal(err)
		}
		var roundtrip model.Tag
		if err := json.Unmarshal(encoded, &roundtrip); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(roundtrip.ParentID, tt.want) {
			t.Fatalf("roundtrip=%s", encoded)
		}
	}
}

func TestTagHierarchyUnicodeIdentity(t *testing.T) {
	for _, tt := range []struct{ input, want string }{
		{" Go ", "go"}, {"İ", "i\u0307"}, {"I", "i"}, {"Σ", "σ"}, {"ΟΣ", "ος"}, {"ΣΑ", "σα"}, {"É", "é"}, {"ẞ", "ß"}, {"\ufeffGo\ufeff", "go"}, {"\u0085Go\u0085", "\u0085go\u0085"},
	} {
		if got := normalizeTagName(tt.input); got != tt.want {
			t.Errorf("%q: got %q want %q", tt.input, got, tt.want)
		}
	}
}

func TestTagHierarchyValidation(t *testing.T) {
	deleted := int64(1)
	cases := []struct {
		name             string
		stored, incoming []model.Tag
		want             map[string]string
	}{
		{"child before parent", nil, []model.Tag{hierarchyTag("c", "Child", "p"), hierarchyTag("p", "Parent", "")}, nil},
		{"self", nil, []model.Tag{hierarchyTag("a", "A", "a")}, map[string]string{"a": "parent_id"}},
		{"cycle", nil, []model.Tag{hierarchyTag("a", "A", "b"), hierarchyTag("b", "B", "a")}, map[string]string{"a": "parent_id", "b": "parent_id"}},
		{"dependency rejection", nil, []model.Tag{hierarchyTag("a", "/", ""), hierarchyTag("b", "B", "a"), hierarchyTag("c", "C", "b")}, map[string]string{"a": "name", "b": "parent_id", "c": "parent_id"}},
		{"legacy unchanged", []model.Tag{hierarchyTag("a", "old/name", "")}, []model.Tag{{ID: "a", Name: "old/name", Color: "red"}}, nil},
		{"legacy sibling collision", []model.Tag{hierarchyTag("a", "Go", ""), hierarchyTag("b", "go", "")}, []model.Tag{{ID: "a", Name: "Go", Color: "red"}}, nil},
		{"new sibling collision", []model.Tag{hierarchyTag("a", "Go", "")}, []model.Tag{hierarchyTag("b", " go ", "")}, map[string]string{"b": "name"}},
		{"move collision", []model.Tag{hierarchyTag("p", "P", ""), hierarchyTag("a", "Go", "p"), hierarchyTag("b", "go", "")}, []model.Tag{hierarchyTag("a", "Go", "")}, map[string]string{"a": "parent_id"}},
		{"rename slash", []model.Tag{hierarchyTag("a", "A", "")}, []model.Tag{hierarchyTag("a", "new/name", "")}, map[string]string{"a": "name"}},
		{"fifty codepoints", nil, []model.Tag{hierarchyTag("a", strings.Repeat("😀", 50), "")}, nil},
		{"fifty one codepoints", nil, []model.Tag{hierarchyTag("a", strings.Repeat("😀", 51), "")}, map[string]string{"a": "name"}},
		{"whitespace", nil, []model.Tag{hierarchyTag("a", "\ufeff ", "")}, map[string]string{"a": "name"}},
		{"tombstone parent irrelevant", []model.Tag{hierarchyTag("a", "A", "")}, []model.Tag{{ID: "a", Name: "/", ParentID: hierarchyParent("missing"), DeletedAt: &deleted}}, nil},
		{"valid simultaneous final graph", []model.Tag{hierarchyTag("a", "A", ""), hierarchyTag("b", "B", "a")}, []model.Tag{hierarchyTag("a", "A", "b"), hierarchyTag("b", "B", "")}, nil},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got := validateTagHierarchy(tt.stored, tt.incoming)
			if len(got) != len(tt.want) {
				t.Fatalf("rejected=%#v want=%v", got, tt.want)
			}
			for _, r := range got {
				if r.Field != tt.want[r.ID] || r.Type != "tag" || r.Reason != "invalid_field" {
					t.Fatalf("rejected=%#v want=%v", got, tt.want)
				}
			}
		})
	}
}

func TestTagHierarchyMoveChecksExistingDescendants(t *testing.T) {
	stored := []model.Tag{hierarchyTag("a", "A", ""), hierarchyTag("b", "B", "a"), hierarchyTag("c", "C", "b"), hierarchyTag("d", "D", "c"), hierarchyTag("e", "E", "d"), hierarchyTag("p", "P", "")}
	got := validateTagHierarchy(stored, []model.Tag{hierarchyTag("a", "A", "p")})
	if len(got) != 1 || got[0].ID != "a" || got[0].Field != "parent_id" {
		t.Fatalf("overdeep move=%#v", got)
	}
	got = validateTagHierarchy(stored, []model.Tag{hierarchyTag("a", "A", "p"), hierarchyTag("e", "E", "")})
	if len(got) != 0 {
		t.Fatalf("valid final graph rejected=%#v", got)
	}
}

func TestTagHierarchyPromotion(t *testing.T) {
	tags := []model.Tag{hierarchyTag("p", "Parent", ""), hierarchyTag("a", "Go", "p"), hierarchyTag("b", "Go", "p"), hierarchyTag("x", "go", ""), hierarchyTag("y", "Go (2)", ""), hierarchyTag("deep", "Deep", "a")}
	before, _ := json.Marshal(tags)
	changes := promoteDeletedTagChildren(tags, "p")
	if len(changes) != 2 || changes[0].ID != "a" || changes[0].Name != "Go (3)" || *changes[0].ParentID != "" || changes[1].Name != "Go (4)" {
		t.Fatalf("promotion=%#v", changes)
	}
	after, _ := json.Marshal(tags)
	if !bytes.Equal(before, after) {
		t.Fatal("mutated input")
	}
	long := strings.Repeat("😀", 50)
	changes = promoteDeletedTagChildren([]model.Tag{hierarchyTag("p", "P", ""), hierarchyTag("a", long, "p"), hierarchyTag("x", long, "")}, "p")
	if len(changes) != 1 || changes[0].Name != strings.Repeat("😀", 46)+" (2)" {
		t.Fatalf("long suffix=%#v", changes)
	}
}

func TestTagHierarchyQuotaFiltersBeforeGraphValidation(t *testing.T) {
	incoming := []model.Tag{hierarchyTag("a", "Go", ""), hierarchyTag("b", "go", "")}
	accepted, rejected := selectTagUpserts(nil, incoming, nil, 1, 10)
	if len(accepted) != 1 || accepted[0].ID != "a" || len(rejected) != 1 || rejected[0].ID != "b" || rejected[0].Reason != "quota_exceeded" {
		t.Fatalf("accepted=%#v rejected=%#v", accepted, rejected)
	}
	incoming = []model.Tag{hierarchyTag("bad", "Bad", "missing"), hierarchyTag("good", "Good", "")}
	accepted, rejected = selectTagUpserts(nil, incoming, nil, 1, 10)
	if len(accepted) != 1 || accepted[0].ID != "good" || len(rejected) != 1 || rejected[0].ID != "bad" || rejected[0].Field != "parent_id" {
		t.Fatalf("accepted=%#v rejected=%#v", accepted, rejected)
	}
}
