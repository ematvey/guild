// @vitest-environment happy-dom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import * as machinesApi from "../../../lib/api/machines";
import { applyMachineList } from "../../../lib/machines-store";
import { MachineSection } from "./MachineSection";

vi.mock("../../../lib/session", () => ({
  HAS_ENGINE: false,
  HAS_SHELL: false,
}));

afterEach(() => {
  cleanup();
  applyMachineList([]);
  vi.restoreAllMocks();
});

describe("MachineSection", () => {
  it("shows the device name with machine parameters and renames the device", async () => {
    const machine: machinesApi.MachineInfo = {
      machine_id: "machine-alice",
      name: "My Workstation",
      device_name: "WORKSTATION-A",
      os: "windows",
      os_version: "11",
      app_version: "0.10.16",
      last_ip: "10.0.0.5",
      first_connected_at: "2026-11-01T00:00:00Z",
      last_connected_at: "2026-11-01T00:00:00Z",
      last_seen_at: "2026-11-01T00:00:00Z",
      connected: true,
      roots: [],
    };
    applyMachineList([machine]);
    const renameSpy = vi.spyOn(machinesApi, "renameMachine").mockResolvedValue({ ...machine, name: "Work Laptop" });

    render(<MachineSection />);

    expect(screen.getByText(/Device name: WORKSTATION-A/)).toBeDefined();
    expect(screen.getByText(/windows 11/)).toBeDefined();
    expect(screen.getByText(/Guild 0.10.16/)).toBeDefined();

    fireEvent.click(screen.getByRole("button", { name: "Rename My Workstation" }));
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Work Laptop" } });
    fireEvent.click(screen.getByRole("button", { name: "Rename" }));

    await waitFor(() => expect(renameSpy).toHaveBeenCalledWith("machine-alice", "Work Laptop"));
  });
});
