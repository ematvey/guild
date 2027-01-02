// @vitest-environment happy-dom

import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import { EntityComposer } from "./EntityComposer";

vi.mock("../../lib/api/channels", async () => {
  const actual = await vi.importActual<typeof import("../../lib/api/channels")>("../../lib/api/channels");
  return {
    ...actual,
    listChannelMembers: vi.fn().mockResolvedValue([
      {
        id: "u-2",
        label: "Bob Smith",
        email: "bob@example.com",
        avatar_url: null,
        access_level: "edit",
      },
    ]),
  };
});

vi.mock("../access/access-api", () => ({
  listAccessPeople: vi.fn().mockResolvedValue([]),
}));

vi.mock("../thread/work-profiles-store", () => ({
  useWorkProfiles: () => ({
    profiles: [
      {
        id: "prof-coder",
        slug: "coder",
        label: "Factory Coder",
        description: "Builds code",
        is_default: false,
      },
    ],
    loading: false,
  }),
}));

vi.mock("../spaces/spaces-store", () => ({
  useSpaces: () => ({ spaces: [], loaded: true }),
}));

afterEach(() => {
  cleanup();
});

describe("EntityComposer", () => {
  it("renders auto-growing data-scrollable textarea, safe-area padding, and coarse-pointer targets", () => {
    const { container, getByLabelText } = render(
      <EntityComposer
        scopeKey="ch-1"
        channelId="ch-1"
        enableAttachments
        variant="floating"
        placeholder="Message #general"
        ariaLabel="Message #general"
        sendAriaLabel="Send message"
        onSend={vi.fn().mockResolvedValue(undefined)}
      />,
    );

    const textarea = getByLabelText("Message #general") as HTMLTextAreaElement;
    expect(textarea.hasAttribute("data-scrollable")).toBe(true);
    expect(container.innerHTML).toContain("pb-[max(0.75rem,env(safe-area-inset-bottom))]");
    expect(container.innerHTML).toContain("pointer-coarse:size-10");
    fireEvent.click(getByLabelText("Mention person, agent, project, or space"));
    expect(textarea.value).toBe("@");
    fireEvent.click(getByLabelText("Reference channel"));
    expect(textarea.value).toContain("#");
    expect(getByLabelText("Add files, mentions or references").getAttribute("aria-haspopup")).toBe("menu");
  });

  it("resets textarea height to auto and clears draft when scopeKey changes", () => {
    const { getByLabelText, rerender } = render(
      <EntityComposer
        scopeKey="ch-1"
        channelId="ch-1"
        variant="drawer"
        placeholder="Reply"
        ariaLabel="Reply"
        sendAriaLabel="Send"
        onSend={vi.fn().mockResolvedValue(undefined)}
      />,
    );

    const textarea = getByLabelText("Reply") as HTMLTextAreaElement;
    fireEvent.change(textarea, { target: { value: "Line 1\nLine 2\nLine 3", selectionStart: 20 } });
    textarea.style.height = "120px";

    rerender(
      <EntityComposer
        scopeKey="ch-2"
        channelId="ch-2"
        variant="drawer"
        placeholder="Reply"
        ariaLabel="Reply"
        sendAriaLabel="Send"
        onSend={vi.fn().mockResolvedValue(undefined)}
      />,
    );

    expect(textarea.value).toBe("");
    expect(textarea.style.height).toBe("auto");
  });

  it("restores rawBody (not mention-resolved body) on send failure on the same scope", async () => {
    const onSendError = vi.fn();
    let sentBody = "";
    const onSend = vi.fn().mockImplementation(async ({ body }) => {
      sentBody = body;
      throw new Error("network error");
    });

    const { getByLabelText } = render(
      <EntityComposer
        scopeKey="ch-1"
        channelId="ch-1"
        variant="inline"
        placeholder="Comment"
        ariaLabel="Comment"
        sendAriaLabel="Post comment"
        onSend={onSend}
        onSendError={onSendError}
      />,
    );

    const textarea = getByLabelText("Comment") as HTMLTextAreaElement;
    const raw = "Hey @Factory Coder please review";
    fireEvent.change(textarea, { target: { value: raw, selectionStart: raw.length } });
    fireEvent.keyDown(textarea, { key: "Enter" });

    await waitFor(() => {
      expect(onSend).toHaveBeenCalledTimes(1);
    });
    expect(sentBody).toContain("[");
    expect(sentBody).toContain("/mention/agent/prof-coder");

    await waitFor(() => {
      expect(textarea.value).toBe(raw);
    });
    expect(onSendError).toHaveBeenCalledTimes(1);
  });

  it("does not clobber the new scope draft when an earlier scope's send fails after switching", async () => {
    let rejectFirst!: (err: Error) => void;
    const firstPromise = new Promise<void>((_, reject) => {
      rejectFirst = reject;
    });
    const onSend = vi.fn().mockReturnValueOnce(firstPromise);
    const onSendError = vi.fn();

    const { getByLabelText, rerender } = render(
      <EntityComposer
        scopeKey="task:t-1"
        channelId="ch-1"
        variant="inline"
        placeholder="Comment"
        ariaLabel="Comment"
        sendAriaLabel="Post comment"
        onSend={onSend}
        onSendError={onSendError}
      />,
    );

    const textarea = getByLabelText("Comment") as HTMLTextAreaElement;
    fireEvent.change(textarea, { target: { value: "Draft on task 1", selectionStart: 15 } });
    fireEvent.keyDown(textarea, { key: "Enter" });

    await waitFor(() => {
      expect(onSend).toHaveBeenCalledTimes(1);
    });

    // Switch to task 2 and type a new draft while task 1 send is still in flight.
    rerender(
      <EntityComposer
        scopeKey="task:t-2"
        channelId="ch-1"
        variant="inline"
        placeholder="Comment"
        ariaLabel="Comment"
        sendAriaLabel="Post comment"
        onSend={onSend}
        onSendError={onSendError}
      />,
    );

    fireEvent.change(textarea, { target: { value: "Draft on task 2", selectionStart: 15 } });
    rejectFirst(new Error("send failed"));

    await new Promise((r) => setTimeout(r, 20));
    expect(textarea.value).toBe("Draft on task 2");
    expect(onSendError).not.toHaveBeenCalled();
  });

  it("surfaces extra swarm roster @mention candidates and inserts raw @handle", async () => {
    const { getByLabelText, getByRole } = render(
      <EntityComposer
        scopeKey="task:t-1"
        channelId={null}
        variant="inline"
        placeholder="Comment"
        ariaLabel="Comment"
        sendAriaLabel="Post comment"
        extraMentionCandidates={[
          { id: "m-1", handle: "research-lead-1", label: "@research-lead-1", secondary: "lead" },
          { id: "m-2", handle: "worker-1", label: "@worker-1", secondary: "worker" },
        ]}
        onSend={vi.fn().mockResolvedValue(undefined)}
      />,
    );

    const textarea = getByLabelText("Comment") as HTMLTextAreaElement;
    fireEvent.change(textarea, { target: { value: "@res", selectionStart: 4 } });

    const option = getByRole("option", { name: /@research-lead-1/i });
    fireEvent.click(option);

    expect(textarea.value).toBe("@research-lead-1 ");
  });
});
