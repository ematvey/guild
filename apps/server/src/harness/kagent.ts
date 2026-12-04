import { createSseDecoder } from "../platform/provider/sse.js";

export const HITL_EXTENSION = "https://kagent.dev/extensions/hitl/v1";

export interface A2aPart {
  text?: string;
  data?: unknown;
  metadata?: Record<string, unknown>;
}

export interface A2aMessage {
  messageId: string;
  role: string;
  parts: A2aPart[];
  contextId?: string;
  taskId?: string;
  extensions?: string[];
  metadata?: Record<string, unknown>;
}

interface TaskStatus {
  state: string;
  message?: A2aMessage;
}

interface Artifact {
  artifactId: string;
  parts: A2aPart[];
}

export interface A2aTask {
  id: string;
  contextId: string;
  status: TaskStatus;
  history?: A2aMessage[];
  artifacts?: Artifact[];
}

export interface A2aUpdate {
  task?: A2aTask;
  statusUpdate?: { taskId: string; contextId: string; status: TaskStatus };
  artifactUpdate?: { taskId: string; contextId: string; artifact: Artifact; append?: boolean };
}

interface TaskPage {
  tasks: A2aTask[];
  nextPageToken?: string;
}

type Method = "SendStreamingMessage" | "SubscribeToTask" | "ListTasks" | "GetTask" | "CancelTask";

function unwrap<T>(raw: unknown): T {
  if (typeof raw !== "object" || raw === null || !("result" in raw)) {
    const code = typeof raw === "object" && raw !== null && "error" in raw
      && typeof raw.error === "object" && raw.error !== null && "code" in raw.error
      ? raw.error.code : "invalid reply";
    throw new Error(`kagent A2A request failed (${code})`);
  }
  return raw.result as T;
}

/** One authorized Guild Member's calls to one kagent Agent. The caller
 * resolves both identities before creating this client. */
export class Kagent {
  private readonly url: URL;

  constructor(base: string, namespace: string, agent: string, private readonly member: string) {
    this.url = new URL(`/agents/${encodeURIComponent(namespace)}/${encodeURIComponent(agent)}`, base);
  }

  private async request(method: Method, params: object, signal: AbortSignal, stream = false): Promise<Response> {
    const response = await fetch(this.url, {
      method: "POST",
      redirect: "error",
      headers: {
        "Content-Type": "application/json",
        Accept: stream ? "text/event-stream" : "application/json",
        "A2A-Version": "1.0",
        "A2A-Extensions": HITL_EXTENSION,
        "X-User-Id": this.member,
      },
      body: JSON.stringify({ jsonrpc: "2.0", id: crypto.randomUUID(), method, params }),
      signal,
    });
    if (!response.ok) {
      await response.body?.cancel();
      throw new Error(`kagent ${method} returned HTTP ${response.status}`);
    }
    return response;
  }

  private async *stream(method: "SendStreamingMessage" | "SubscribeToTask", params: object, signal: AbortSignal) {
    const response = await this.request(method, params, signal, true);
    if (!response.headers.get("content-type")?.startsWith("text/event-stream") || !response.body) {
      unwrap(await response.json());
      throw new Error("kagent did not return an event stream");
    }
    const decoder = createSseDecoder();
    const reader = response.body.getReader();
    try {
      for (;;) {
        const chunk = await reader.read();
        if (chunk.done) break;
        for (const frame of decoder.push(chunk.value)) yield unwrap<A2aUpdate>(JSON.parse(frame));
      }
      for (const frame of decoder.end()) yield unwrap<A2aUpdate>(JSON.parse(frame));
    } finally {
      await reader.cancel().catch(() => {});
      reader.releaseLock();
    }
  }

  send(message: A2aMessage, signal: AbortSignal): AsyncIterable<A2aUpdate> {
    return this.stream("SendStreamingMessage", { message }, signal);
  }

  subscribe(id: string, signal: AbortSignal): AsyncIterable<A2aUpdate> {
    return this.stream("SubscribeToTask", { id }, signal);
  }

  async task(id: string, signal: AbortSignal): Promise<A2aTask> {
    return unwrap(await (await this.request("GetTask", { id }, signal)).json());
  }

  async findTask(
    contextId: string | null, messageId: string, statusTimestampAfter: string, signal: AbortSignal,
  ): Promise<A2aTask | undefined> {
    let pageToken: string | undefined;
    do {
      const params = { contextId: contextId ?? undefined, statusTimestampAfter, pageToken };
      const response = await this.request("ListTasks", params, signal);
      const page = unwrap<TaskPage>(await response.json());
      const match = page.tasks.find((task) =>
        task.history?.some((message) => message.role === "ROLE_USER" && message.messageId === messageId),
      );
      if (match) return match;
      pageToken = page.nextPageToken || undefined;
    } while (pageToken);
  }

  async cancel(id: string, signal: AbortSignal): Promise<A2aTask> {
    return unwrap(await (await this.request("CancelTask", { id }, signal)).json());
  }
}
