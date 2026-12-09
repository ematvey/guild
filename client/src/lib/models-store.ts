// Historical model display metadata from the member WebSocket.

import type { ModelOption } from "@guild/wire/types";
import { createStore } from "./store";

const models = createStore<ModelOption[] | null>(null);

export const subscribeModels = models.subscribe;

/** The current list, or null until the first push. */
export const modelsSnapshot = models.get;

/** Replaces the list (the `model_list` frame). */
export function applyModelList(next: ModelOption[]): void {
  models.set(next);
}

/** Drops the list (sign-out resets it with every other store). */
export const clearModelList = models.reset;
