// @vitest-environment happy-dom
// About reads the pushed server version.
import { act, cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("../../../lib/session", () => ({
  HAS_SHELL: false,
  HAS_ENGINE: false,
  apiUrl: (path: string) => path,
  serverUrl: () => "http://localhost:18080",
  serverBase: () => "",
}));

import { applyWorkspaceIdentity, clearWorkspaceIdentity, type WorkspaceIdentity } from "../../../lib/workspace-store";
import { AboutSection } from "./AboutSection";

function identity(name: string, telemetry: boolean): WorkspaceIdentity {
  return { name, telemetry };
}

beforeEach(() => {
  vi.stubGlobal(
    "fetch",
    vi.fn(() => Promise.reject(new Error("offline"))),
  );
});

afterEach(() => {
  cleanup();
  clearWorkspaceIdentity();
  vi.unstubAllGlobals();
});

describe("About", () => {
  it("shows the pushed server version without telemetry details", () => {
    render(<AboutSection />);
    act(() => applyWorkspaceIdentity({ ...identity("Workspace", true), server_version: "0.7.9" }));
    expect(screen.getAllByText("0.7.9")).toHaveLength(2);
    expect(screen.queryByText("Telemetry")).toBeNull();
  });
});
