// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { AuthedSpaceImage } from "./SpaceAssetImage";
import { clearSpaceAssetCache, fetchSpaceAssetBlobUrl } from "./space-asset-url";

let mockRemoteImages: "auto" | "click" | "never" = "auto";
const requestResponseMock = vi.hoisted(() => vi.fn());

vi.mock("../../../lib/workspace-store", () => ({
  useWorkspaceIdentity: () => ({ remote_images: mockRemoteImages }),
}));

vi.mock("../../../lib/api/request", () => ({
  requestResponse: requestResponseMock,
}));

afterEach(() => {
  cleanup();
  clearSpaceAssetCache();
  requestResponseMock.mockReset();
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

  it("appends ?include_deleted=true for space asset fetches when includeDeleted is true", async () => {
    const spaceId = "11111111-1111-4111-8111-111111111111";
    const assetId = "22222222-2222-4222-8222-222222222222";
    const createUrlSpy = vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:trashed-image");
    requestResponseMock.mockResolvedValue(new Response(new Blob(["png"], { type: "image/png" }), { status: 200 }));

    try {
      const url = await fetchSpaceAssetBlobUrl(spaceId, assetId, { includeDeleted: true });
      expect(url).toBe("blob:trashed-image");
      expect(requestResponseMock).toHaveBeenCalledWith(
        "GET",
        `/api/v1/spaces/${spaceId}/assets/${assetId}?include_deleted=true`,
      );

      // Active fetch does not reuse the includeDeleted cache entry and omits the query param.
      requestResponseMock.mockResolvedValueOnce(
        new Response(new Blob(["png-active"], { type: "image/png" }), { status: 200 }),
      );
      createUrlSpy.mockReturnValueOnce("blob:active-image");
      const activeUrl = await fetchSpaceAssetBlobUrl(spaceId, assetId);
      expect(activeUrl).toBe("blob:active-image");
      expect(requestResponseMock).toHaveBeenLastCalledWith("GET", `/api/v1/spaces/${spaceId}/assets/${assetId}`);

      // AuthedSpaceImage propagates includeDeleted=true to fetchSpaceAssetBlobUrl.
      clearSpaceAssetCache();
      requestResponseMock.mockClear();
      requestResponseMock.mockResolvedValueOnce(
        new Response(new Blob(["png"], { type: "image/png" }), { status: 200 }),
      );
      createUrlSpy.mockReturnValueOnce("blob:inline-trashed");

      const { container } = render(
        <AuthedSpaceImage src={`guild-asset://${spaceId}/${assetId}`} alt="Trashed diagram" includeDeleted />,
      );

      await waitFor(() => {
        expect(container.querySelector("img")?.getAttribute("src")).toBe("blob:inline-trashed");
      });
      expect(requestResponseMock).toHaveBeenCalledWith(
        "GET",
        `/api/v1/spaces/${spaceId}/assets/${assetId}?include_deleted=true`,
      );
    } finally {
      createUrlSpy.mockRestore();
    }
  });
});
