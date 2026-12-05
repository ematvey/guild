// Trait bindings live here too: each org picks which integration answers a
// trait (web_search, web_fetch). Without a binding, the first enabled
// provider in connector order wins it.

import { withTransaction, type PoolClient } from "../platform/db.js";
import {
  lockTraitBindings,
  parseTraitBindings,
  TRAIT_BINDINGS_KEY,
  type OrgKvStore,
} from "../platform/store/org-kv.js";
import { traitNames } from "@guild/integration-sdk";
export type TraitBindings = Record<string, string>;

export async function readTraitBindings(kv: Pick<OrgKvStore, "get">, orgId: string): Promise<TraitBindings> {
  return parseTraitBindings(await kv.get(orgId, TRAIT_BINDINGS_KEY));
}

/** Writes one binding while serializing with instance slug changes. */
export async function writeTraitBinding(
  kv: OrgKvStore,
  orgId: string,
  trait: string,
  provider: string | null,
  validate: (client: PoolClient) => Promise<void>,
): Promise<TraitBindings> {
  if (!traitNames().includes(trait)) throw new Error(`unknown trait ${trait}`);
  return withTransaction(kv.pool, async (client) => {
    await lockTraitBindings(client, orgId);
    await validate(client);
    const bindings = parseTraitBindings(await kv.get(orgId, TRAIT_BINDINGS_KEY, client));
    if (provider === null) delete bindings[trait];
    else bindings[trait] = provider;
    await kv.put(orgId, TRAIT_BINDINGS_KEY, JSON.stringify(bindings), client);
    return bindings;
  });
}
