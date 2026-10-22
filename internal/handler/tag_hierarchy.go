package handler

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/TabSlate-dev/TabSlate-server/internal/model"
	"github.com/jackc/pgx/v5"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

func trimTagName(name string) string {
	// ECMAScript trim includes BOM, but excludes Unicode NEXT LINE.
	return strings.TrimFunc(name, func(r rune) bool { return r == '\ufeff' || (r != '\u0085' && unicode.IsSpace(r)) })
}

func normalizeTagName(name string) string {
	// Default Unicode full lowercase matches JS, including İ and final sigma.
	return cases.Lower(language.Und).String(trimTagName(name))
}

func tagParent(tag model.Tag) string {
	if tag.ParentID == nil {
		return ""
	}
	return *tag.ParentID
}

func explicitTagParent(tag model.Tag) model.Tag {
	parent := tagParent(tag)
	tag.ParentID = &parent
	return tag
}

func validTagLiteralName(name string) bool {
	name = trimTagName(name)
	return name != "" && !strings.Contains(name, "/") && utf8.RuneCountInString(name) <= 50
}

func tagFieldRejection(id, field string) model.Rejected {
	return model.Rejected{ID: id, Type: "tag", Reason: "invalid_field", Field: field}
}

// validateTagHierarchy overlays a complete proposed graph, then repeatedly
// removes invalid changes. Rejected edits revert to storage before dependents
// are checked, so an unavailable proposed parent can never authorize a child.
func validateTagHierarchy(stored []model.Tag, incoming []model.Tag) []model.Rejected {
	base := make(map[string]model.Tag, len(stored))
	for _, tag := range stored {
		base[tag.ID] = tag
	}
	pending := make(map[string]model.Tag, len(incoming))
	rejected := map[string]model.Rejected{}
	for _, tag := range incoming {
		if _, exists := pending[tag.ID]; exists {
			rejected[tag.ID] = tagFieldRejection(tag.ID, "parent_id")
		}
		if tag.ParentID == nil {
			if old, ok := base[tag.ID]; ok {
				tag.ParentID = old.ParentID
			}
		}
		pending[tag.ID] = explicitTagParent(tag)
	}
	for {
		graph := make(map[string]model.Tag, len(base)+len(pending))
		for id, tag := range base {
			graph[id] = tag
		}
		for id, tag := range pending {
			if _, bad := rejected[id]; !bad {
				graph[id] = tag
			}
		}
		next := map[string]model.Rejected{}
		structural := map[string]bool{}
		for id, tag := range pending {
			if _, bad := rejected[id]; bad || tag.DeletedAt != nil {
				continue
			}
			old, exists := base[id]
			nameChanged := !exists || tag.Name != old.Name
			parentChanged := !exists || old.DeletedAt != nil || tagParent(tag) != tagParent(old)
			structural[id] = parentChanged
			if nameChanged {
				if !validTagLiteralName(tag.Name) {
					next[id] = tagFieldRejection(id, "name")
					continue
				}
			}
			if parentChanged && tagParent(tag) != "" {
				parent, ok := graph[tagParent(tag)]
				if !ok || parent.DeletedAt != nil {
					next[id] = tagFieldRejection(id, "parent_id")
					continue
				}
			}
			if !nameChanged && !parentChanged {
				continue
			}
			for siblingID, sibling := range graph {
				if siblingID == id || sibling.DeletedAt != nil || tagParent(sibling) != tagParent(tag) || normalizeTagName(sibling.Name) != normalizeTagName(tag.Name) {
					continue
				}
				oldSibling, siblingExisted := base[siblingID]
				if exists && old.DeletedAt == nil && siblingExisted && oldSibling.DeletedAt == nil && tagParent(old) == tagParent(oldSibling) && tagParent(old) == tagParent(tag) && normalizeTagName(old.Name) == normalizeTagName(oldSibling.Name) && normalizeTagName(old.Name) == normalizeTagName(tag.Name) {
					continue
				}
				field := "parent_id"
				if nameChanged {
					field = "name"
				}
				next[id] = tagFieldRejection(id, field)
			}
		}
		// Check every descendant, including records omitted from this request. Any
		// changed edge on an overdeep/cyclic path must be rejected together.
		for _, tag := range graph {
			if tag.DeletedAt != nil {
				continue
			}
			path := []string{}
			seen := map[string]bool{}
			id := tag.ID
			invalid := false
			for id != "" {
				node, ok := graph[id]
				if !ok || node.DeletedAt != nil {
					break
				}
				if seen[id] {
					invalid = true
					break
				}
				seen[id] = true
				path = append(path, id)
				id = tagParent(node)
			}
			if len(path) > 5 {
				invalid = true
			}
			if invalid {
				for _, member := range path {
					if structural[member] {
						if _, exists := next[member]; !exists {
							next[member] = tagFieldRejection(member, "parent_id")
						}
					}
				}
			}
		}
		if len(next) == 0 {
			break
		}
		for id, r := range next {
			rejected[id] = r
		}
	}
	result := []model.Rejected{}
	seen := map[string]bool{}
	for _, tag := range incoming {
		if r, ok := rejected[tag.ID]; ok && !seen[tag.ID] {
			result = append(result, r)
			seen[tag.ID] = true
		}
	}
	return result
}

