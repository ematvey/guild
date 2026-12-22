// @vitest-environment happy-dom
import { useEffect, useRef, useState } from "react";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { Frame } from "./frame";

afterEach(cleanup);

function Thread() {
  const [expandSeq, setExpandSeq] = useState<number | null>(null);
  const [found, setFound] = useState(false);
  const pane = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (expandSeq === null) return;
    setFound(!!pane.current?.querySelector('[data-message-seq="2"]'));
  }, [expandSeq]);
  return (
    <div>
      <button onClick={() => setExpandSeq(2)}>jump</button>
      <div ref={pane}>
        <Frame title="worked" forceOpen={expandSeq === 2}>
          <div data-message-seq={2}>matched</div>
        </Frame>
      </div>
      <span>{found ? "found" : "missing"}</span>
    </div>
  );
}

describe("Frame forceOpen", () => {
  it("mounts forced-open children in the commit that flips forceOpen", () => {
    render(<Thread />);
    expect(screen.getByText("missing")).toBeTruthy();
    fireEvent.click(screen.getByText("jump"));
    expect(screen.getByText("matched")).toBeTruthy();
    expect(screen.getByText("found")).toBeTruthy();
  });
});
