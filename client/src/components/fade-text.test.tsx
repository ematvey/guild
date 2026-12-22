// @vitest-environment happy-dom
import { act, render } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { FadeText } from "@guild/ui/components/fade-text";

class FakeResizeObserver {
  static instances: FakeResizeObserver[] = [];
  constructor(private readonly callback: ResizeObserverCallback) {
    FakeResizeObserver.instances.push(this);
  }
  observe() {}
  unobserve() {}
  disconnect() {}
  trigger() {
    this.callback([], this as unknown as ResizeObserver);
  }
}

describe("FadeText", () => {
  const original = globalThis.ResizeObserver;
  afterEach(() => {
    globalThis.ResizeObserver = original;
    FakeResizeObserver.instances = [];
  });

  it("fades an overflowing label instead of adding an ellipsis", () => {
    globalThis.ResizeObserver = FakeResizeObserver as unknown as typeof ResizeObserver;
    const { container } = render(
      <FadeText className="block" fadeWidth={10}>
        A label that does not fit
      </FadeText>,
    );
    const label = container.firstElementChild as HTMLElement;
    expect(label.className).toContain("overflow-hidden");
    expect(label.className).not.toContain("text-ellipsis");
    expect(label.style.maskImage).toBe("");

    Object.defineProperty(label, "scrollWidth", { configurable: true, value: 200 });
    Object.defineProperty(label, "clientWidth", { configurable: true, value: 100 });
    act(() => FakeResizeObserver.instances.at(-1)?.trigger());
    expect(label.style.maskImage).toContain("linear-gradient");
    expect(label.style.maskImage).toContain("calc(100% - 10px)");
  });

  it("keeps a short label fully opaque", () => {
    globalThis.ResizeObserver = FakeResizeObserver as unknown as typeof ResizeObserver;
    const { container } = render(<FadeText className="block">Short</FadeText>);
    const label = container.firstElementChild as HTMLElement;
    Object.defineProperty(label, "scrollWidth", { configurable: true, value: 40 });
    Object.defineProperty(label, "clientWidth", { configurable: true, value: 100 });
    act(() => FakeResizeObserver.instances.at(-1)?.trigger());
    expect(label.style.maskImage).toBe("");
  });

  it("defaults span rendering to block so overflow clipping and stacked rows work", () => {
    const { container } = render(<FadeText>Title</FadeText>);
    const label = container.firstElementChild as HTMLElement;
    expect(label.tagName).toBe("SPAN");
    expect(label.className.split(/\s+/)).toContain("block");
  });

  it("allows callers to override display and preserves table-cell elements", () => {
    const { container: hiddenContainer } = render(<FadeText className="hidden sm:inline">Note</FadeText>);
    const hiddenLabel = hiddenContainer.firstElementChild as HTMLElement;
    expect(hiddenLabel.className.split(/\s+/)).toContain("hidden");
    expect(hiddenLabel.className.split(/\s+/)).not.toContain("block");

    const { container: tdContainer } = render(
      <table>
        <tbody>
          <tr>
            <FadeText as="td">Cell</FadeText>
          </tr>
        </tbody>
      </table>,
    );
    const td = tdContainer.querySelector("td") as HTMLElement;
    expect(td.className.split(/\s+/)).not.toContain("block");
  });
});
