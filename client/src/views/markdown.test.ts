// @vitest-environment happy-dom
import { describe, expect, it } from "vitest";
import { parseInternalGuildLink } from "./markdown";

describe("parseInternalGuildLink", () => {
  it("classifies swarm templates and live swarm instances", () => {
    expect(parseInternalGuildLink("/agents/swarm:11111111-1111-1111-1111-111111111111")).toEqual({
      path: "/agents/swarm:11111111-1111-1111-1111-111111111111",
      kind: "swarm",
    });
    expect(parseInternalGuildLink("/agents/swarm:run:22222222-2222-2222-2222-222222222222")).toEqual({
      path: "/agents/swarm:run:22222222-2222-2222-2222-222222222222",
      kind: "swarm_instance",
    });
    expect(parseInternalGuildLink("/agents/swarm%3Arun%3A22222222-2222-2222-2222-222222222222")).toEqual({
      path: "/agents/swarm%3Arun%3A22222222-2222-2222-2222-222222222222",
      kind: "swarm_instance",
    });
    expect(parseInternalGuildLink("/agents/swarm:task:33333333-3333-3333-3333-333333333333")).toEqual({
      path: "/agents/swarm:task:33333333-3333-3333-3333-333333333333",
      kind: "swarm_instance",
    });
  });

  it("classifies other Guild entities across personal chats", () => {
    expect(parseInternalGuildLink("/agents/agent-1")?.kind).toBe("agent");
    expect(parseInternalGuildLink("/task/RES-1")?.kind).toBe("task");
    expect(parseInternalGuildLink("/boards/b1/tasks/t1")?.kind).toBe("task");
    expect(parseInternalGuildLink("/project/p1/tasks/t1")?.kind).toBe("task");
    expect(parseInternalGuildLink("/project/p1/thread/c1")?.kind).toBe("thread");
    expect(parseInternalGuildLink("/thread/c1")?.kind).toBe("thread");
    expect(parseInternalGuildLink("/boards/b1")?.kind).toBe("board");
    expect(parseInternalGuildLink("/channels/ch1")?.kind).toBe("channel");
    expect(parseInternalGuildLink("/project/p1")?.kind).toBe("project");
    expect(parseInternalGuildLink("/spaces/s1/doc/d1")?.kind).toBe("space_doc");
    expect(parseInternalGuildLink("/spaces/s1")?.kind).toBe("space");
    expect(parseInternalGuildLink("/apps/a1")?.kind).toBe("app");
    expect(parseInternalGuildLink("/skills/my-skill")?.kind).toBe("skill");
    expect(parseInternalGuildLink("/routines/a1/r1")?.kind).toBe("routine");
    expect(parseInternalGuildLink("https://external.example.com/agents/swarm:123")).toBeNull();
  });
});
