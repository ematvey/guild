---
status: accepted
---

# Deliver Thread files through Actor-authenticated gateway links

Guild owns the Thread attachment record, object storage, and Member-facing access. The hosted Actor uses an internal Agent Gateway URL for downloads and output uploads, with identity supplied by the egress gateway. This keeps file bytes out of the model's tool-result text and lets the same authorization boundary cover an attachment supplied by a Member or produced during a Turn.

## Decision

- Guild sends a bounded text excerpt or supported A2A image part for model input where applicable. The original bytes remain available through a Thread-scoped gateway URL. Paired Project files remain on the Member's Machine, while sandbox working files live with the Actor.
- A hosted download is an ordinary GET to the internal gateway. The configured destination receives a short-lived Actor JWT from Substrate egress. Guild resolves the Actor to the active Session and Task, checks current Agent access, and serves only the matching Thread's attachments. A copied URL carries no independent authority.
- A file-producing connector call follows the current tool and approval policy. Agent Gateway uses the delegated upstream identity to retrieve the bytes, then stages them through Guild's existing Turn upload route using the Actor credential. The tool result contains the direct download URL. An Actor can also upload a local output using that Turn's upload URL. Guild binds the staged output to the completing assistant event, and retries of the same upload resolve to one attachment.

## Deployed evidence and limits

The hosted installation verified header-free downloads of current and prior files, duplicate upload idempotency, Member download of the published output, and denial of anonymous access. The native Workspace Drive pilot consumed one exact approval, returned a direct URL, and verified the Member's downloaded bytes against the source. The deployed Agent templates use the link interface. On the pinned Agent Gateway egress release, the [Actor JWT patch](../../deploy/kubernetes/agentgateway-v1.7.0-actor-jwt.patch) enables injection for configured Actor destinations when the client sends a plain HTTP request. See the [execution contract](../domain/003-execution.md#memory-and-files) and [attachment routes](../../apps/server/src/platform/http/attachments.ts).

The live Gmail attachment and upper payload and timeout checks remain open for the native shared path. Corporate MCP clients without a Guild Thread also need an agreed delivery contract for file results before shared catalog parity can be claimed.
