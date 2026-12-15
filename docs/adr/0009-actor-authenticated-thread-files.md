---
status: superseded
---

# Deliver Thread files through Actor-authenticated gateway links

> **Status: Superseded by the v0.9 architecture** ([docs/v0.9/00-architecture-overview.md](../v0.9/00-architecture-overview.md)). This record is historical.

Guild owns the Thread attachment record, object storage, and Member-facing access. The hosted Actor uses an internal Agent Gateway URL for downloads and output uploads, with identity supplied by the egress gateway. This keeps file bytes out of the model's tool-result text and lets the same authorization boundary cover an attachment supplied by a Member or produced during a Turn.

## Decision

- Guild sends a bounded text excerpt or supported A2A image part for model input where applicable. The original bytes remain available through a Thread-scoped gateway URL. Paired Project files remain on the Member's Machine, while sandbox working files live with the Actor.
- A hosted download is an ordinary GET to the internal gateway. The configured destination receives a short-lived Actor JWT from Substrate egress. Guild resolves the Actor to the active Session and Task, checks current Agent access, and serves only the matching Thread's attachments. A copied URL carries no independent authority.
- A file-producing connector call follows the current tool and approval policy. Agent Gateway uses the delegated upstream identity to retrieve the bytes, then stages them through Guild's existing Turn upload route using the Actor credential. The tool result contains the direct download URL. An Actor can also upload a local output using that Turn's upload URL. Guild binds the staged output to the completing assistant event, and retries of the same upload resolve to one attachment.

## Deployed evidence and limits

Substrate's stock egress policy replaces the `Authorization: actor` request
placeholder with an Actor JWT. File responses include the non-secret header
alongside their direct URLs. See the [execution contract](../domain/003-execution.md#memory-and-files)
and [attachment routes](../../server/pkg/threads/attachments.go).
