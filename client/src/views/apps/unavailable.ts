import type { ViewerFunction } from "./apps-api";

/** Unavailable app functions that share an Integration and a reason. */
export interface UnavailableGroup {
  key: string;
  integration: string;
  label: string;
  reason: string;
  functions: string[];
}

/** A title-cased fallback for an Integration slug when the gateway sends no label. */
export function integrationLabel(integration: string, label?: string): string {
  const trimmed = label?.trim();
  if (trimmed) return trimmed;
  return integration
    .split(/[-_]+/)
    .filter(Boolean)
    .map((part) => part.charAt(0).toUpperCase() + part.slice(1))
    .join(" ");
}

/** Groups unavailable functions by Integration and reason, preserving order. */
export function groupUnavailableFunctions(functions: ViewerFunction[]): UnavailableGroup[] {
  const groups = new Map<string, UnavailableGroup>();
  for (const fn of functions) {
    if (fn.available || fn.needs_connection) continue;
    const reason = fn.reason ?? "no access";
    const key = `${fn.integration}\u0000${reason}`;
    let group = groups.get(key);
    if (!group) {
      group = {
        key,
        integration: fn.integration,
        label: integrationLabel(fn.integration, fn.integration_label),
        reason,
        functions: [],
      };
      groups.set(key, group);
    }
    group.functions.push(fn.name);
  }
  return [...groups.values()];
}

/** One short, user-facing sentence for an unavailable group. */
export function unavailableGroupMessage(group: UnavailableGroup): string {
  const count = group.functions.length;
  const things = count === 1 ? "1 function" : `${count} functions`;
  const reason = group.reason;
  const missingTool = reason.match(/^tool "([^"]+)" not found on /);
  if (missingTool) {
    return `The ${group.label} connection does not provide the "${missingTool[1]}" tool needed by ${things}.`;
  }
  const disabledTool = reason.match(/^tool "([^"]+)" is disabled$/);
  if (disabledTool) {
    return `The "${disabledTool[1]}" tool is disabled for ${things}.`;
  }
  if (/^integration "[^"]+" is not enabled$/.test(reason)) {
    return `The ${group.label} integration is not enabled.`;
  }
  if (/denied by actor tool denylist|not permitted by actor tool allowlist/.test(reason)) {
    return `Your account cannot use the ${group.label} tool needed by ${things}.`;
  }
  if (/^apps may only use safe read-only tools/.test(reason)) {
    return `${things} ${count === 1 ? "is" : "are"} not read-only, so this app cannot use ${count === 1 ? "it" : "them"}.`;
  }
  if (/personal authentication is not enabled|connect your personal account/i.test(reason)) {
    return `Connect your personal ${group.label} account to load this data.`;
  }
  return `${things} ${count === 1 ? "is" : "are"} not available from ${group.label}.`;
}
