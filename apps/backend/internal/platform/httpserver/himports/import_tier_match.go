package himports

// import_tier_match.go — which category of the session each categoryList entry
// of a source=arena bundle is.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// tierMatch pairs the entries of a bundle with the categories of the session:
// an entry with an id (arenaTierId, categoryPriceId) is that category, one
// without takes the category of the same name, else it is a new one.
//
// Every entry is a category of its own. An entry without an id that repeats
// the name of another one is refused (import.duplicate_category), except where
// each of the two prices its own category of a seating plan
// (planCategoryIndex). One id sent twice keeps the last entry and answers the
// warning import.category_repeated.
type tierMatch struct {
	list     []bil24compat.ImportSessionCategory
	names    []string
	existing []gen.TicketTierRow
	named    map[uuid.UUID]bool // categories the bundle addresses by id
	used     map[uuid.UUID]int  // category -> the entry that took it
}

func newTierMatch(ctx context.Context, tx pgx.Tx, list []bil24compat.ImportSessionCategory, existing []gen.TicketTierRow) (*tierMatch, error) {
	m := &tierMatch{list: list, names: arenaCategoryNames(list), existing: existing,
		named: map[uuid.UUID]bool{}, used: map[uuid.UUID]int{}}
	for i, c := range list {
		// A bad reference is reported for its own entry (next).
		id, err := arenaTierRef(ctx, tx, i, c, existing)
		var refused *importError
		if err != nil && !errors.As(err, &refused) {
			return nil, err
		}
		if id != uuid.Nil {
			m.named[id] = true
		}
	}
	return m, nil
}

// next answers the category of entry i, uuid.Nil for a new one. The entries
// are asked for in their order.
func (m *tierMatch) next(ctx context.Context, tx pgx.Tx, i int, warnings *warningSink) (uuid.UUID, error) {
	c := m.list[i]
	target, err := arenaTierRef(ctx, tx, i, c, m.existing)
	if err != nil {
		return uuid.Nil, err
	}
	if j, ok := m.sameName(i); ok {
		return uuid.Nil, failImportAt(http.StatusUnprocessableEntity, "import.duplicate_category",
			fmt.Sprintf("/categoryList/%d/categoryPriceName", i),
			fmt.Sprintf("categoryList[%d] %q has the name of categoryList[%d]: give each category its own name", i, m.names[i], j))
	}
	if target == uuid.Nil {
		for _, t := range m.existing {
			_, taken := m.used[t.ID]
			if !taken && !m.named[t.ID] && normalizeTierName(t.Name) == normalizeTierName(m.names[i]) {
				target = t.ID
				break
			}
		}
	}
	if target != uuid.Nil {
		if j, again := m.used[target]; again {
			warnings.add(WarnCategoryRepeated, repeatedCategory(i, j))
		}
		m.used[target] = i
	}
	return target, nil
}

// sameName finds the earlier entry whose name entry i repeats.
func (m *tierMatch) sameName(i int) (int, bool) {
	addressed := func(c bil24compat.ImportSessionCategory) bool {
		return trimSpace(c.ArenaTierID) != "" || c.CategoryPriceID > 0
	}
	for j := 0; j < i; j++ {
		a, b := m.list[j], m.list[i]
		if normalizeTierName(m.names[j]) != normalizeTierName(m.names[i]) || (addressed(a) && addressed(b)) {
			continue
		}
		if a.PlanCategoryIndex != nil && b.PlanCategoryIndex != nil && *a.PlanCategoryIndex != *b.PlanCategoryIndex {
			continue
		}
		return j, true
	}
	return 0, false
}

func repeatedCategory(i, j int) string {
	return fmt.Sprintf("categoryList[%d] addresses the category of categoryList[%d] again: it stays one category, with the values of the last entry", i, j)
}

// arenaCategoryNames is the name of each entry. One without a name gets
// "Category <its number>", or the next number no other entry is called by.
func arenaCategoryNames(list []bil24compat.ImportSessionCategory) []string {
	taken := map[string]bool{}
	names := make([]string, len(list))
	for i, c := range list {
		if names[i] = trimSpace(c.CategoryPriceName); names[i] != "" {
			taken[normalizeTierName(names[i])] = true
		}
	}
	for i := range names {
		if names[i] != "" {
			continue
		}
		n := i + 1
		for taken[normalizeTierName("Category "+strconv.Itoa(n))] {
			n++
		}
		names[i] = "Category " + strconv.Itoa(n)
		taken[normalizeTierName(names[i])] = true
	}
	return names
}
