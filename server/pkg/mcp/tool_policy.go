package mcp

import "strings"

// DenyAllToolAllowlistSentinel matches runtime/gateway's sentinel indicating a
// disjoint tool allowlist intersection that denies every tool.
const DenyAllToolAllowlistSentinel = "__guild_deny_all__"

// ToolMatchesPattern reports whether a single allowlist/denylist entry matches
// (serverSlug, rawTool) using the same separator and wildcard semantics as
// Guild Gateway and guild-harness-general.
func ToolMatchesPattern(entry, serverSlug, rawTool string) bool {
	e := strings.TrimSpace(entry)
	if e == "" {
		return false
	}
	if e == "*" || e == rawTool {
		return true
	}
	if serverSlug == "" {
		return false
	}
	return e == serverSlug+"_"+rawTool ||
		e == serverSlug+"__"+rawTool ||
		e == serverSlug+"."+rawTool ||
		e == serverSlug+":"+rawTool ||
		e == serverSlug+"/"+rawTool ||
		e == serverSlug+":*" ||
		e == serverSlug+"_*" ||
		e == serverSlug+"__*" ||
		e == serverSlug+".*" ||
		e == serverSlug+"/*"
}

// ToolPermitted enforces an Actor's tool_allowlist and tool_denylist for an
// internal MCP server tool. Denylist entries always take precedence over
// allowlist entries; an empty allowlist permits all non-denied tools.
func ToolPermitted(allowlist, denylist []string, serverSlug, rawTool string) bool {
	for _, entry := range denylist {
		if ToolMatchesPattern(entry, serverSlug, rawTool) {
			return false
		}
	}
	if len(allowlist) == 0 {
		return true
	}
	for _, entry := range allowlist {
		if strings.TrimSpace(entry) == DenyAllToolAllowlistSentinel {
			return false
		}
	}
	for _, entry := range allowlist {
		if ToolMatchesPattern(entry, serverSlug, rawTool) {
			return true
		}
	}
	return false
}

func personalToolPermitted(allowlist, denylist []string, serverSlug, upstreamTool, advertisedName string) bool {
	for _, entry := range denylist {
		if (upstreamTool != "" && ToolMatchesPattern(entry, serverSlug, upstreamTool)) ||
			ToolMatchesPattern(entry, "guild-personal", advertisedName) {
			return false
		}
	}
	if len(allowlist) == 0 {
		return true
	}
	for _, entry := range allowlist {
		if strings.TrimSpace(entry) == DenyAllToolAllowlistSentinel {
			return false
		}
	}
	for _, entry := range allowlist {
		if (upstreamTool != "" && ToolMatchesPattern(entry, serverSlug, upstreamTool)) ||
			ToolMatchesPattern(entry, "guild-personal", advertisedName) {
			return true
		}
	}
	return false
}
