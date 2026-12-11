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

// IntegrationCapabilities describes the supported member authentication capabilities
// for an installed Integration, resolved from the catalog (or Custom defaults).
type IntegrationCapabilities struct {
	AllowMemberAuth          bool
	SupportedMemberAuthModes []string
	AuthSummary              string
}

func defaultCustomCapabilities() IntegrationCapabilities {
	return IntegrationCapabilities{
		AllowMemberAuth:          true,
		SupportedMemberAuthModes: []string{"oauth_dcr", "oauth_static", "personal_token"},
		AuthSummary:              "Custom",
	}
}

func lookupCatalogFuzzy(raw string) (CatalogEntry, bool) {
	k := strings.ToLower(strings.TrimSpace(raw))
	if k == "" || k == "custom" {
		return CatalogEntry{}, false
	}
	if e, ok := LookupCatalog(k); ok {
		return e, true
	}
	norm := strings.ReplaceAll(k, "_", "-")
	if norm != k {
		if e, ok := LookupCatalog(norm); ok {
			return e, true
		}
	}
	if norm == "analytics-db" || strings.HasPrefix(norm, "analytics-db-") {
		if e, ok := LookupCatalog("postgres"); ok {
			return e, true
		}
		if e, ok := LookupCatalog("postgresql"); ok {
			return e, true
		}
	}
	for idx := strings.LastIndex(norm, "-"); idx > 0; idx = strings.LastIndex(norm[:idx], "-") {
		prefix := norm[:idx]
		if prefix == "custom" {
			continue
		}
		if e, ok := LookupCatalog(prefix); ok {
			return e, true
		}
	}
	return CatalogEntry{}, false
}

// ResolveIntegrationCapabilities resolves catalog capabilities by kind (catalog key),
// falling back to slug name if kind is empty or unrecognized. Custom org integrations
// (kind == "custom" / "custom-mcp" or unmatched) default to full Custom capabilities.
func ResolveIntegrationCapabilities(kind, name string) IntegrationCapabilities {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "custom" || k == "custom-mcp" {
		return defaultCustomCapabilities()
	}
	if k != "" {
		if e, ok := lookupCatalogFuzzy(k); ok {
			return IntegrationCapabilities{
				AllowMemberAuth:          e.AllowMemberAuth,
				SupportedMemberAuthModes: append([]string(nil), e.SupportedMemberAuthModes...),
				AuthSummary:              e.AuthSummary,
			}
		}
	}
	if e, ok := lookupCatalogFuzzy(name); ok {
		return IntegrationCapabilities{
			AllowMemberAuth:          e.AllowMemberAuth,
			SupportedMemberAuthModes: append([]string(nil), e.SupportedMemberAuthModes...),
			AuthSummary:              e.AuthSummary,
		}
	}
	return defaultCustomCapabilities()
}

func populateCapabilities(it *IntegrationRow) {
	if it == nil {
		return
	}
	caps := ResolveIntegrationCapabilities(it.Kind, it.Name)
	it.AllowMemberAuth = caps.AllowMemberAuth
	if len(caps.SupportedMemberAuthModes) > 0 {
		it.SupportedMemberAuthModes = append([]string(nil), caps.SupportedMemberAuthModes...)
	} else {
		it.SupportedMemberAuthModes = nil
	}
	it.AuthSummary = caps.AuthSummary
}

func integrationAllowsMemberAuth(it *IntegrationRow) bool {
	if it == nil {
		return false
	}
	if it.AuthSummary != "" {
		return it.AllowMemberAuth
	}
	return ResolveIntegrationCapabilities(it.Kind, it.Name).AllowMemberAuth
}
