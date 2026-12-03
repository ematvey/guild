/** Callable name shared by organization integrations and personal MCP connections. */
export function namespacedTool(slug: string, tool: string): string {
  return `${slug}_${tool}`;
}
