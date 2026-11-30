import { SingleFlight } from "./operations.js";
import type { ConversationMapStore } from "../platform/store/conversations.js";

/** Combines concurrent first touches for the same chat in this process. */
export class ConversationDirectory {
  private readonly pending = new SingleFlight<string, number>();
  constructor(private readonly map: Pick<ConversationMapStore, "ensure">) {}

  ensure(chatId: string, create: () => Promise<number>): Promise<number> {
    return this.pending.run(chatId, () => this.map.ensure(chatId, create));
  }
}
