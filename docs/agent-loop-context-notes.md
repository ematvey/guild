# Agent loop context notes

This note covers how the agent loop spends the model context window, and which
optimizations to evaluate next. [Execution](domain/003-execution.md) defines the
implemented behavior. Sections marked as open items below are not implemented.

## Current behavior

- **Accounting.** Occupancy comes from the last provider response, or from the
  message estimate when the response has no usage. A turn compacts proactively
  before a model step when occupancy reaches the limit minus the reserve. The
  reserve is 20% of the limit, capped at half the limit. On the default 262,144
  window the trigger point is 209,715 tokens.
- **Tool results.** Each tool result in history is capped at 64 KiB. Larger
  output keeps a head of 2/3 and a tail of 1/3. The notice names the saved file
  in the workspace, and the model reads more with `exec`.
- **Pruning.** `PruneLargeToolResults` reduces oversized tool results to 4 KiB
  head and 1 KiB tail. It runs only inside `Compact`, not during the step loop.
- **Compaction.** The split point is a safe user-message boundary. The kept tail
  is up to min(16% of the limit, 20,000 tokens). The summarizer uses the
  conversation model and an eight-section checkpoint prompt. The prefix becomes
  one user message (`[Compacted conversation checkpoint]`), followed by the
  kept tail. The tail is stored in `turn_commands` as `restate_compaction_tail`.
- **Hydration.** A cold session starts at the latest compaction anchor, then
  inserts the stored tail and the context blocks.
- **Reasoning.** `reasoning_content` returns to the provider for every assistant
  message that made a tool call (`llm_request.go`).
- **Prefix cache.** History is append-only within a turn, so each request
  extends the previous request and the provider prefix cache hits. The
  summarization call replays the system prompt, tools, and shadowed messages to
  stay a prefix of the last routed request.

## Measured example

One real Thread had two proactive compactions on the default 256K window.

| Metric | Compaction 1 | Compaction 2 |
|---|---|---|
| `tokens_before` | 210,913 | 210,608 |
| Summary size | 19,506 chars | 16,804 chars |
| Summary call input / output | 64,436 / 5,367 | 111,918 / 4,763 |
| `cached_tokens` on summary call | 1 | 1 |
| Kept tail | 14 messages | 14 messages |

After compaction 2, occupancy grew from 31,006 to 142,816 tokens in 19 steps.
The growth matches tool results plus assistant output almost exactly.

| Source | Size | Share |
|---|---|---|
| Tool results | 315,913 chars ≈ 96k tokens | 86% |
| Replayed reasoning | 31,296 chars ≈ 9k tokens | 8% |
| Tool-call arguments | 17,829 chars ≈ 5k tokens | 5% |

Two tool results hit the 64 KiB cap in that one turn. One URL was scraped
before compaction and again after it, which cost about 20k tokens.

At a turn start after an 18-minute pause, the input was 159,657 tokens with
153,742 cached (96.3%). The prefix matched because earlier messages, including
reasoning, were replayed unchanged. Turns after long pauses missed the cache
(`cached_tokens = 1`), as expected from cache expiry.

## Open optimization items

1. **Append-time cap for web tool results.** Lower the inline cap for scraped
   pages, for example to 8 KiB, and keep the workspace file path in the notice.
   This shrinks history at append time and stays cache-safe.
2. **Per-turn tool byte budget.** Track the bytes added to one turn, and prune
   the oldest tool results when the turn crosses the budget. Any rewrite of
   earlier messages breaks the prefix cache, so compare the saved context with
   the lost cache before shipping.
3. **Reasoning at turn boundaries.** The provider needs reasoning inside the
   active turn. Reasoning from finished turns is a candidate for removal, but
   removing it changes the prefix at the first earlier assistant message and
   loses the cross-turn cache hit. Measure the cache cost before choosing.
4. **Duplicate tool calls.** Tell the model when a URL or query already sits in
   history, so it can read the earlier result instead of fetching it again.
5. **Compaction cache reuse.** The summary call intends to reuse the provider
   prefix cache. Pruning in `Compact` rewrites earlier messages, so the cache
   misses and the call pays full input. Either keep the prefix unchanged for
   the summary call, or state in the design that the cache does not apply.
6. **Compaction trigger point.** At 80% of the window the summary input is
   large. A lower trigger, or a trigger on uncompacted bytes, would keep the
   summary call smaller. Balance this against more frequent compactions.
7. **Reasoning in the summary transcript.** `Compact` includes reasoning text
   in the transcript sent to the summarizer. This grows the summary input.
