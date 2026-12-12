// @vitest-environment happy-dom
import { parseServerFrame } from "@guild/wire/parse";
import type { HarnessRow } from "@guild/wire/rest";
import { act, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { HarnessesSection } from "../../../controlcenter/src/runtime/HarnessesSection";
import { applyHarnesses, resetHarnesses } from "../../../controlcenter/src/runtime/harnesses-store";
import { routeMessage } from "../lib/socket-client";

const sampleHarness = (overrides: Partial<HarnessRow> = {}): HarnessRow => ({
  id: "018f0b7c-0000-7000-8000-000000000090",
  org_id: null,
  slug: "guild-general",
  label: "Guild General",
  description: "Built-in general harness",
  image_ref:
    "ghcr.io/example/guild-harness-general@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
  capabilities: {
    harness_id: "guild-general",
    harness_version: "0.9.0",
    supports_thinking: true,
    supports_compaction: true,
    compaction_command: "/compact",
    supports_steering: true,
    supports_approvals: true,
    supports_ask_user: true,
    supports_subagents: true,
    context_window_tokens: 128000,
    supported_protocols: ["openai_chat"],
  },
  default_cpu_millicores: 1000,
  default_memory_bytes: 1073741824,
  snapshot_fidelity: "volumes",
  wakeup_probe_port: 8081,
  wakeup_probe_path: "/readyz",
  worker_pool: "",
  idle_timeout_seconds: 300,
  default_env: {},
  builtin: true,
  enabled: true,
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
  ...overrides,
});

describe("Control Center Harnesses live WebSocket push", () => {
  afterEach(() => {
    resetHarnesses();
    vi.restoreAllMocks();
  });

  it("parses and routes harnesses server frames into harnessesStore without HTTP polling", () => {
    const fetchSpy = vi.spyOn(globalThis, "fetch");
    const first = sampleHarness();
    const frame = parseServerFrame(JSON.stringify({ type: "harnesses", harnesses: [first] }));
    expect(frame).not.toBeNull();
    if (!frame) throw new Error("expected harnesses frame");
    expect(frame.type).toBe("harnesses");

    render(<HarnessesSection />);

    // Mount must NOT issue a mount-only HTTP GET to /api/v1/org/harnesses.
    expect(fetchSpy).not.toHaveBeenCalled();

    // Deliver initial pushed WebSocket harnesses frame.
    act(() => {
      routeMessage(frame, {
        onHarnesses: applyHarnesses,
        onThreadList: () => {},
        onChatStatus: () => {},
        onFrame: () => {},
        onSync: () => {},
      });
    });
    expect(screen.getByText("Guild General")).toBeTruthy();

    // Subsequent server push updates the rendered registry reactively.
    const second = sampleHarness({
      id: "018f0b7c-0000-7000-8000-000000000099",
      slug: "custom-data",
      label: "Custom Data Runner",
      builtin: false,
    });
    act(() => {
      applyHarnesses([first, second]);
    });
    expect(screen.getByText("Custom Data Runner")).toBeTruthy();
    expect(fetchSpy).not.toHaveBeenCalled();
  });
});
