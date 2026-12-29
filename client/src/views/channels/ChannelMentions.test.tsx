// @vitest-environment happy-dom

import { afterEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render } from "@testing-library/react";
import { applyWorkProfiles, resetWorkProfiles } from "../thread/work-profiles-store";
import { applyChannelList, resetChannelsStore } from "./channels-store";
import {
  ChannelMessageBody,
  findMentionTrigger,
  parseInternalGuildLink,
  resolveComposerEntityTags,
} from "./ChannelMentions";

afterEach(() => {
  resetWorkProfiles();
  resetChannelsStore();
});

describe("findMentionTrigger", () => {
  it("triggers @ and # at start of input or after whitespace", () => {
    expect(findMentionTrigger("@", 1)).toEqual({ kind: "@", start: 0, query: "" });
    expect(findMentionTrigger("@ali", 4)).toEqual({ kind: "@", start: 0, query: "ali" });
    expect(findMentionTrigger("hey @code-rev", 13)).toEqual({ kind: "@", start: 4, query: "code-rev" });
    expect(findMentionTrigger("line 1\n@bob", 11)).toEqual({ kind: "@", start: 7, query: "bob" });

    expect(findMentionTrigger("#", 1)).toEqual({ kind: "#", start: 0, query: "" });
    expect(findMentionTrigger("#eng", 4)).toEqual({ kind: "#", start: 0, query: "eng" });
    expect(findMentionTrigger("check #general", 14)).toEqual({ kind: "#", start: 6, query: "general" });
    expect(findMentionTrigger("line 1\n#ops-team", 16)).toEqual({ kind: "#", start: 7, query: "ops-team" });
  });

  it("does not trigger inside emails, headings, or after non-whitespace", () => {
    expect(findMentionTrigger("user@example", 12)).toBeNull();
    expect(findMentionTrigger("foo@bar", 7)).toBeNull();
    expect(findMentionTrigger("foo#bar", 7)).toBeNull();
    expect(findMentionTrigger("##heading", 9)).toBeNull();
    expect(findMentionTrigger("hello @alice world", 18)).toBeNull();
    expect(findMentionTrigger("hello #engineering world", 24)).toBeNull();
  });
});

describe("parseInternalGuildLink", () => {
  it("recognizes internal project, space, doc, channel, and app routes", () => {
    expect(parseInternalGuildLink("/project/proj-1")).toEqual({ path: "/project/proj-1", kind: "project" });
    expect(parseInternalGuildLink("/spaces/space-1")).toEqual({ path: "/spaces/space-1", kind: "space" });
    expect(parseInternalGuildLink("/spaces/space-1/doc/doc-9")).toEqual({
      path: "/spaces/space-1/doc/doc-9",
      kind: "space_doc",
    });
    expect(parseInternalGuildLink("/channels/ch-1")).toEqual({ path: "/channels/ch-1", kind: "channel" });
    expect(parseInternalGuildLink("/apps/app-1")).toEqual({ path: "/apps/app-1", kind: "app" });
    expect(parseInternalGuildLink("https://example.com/external")).toBeNull();
  });
});