// promoteDeletedTagChildren uses stable ID order, reserving unaffected names
// before allocating Unicode-safe suffixes to promoted children.
func promoteDeletedTagChildren(tags []model.Tag, deletedID string) []model.Tag {
	var deleted model.Tag
	found := false
	for _, tag := range tags {
		if tag.ID == deletedID && tag.DeletedAt == nil {
			deleted = tag
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	parent := tagParent(deleted)
	reserved := map[string]bool{}
	children := []model.Tag{}
	for _, tag := range tags {
		if tag.DeletedAt != nil || tag.ID == deletedID {
			continue
		}
		if tagParent(tag) == deletedID {
			children = append(children, tag)
			continue
		}
		if tagParent(tag) == parent {
			reserved[normalizeTagName(tag.Name)] = true
		}
	}
	sort.Slice(children, func(i, j int) bool { return children[i].ID < children[j].ID })
	for i, tag := range children {
		name := tag.Name
		for suffix := 2; reserved[normalizeTagName(name)]; suffix++ {
			ending := " (" + strconv.Itoa(suffix) + ")"
			stem := []rune(trimTagName(tag.Name))
			limit := 50 - utf8.RuneCountInString(ending)
			if len(stem) > limit {
				stem = stem[:limit]
			}
			name = string(stem) + ending
		}
		tag.Name = name
		tag.ParentID = &parent
		tag.Seq = 0
		children[i] = tag
		reserved[normalizeTagName(name)] = true
	}
	return children
}

// loadOwnedTags is called after incrementSeq in each serializable writer.
func loadOwnedTags(ctx context.Context, tx pgx.Tx, userID string) ([]model.Tag, map[string]int64, error) {
	rows, err := tx.Query(ctx, `SELECT id,user_id,name,COALESCE(color,''),parent_id,seq,deleted_at,updated_at FROM tags WHERE user_id=$1`, userID)
	if err != nil {
		return nil, nil, fmt.Errorf("load owned tags: %w", err)
	}
	defer rows.Close()
	tags := []model.Tag{}
	updated := map[string]int64{}
	for rows.Next() {
		var tag model.Tag
		var timestamp int64
		if err := rows.Scan(&tag.ID, &tag.UserID, &tag.Name, &tag.Color, &tag.ParentID, &tag.Seq, &tag.DeletedAt, &timestamp); err != nil {
			return nil, nil, fmt.Errorf("scan owned tag: %w", err)
		}
		tags = append(tags, explicitTagParent(tag))
		updated[tag.ID] = timestamp
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate owned tags: %w", err)
	}
	return tags, updated, nil
}

// selectTagUpserts only reserves quota for changes that survive graph checks.
// Quota filtering can remove a proposed parent, so revalidate and reallocate
// until no accepted entity depends on an excluded edit.
func selectTagUpserts(stored, incoming []model.Tag, updated map[string]int64, limit int, now int64) ([]model.Tag, []model.Rejected) {
	// Literal names and duplicate IDs can be rejected without consulting the
	// tentative graph. Structural eligibility is checked only after quota.
	base := map[string]model.Tag{}
	for _, tag := range stored {
		base[tag.ID] = tag
	}
	rejected := []model.Rejected{}
	excluded := map[string]bool{}
	seen := map[string]bool{}
	for _, tag := range incoming {
		old, exists := base[tag.ID]
		if seen[tag.ID] && !excluded[tag.ID] {
			excluded[tag.ID] = true
			rejected = append(rejected, tagFieldRejection(tag.ID, "parent_id"))
		}
		seen[tag.ID] = true
		if !excluded[tag.ID] && tag.DeletedAt == nil && (!exists || tag.Name != old.Name) && !validTagLiteralName(tag.Name) {
			excluded[tag.ID] = true
			rejected = append(rejected, tagFieldRejection(tag.ID, "name"))
		}
	}

	for {
		quota := newRetainedQuota(limit)
		for _, tag := range stored {
			if tag.DeletedAt == nil {
				quota.AddRetained(tag.ID, updated[tag.ID])
			}
		}
		// Accepted tombstones free capacity regardless of the caller's input order.
		for _, tag := range incoming {
			if !excluded[tag.ID] && tag.DeletedAt != nil {
				quota.Admit(tag.ID, true, now)
			}
		}
		accepted := []model.Tag{}
		blocked := []model.Rejected{}
		for _, tag := range incoming {
			if excluded[tag.ID] {
				continue
			}
			if !quota.Admit(tag.ID, tag.DeletedAt != nil, now) {
				blocked = append(blocked, model.Rejected{ID: tag.ID, Type: "tag", Reason: "quota_exceeded"})
				continue
			}
			accepted = append(accepted, tag)
		}
		invalid := validateTagHierarchy(stored, accepted)
		available := map[string]model.Tag{}
		for _, tag := range stored {
			available[tag.ID] = tag
		}
		for _, tag := range accepted {
			available[tag.ID] = tag
		}
		for _, rejection := range blocked {
			for _, tag := range incoming {
				if tag.ID != rejection.ID || tag.DeletedAt != nil || tagParent(tag) == "" {
					continue
				}
				parent, exists := available[tagParent(tag)]
				if !exists || parent.DeletedAt != nil {
					invalid = append(invalid, tagFieldRejection(tag.ID, "parent_id"))
				}
			}
		}
		if len(invalid) == 0 {
			return accepted, append(rejected, blocked...)
		}
		for _, r := range invalid {
			excluded[r.ID] = true
			rejected = append(rejected, r)
		}
	}
}
