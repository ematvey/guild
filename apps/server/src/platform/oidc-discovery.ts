import { ApiError } from "./errors.js";

interface Discovery {
  authorization_endpoint: string;
  token_endpoint: string;
  userinfo_endpoint?: string;
}

export async function fetchDiscovery(issuer: string, signal?: AbortSignal): Promise<Discovery> {
  const url = `${issuer.replace(/\/+$/, "")}/.well-known/openid-configuration`;
  let res: Response;
  try {
    res = await fetch(url, { signal });
  } catch (error) {
    throw ApiError.internal(`oidc discovery failed: ${(error as Error).message}`);
  }
  if (!res.ok) throw ApiError.internal(`oidc discovery failed: ${res.status} ${res.statusText}`);
  try {
    const body = (await res.json()) as Partial<Discovery>;
    if (typeof body.authorization_endpoint !== "string" || typeof body.token_endpoint !== "string") {
      throw new Error("missing endpoints");
    }
    return {
      authorization_endpoint: body.authorization_endpoint,
      token_endpoint: body.token_endpoint,
      userinfo_endpoint: body.userinfo_endpoint,
    };
  } catch (error) {
    throw ApiError.internal(`oidc discovery parse failed: ${(error as Error).message}`);
  }
}