describe("ChannelMessageBody", () => {
  it("highlights unmatched @mentions in plain semantic blue without breaking emails or code blocks", () => {
    const body = [
      "Hey @alice, please ask @code-reviewer. Cc user@example.com.",
      "",
      "Inline `@not-a-mention` stays code.",
      "",
      "```ts",
      "const handle = '@also-not-a-mention';",
      "```",
    ].join("\n");

    const { container } = render(<ChannelMessageBody body={body} />);
    const mentions = Array.from(container.querySelectorAll("span.text-blue-600")).map(
      (el) => el.textContent,
    );
    expect(mentions).toEqual(["@alice", "@code-reviewer"]);

    // Plain semantic text only (no background pill or border).
    for (const el of container.querySelectorAll("span.text-blue-600")) {
      expect(el.className).toContain("font-medium");
      expect(el.className).toContain("dark:text-blue-400");
      expect(el.className).not.toContain("bg-");
      expect(el.className).not.toContain("border");
    }

    // Email and code blocks remain intact.
    expect(container.textContent).toContain("user@example.com");
    const codeText = Array.from(container.querySelectorAll("code"))
      .map((el) => el.textContent)
      .join("\n");
    expect(codeText).toContain("@not-a-mention");
    expect(codeText).toContain("@also-not-a-mention");
  });

  it("recognizes #engineering as a clickable channel link and ignores unknown #tags", () => {
    applyChannelList([
      {
        id: "ch-eng-1",
        name: "engineering",
        topic: "Core platform updates",
        owner_user_id: "u-1",
        owner_label: "Alice",
        visibility: "org",
        access_level: "read",
        archived: false,
        last_seq: 10,
        last_message_at: null,
        unread_count: 0,
        member_count: 5,
        created_at: "2026-01-01T00:00:00Z",
        updated_at: "2026-01-01T00:00:00Z",
      },
    ]);

    const onNavigatePath = vi.fn();
    const { container } = render(
      <ChannelMessageBody
        body="See #engineering for details, not #nonexistent."
        onNavigatePath={onNavigatePath}
      />,
    );

    const link = container.querySelector('a[data-entity-kind="channel"]') as HTMLAnchorElement | null;
    expect(link).not.toBeNull();
    expect(link?.textContent).toBe("#engineering");
    expect(link?.getAttribute("href")).toBe("/channels/ch-eng-1");
    expect(link?.getAttribute("title")).toBe("Core platform updates · 5 members");
    expect(link?.className).toContain("text-blue-600");
    expect(link?.className).not.toContain("bg-");

    fireEvent.click(link!);
    expect(onNavigatePath).toHaveBeenCalledWith("/channels/ch-eng-1");

    // Unknown #tag stays plain text (only one channel link rendered).
    expect(container.querySelectorAll('a[data-entity-kind="channel"]')).toHaveLength(1);
    expect(container.textContent).toContain("#nonexistent");
  });

  it("recognizes @default as an interactive Agent card trigger and @alice as a Person card trigger", () => {
    applyWorkProfiles([
      {
        id: "prof-default",
        org_id: "org-1",
        slug: "default",
        label: "Default Agent",
        description: "General purpose assistant",
        harness_id: "h-1",
        model_route: "m-1",
        available_in_work: true,
        is_default_thread: true,
        is_default_routine: false,
        revision: 1,
        created_at: "2026-01-01T00:00:00Z",
        updated_at: "2026-01-01T00:00:00Z",
      },
    ]);

    const { container } = render(
      <ChannelMessageBody
        body="Ask @default and @alice about @unknown."
        members={[
          {
            id: "u-alice",
            label: "Alice",
            email: "alice@example.com",
            avatar_url: null,
            access_level: "owner",
          },
        ]}
        onMention={vi.fn()}
      />,
    );

    const agentTrigger = container.querySelector('button[data-entity-kind="agent"]');
    expect(agentTrigger).not.toBeNull();
    expect(agentTrigger?.textContent).toBe("@default");
    expect(agentTrigger?.className).toContain("text-blue-600");
    expect(agentTrigger?.className).not.toContain("bg-");

    const personTrigger = container.querySelector('button[data-entity-kind="person"]');
    expect(personTrigger).not.toBeNull();
    expect(personTrigger?.textContent).toBe("@alice");
    expect(personTrigger?.className).toContain("text-blue-600");

    // Unmatched @unknown stays a plain semantic blue span.
    const unmatched = container.querySelector("span.text-blue-600");
    expect(unmatched?.textContent).toBe("@unknown");
  });

  it("intercepts internal /spaces/... and /project/... Markdown links for SPA navigation", () => {
    const onNavigatePath = vi.fn();
    const { container } = render(
      <ChannelMessageBody
        body="Check [Roadmap](/project/proj-42), [Handbook](/spaces/sp-7), and [Runbook](/spaces/sp-7/doc/doc-3)."
        onNavigatePath={onNavigatePath}
      />,
    );

    const projectLink = container.querySelector('a[data-internal-entity="project"]') as HTMLAnchorElement | null;
    const spaceLink = container.querySelector('a[data-internal-entity="space"]') as HTMLAnchorElement | null;
    const docLink = container.querySelector('a[data-internal-entity="space_doc"]') as HTMLAnchorElement | null;

    expect(projectLink?.textContent).toContain("Roadmap");
    expect(projectLink?.getAttribute("href")).toBe("/project/proj-42");
    expect(projectLink?.className).toContain("inline-flex");
    expect(projectLink?.className).toContain("underline");
    expect(projectLink?.className).toContain("hover:bg-muted/60");

    expect(spaceLink?.textContent).toContain("Handbook");
    expect(spaceLink?.getAttribute("href")).toBe("/spaces/sp-7");

    expect(docLink?.textContent).toContain("Runbook");
    expect(docLink?.getAttribute("href")).toBe("/spaces/sp-7/doc/doc-3");

    fireEvent.click(projectLink!);
    fireEvent.click(spaceLink!);
    fireEvent.click(docLink!);

    expect(onNavigatePath).toHaveBeenNthCalledWith(1, "/project/proj-42");
    expect(onNavigatePath).toHaveBeenNthCalledWith(2, "/spaces/sp-7");
    expect(onNavigatePath).toHaveBeenNthCalledWith(3, "/spaces/sp-7/doc/doc-3");
  });
});

describe("resolveComposerEntityTags", () => {
  it("converts @Project and @Space tags to canonical Markdown links while preserving mentions and code", () => {
    const out = resolveComposerEntityTags(
      "Ask @alice about @Research and `@Research` plus @Q4 Roadmap.\n```\n@Research\n```",
      [
        { label: "Research", path: "/project/proj-1" },
        { label: "Q4 Roadmap", path: "/spaces/sp-2" },
      ],
    );
    expect(out).toBe(
      "Ask @alice about [Research](/project/proj-1) and `@Research` plus [Q4 Roadmap](/spaces/sp-2).\n```\n@Research\n```",
    );
  });

  it("serializes multi-word agent and person mentions as inline objects and renders them as single chips", () => {
    const body = resolveComposerEntityTags(
      "Ping @Factory Coder (Pi ACP) and @Alice Smith about this.",
      [
        { label: "Factory Coder (Pi ACP)", path: "/mention/agent/prof-coder", aliases: ["factory-coder"] },
        { label: "Alice Smith", path: "/mention/person/user-alice" },
      ],
    );
    expect(body).toBe(
      "Ping [@Factory Coder (Pi ACP)](/mention/agent/prof-coder) and [@Alice Smith](/mention/person/user-alice) about this.",
    );

    const { container } = render(
      <ChannelMessageBody
        body={body}
        members={[
          {
            id: "user-alice",
            label: "Alice Smith",
            email: "alice@example.com",
            avatar_url: null,
            access_level: "owner",
          },
        ]}
        onMention={vi.fn()}
      />,
    );

    const agentChip = container.querySelector('button[data-entity-kind="agent"]');
    const personChip = container.querySelector('button[data-entity-kind="person"]');
    expect(agentChip?.textContent).toBe("@Factory Coder (Pi ACP)");
    expect(personChip?.textContent).toBe("@Alice Smith");
  });
});
