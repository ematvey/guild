import { describe, expect, it } from "vitest";
import { type MemberAuthConfig, toMemberAuthInput } from "../../../controlcenter/src/integrations/gateway-api";

describe("toMemberAuthInput", () => {
  it("preserves custom token_header and non-empty token_prefix", () => {
    const cfg: MemberAuthConfig = {
      enabled: true,
      method: "personal_token",
      url_override: "https://api.example.com/mcp",
      ceiling: "write",
      audience_mode: "org",
      allowed_roles: [],
      effective_roles: [],
      oauth_config: {},
      token_header: "X-API-Key",
      token_prefix: "Token ",
      required_teams: [],
      secret_keys: [],
    };

    const input = toMemberAuthInput(cfg);
    expect(input.token_header).toBe("X-API-Key");
    expect(input.token_prefix).toBe("Token ");
  });

  it("explicitly preserves empty string token_prefix", () => {
    const cfg: MemberAuthConfig = {
      enabled: true,
      method: "personal_token",
      ceiling: "read",
      audience_mode: "org",
      allowed_roles: [],
      effective_roles: [],
      oauth_config: {},
      token_header: "X-Custom-Token",
      token_prefix: "",
      required_teams: [],
      secret_keys: [],
    };

    const input = toMemberAuthInput(cfg);
    expect(input.token_header).toBe("X-Custom-Token");
    expect("token_prefix" in input).toBe(true);
    expect(input.token_prefix).toBe("");
  });

  it("omits token_header and token_prefix when undefined", () => {
    const input = toMemberAuthInput(undefined);
    expect("token_header" in input).toBe(false);
    expect("token_prefix" in input).toBe(false);
  });
});
