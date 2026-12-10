package gateway

import (
	"encoding/json"
	"strings"
	"sync"

	"guild.dev/server/assets"
)

type catalogFile struct {
	Version int            `json:"version"`
	Entries []CatalogEntry `json:"entries"`
}

var (
	catalogOnce    sync.Once
	catalogEntries []CatalogEntry
	catalogByKey   map[string]CatalogEntry
)

func loadCatalog() {
	catalogOnce.Do(func() {
		var cf catalogFile
		if err := json.Unmarshal(assets.IntegrationsCatalogJSON, &cf); err != nil {
			catalogEntries = nil
			catalogByKey = map[string]CatalogEntry{}
			return
		}
		catalogEntries = cf.Entries
		catalogByKey = make(map[string]CatalogEntry, len(cf.Entries))
		for _, e := range cf.Entries {
			catalogByKey[strings.ToLower(e.Key)] = e
		}
	})
}

// ListCatalog returns embedded catalog entries filtered by optional query and category.
func ListCatalog(query, category string) []CatalogEntry {
	loadCatalog()
	q := strings.ToLower(strings.TrimSpace(query))
	cat := strings.ToLower(strings.TrimSpace(category))
	if q == "" && cat == "" {
		out := make([]CatalogEntry, len(catalogEntries))
		copy(out, catalogEntries)
		return out
	}
	out := make([]CatalogEntry, 0, len(catalogEntries))
	for _, e := range catalogEntries {
		if cat != "" && strings.ToLower(e.Category) != cat {
			continue
		}
		if q != "" {
			hay := strings.ToLower(e.Key + " " + e.Name + " " + e.ShortDescription + " " + e.Category)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

// LookupCatalog returns one embedded catalog entry by key.
func LookupCatalog(key string) (CatalogEntry, bool) {
	loadCatalog()
	e, ok := catalogByKey[strings.ToLower(strings.TrimSpace(key))]
	return e, ok
}
