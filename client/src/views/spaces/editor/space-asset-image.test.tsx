// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { AuthedSpaceImage } from "./SpaceAssetImage";

let mockRemoteImages: "auto" | "click" | "never" = "auto";

vi.mock("../../../lib/workspace-store", () => ({
  useWorkspaceIdentity: () => ({ remote_images: mockRemoteImages }),
}));

afterEach(() => {
  cleanup();
  mockRemoteImages = "auto";
});

describe("AuthedSpaceImage remote-image policy", () => {
  it("blocks remote images when workspace policy is never", () => {
    mockRemoteImages = "never";
    const onResolved = vi.fn();
    const { container } = render(
      <AuthedSpaceImage src="https://example.com/pixel.png" alt="Tracker" onResolvedUrl={onResolved} />,
    );

    expect(container.querySelector("img")).toBeNull();
    expect(screen.getByText(/remote images are off/i)).toBeTruthy();
    expect(onResolved).toHaveBeenCalledWith(null);
  });

  it("defers remote images until clicked when workspace policy is click", () => {
    mockRemoteImages = "click";
    const { container } = render(<AuthedSpaceImage src="https://example.com/diagram.png" alt="Diagram" />);

    expect(container.querySelector("img")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: /Load image: Diagram/i }));
    const img = container.querySelector("img");
    expect(img).not.toBeNull();
    expect(img?.getAttribute("src")).toBe("https://example.com/diagram.png");
    expect(img?.getAttribute("referrerpolicy")).toBe("no-referrer");
  });

  it("loads remote images with no-referrer when policy is auto", () => {
    mockRemoteImages = "auto";
    const { container } = render(<AuthedSpaceImage src="https://example.com/photo.png" alt="Photo" />);

    const img = container.querySelector("img");
    expect(img).not.toBeNull();
    expect(img?.getAttribute("src")).toBe("https://example.com/photo.png");
    expect(img?.getAttribute("referrerpolicy")).toBe("no-referrer");
  });
});
