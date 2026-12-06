type MemoryScope = {
  orgId: string;
  agentId: string;
} & ({ kind: "private"; memberId: string } | { kind: "published" });

/** Created by trusted Guild code after checking the Member's access.
 * The runtime and tool arguments cannot choose a bank or retention scope. */
export class AgentMemory {
  private readonly bank: URL;

  constructor(base: string, scope: MemoryScope, private readonly apiKey?: string) {
    const member = scope.kind === "private" ? scope.memberId : "published";
    const id = encodeURIComponent(`${scope.kind}:${scope.orgId}:${scope.agentId}:${member}`);
    this.bank = new URL(`/v1/default/banks/${id}/`, base);
  }

  private async request(path: string, method: "POST" | "DELETE", data?: object, missingIsEmpty = false, signal?: AbortSignal): Promise<Response> {
    const headers = new Headers({ "Content-Type": "application/json" });
    if (this.apiKey) headers.set("Authorization", `Bearer ${this.apiKey}`);
    const response = await fetch(new URL(path, this.bank), {
      method,
      redirect: "error",
      headers,
      body: data === undefined ? undefined : JSON.stringify(data),
      signal: signal ? AbortSignal.any([signal, AbortSignal.timeout(15_000)]) : AbortSignal.timeout(15_000),
    });
    if (!response.ok && !(missingIsEmpty && response.status === 404)) {
      await response.body?.cancel();
      throw new Error(`Hindsight returned HTTP ${response.status}`);
    }
    return response;
  }

  async recall(query: string): Promise<string[]> {
    const response = await this.request("memories/recall", "POST", { query, max_tokens: 1024 }, true);
    if (response.status === 404) {
      await response.body?.cancel();
      return [];
    }
    const result: unknown = await response.json();
    if (!result || typeof result !== "object" || !("results" in result) || !Array.isArray(result.results)) {
      throw new Error("Hindsight recall response is missing its results list");
    }
    return result.results.flatMap((item: unknown) =>
      item && typeof item === "object" && "text" in item && typeof item.text === "string" && item.text.trim()
        ? [item.text] : []);
  }

  async retain(documentId: string, content: string, signal?: AbortSignal): Promise<void> {
    const response = await this.request("memories", "POST", {
      items: [{ content, document_id: documentId }],
      async: true,
    }, false, signal);
    await response.body?.cancel();
  }

  async forget(documentId: string): Promise<void> {
    const response = await this.request(`documents/${encodeURIComponent(documentId)}`, "DELETE", undefined, true);
    await response.body?.cancel();
  }
}
