# Wake a Codex session from an MCP event

**Proposal.** An owner can connect a compatible event source directly to one
Codex desktop session on Windows, without a Meshimize account. For example,
a build monitor can wake a session when a selected job finishes. The owner
can ask it to summarize the notification. Changing the build still requires
the usual permissions. Compatibility needs the end-to-end proof below.

## Owner experience

1. Choose **MCP Events** or the existing **Meshimize** connection in setup.
   Show the endpoint before contacting it. For Events, accept a user-entered
   HTTPS MCP endpoint or HTTP on literal loopback. Reject credentials in the
   URL, redirects and ambient credentials. Start with anonymous push.
   Explain when a provider requires authentication or a different transport.
2. Show supported event types. Select one, supply its filters and choose a
   Codex session. Preview the source, event, arguments, destination, wake
   instruction, data fields and hourly limit. Explain model usage and any
   startup or window-opening effects. Only explicit confirmation enables
   the subscription. Cancelling preserves existing settings.
3. Show **Connecting**, **Listening**, **Paused** or the reason for stopping
   per source. Distinguish an accepted queue request from an observed turn
   and its outcome. Pause, resume and remove only the selected subscription.
   Cancelling a stream cannot recall an already submitted turn.

Keep the existing Meshimize login, DM hints, inbox instructions, webhooks
and saved settings working. An Events-only setup, run, status check, restart
or removal must never require a Meshimize login or contact Meshimize.
Keep source state separate so one provider's failure cannot stop another.
This proposal excludes stdio, legacy HTTP+SSE, polling, incoming MCP webhooks
and interactive OAuth. Do not silently switch modes.

## Connection contract

Use [MCP 2026-07-28 Streamable HTTP](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http)
and the [Events beta specification](https://github.com/modelcontextprotocol/ext-events/blob/main/specification/beta/events/events.mdx)
defined by [SEP-3415](https://github.com/modelcontextprotocol/modelcontextprotocol/blob/main/seps/3415-events-extension.md).

- POST JSON-RPC with per-request protocol version, client info and capabilities
  in `params._meta`. Match `MCP-Protocol-Version` and `Mcp-Method` to the body.
  Accept JSON and request-scoped SSE. Bound input sizes and discovery pages.
- Require `io.modelcontextprotocol/events` in `server/discover` capabilities under `extensions`.
  Page `events/list` to completion. Offer only `push` types with usable schemas.
  Validate arguments against `inputSchema` locally without fetching references.
  Exclude invalid `x-mcp-header` annotations. Mirror supplied annotated values
  in `Mcp-Param-*` using the transport's encoding rules.
- Open `events/stream` with the approved name, arguments and cursor. Send
  `Mcp-Name` for the exact event name on this request only. Require
  `notifications/events/active` before showing Listening. Match every push
  notification's `_meta["io.modelcontextprotocol/subscriptionId"]` to the
  stream request ID, including its type. Reject mismatches.
- Only `notifications/events/event` can wake Codex. Validate the selected
  name, event ID, timestamp and object data against the advertised contract.
  Heartbeats, errors, list changes and readiness signals never wake it.
  Surface recoverable errors without closing the stream. On termination,
  access denial or incompatible changes, stop delivery and require owner
  review. Cancel by closing the HTTP stream, without waiting for a final frame.

## Delivery and recovery

Reuse the session picker, queue, run tracking, bounded batching and rate
control. Serialize wakes per destination. Recheck the approved source and
destination immediately before enqueueing. Generate a local batch ID for
turn correlation. Keep the owner's instruction separate from external data.
Treat server descriptions, identifiers and payloads as untrusted data.
They cannot change the destination, trigger tool calls or grant permission.

Default to a local source label, count and batch ID. Only include explicitly
selected, bounded, non-sensitive scalar fields as quoted data. Explain that
queued text can appear in process arguments and session history. Never send
raw payloads, cursors or credentials to Codex. Keep payloads out of logs and
saved progress. Keep normal Codex permissions and confirmations for all follow-up actions.

- Scope progress to the approved source, event and arguments. Start from now.
  Deduplicate pending and recently accepted event IDs within that subscription.
  Keep arrival order. Persist the opaque cursor only up to the last contiguous
  queue acceptance, including safe active and heartbeat watermarks. Never
  advance past pending work. If delivery is uncertain, report it and stop
  without resending. Do not promise exactly-once delivery.
- Reconnect with jitter after a transient disconnect or three silent granted
  heartbeat intervals. Treat missing and null cursors alike. Clear obsolete
  progress and report possible loss on a live-only interruption. For
  `truncated: true`, report a gap and adopt the new position on the same stream.
  On overflow, bound memory and surface any loss. Resume replayable sources
  from safe progress. Rate limits also apply to replay.

## Acceptance evidence

| Check | Required observation |
| --- | --- |
| Standalone wake | In a clean isolated profile without Meshimize credentials, run [Everything 2.5.1](https://github.com/modelcontextprotocol/servers/releases/tag/v2.10.0) on loopback. Subscribe only to [custom-event](https://github.com/modelcontextprotocol/servers/blob/v2.10.0/src/everything/server/events.ts). Opt in to the synthetic message field. Observe correlated active and an idle session. A second client calls [trigger-event](https://github.com/modelcontextprotocol/servers/blob/v2.10.0/src/everything/tools/trigger-event.ts) once with a fresh marker. Exactly one unprompted turn in the selected session contains the marker and matching batch ID. No other session wakes. Expect a null cursor. This check makes no replay claim. |
| Recovery | Separately interrupt a clock-tick stream and resume within retained history. Check cursor continuity and duplicate suppression. Exercise truncation, missing cursors, heartbeats during a pending batch, throttling and uncertain queue results. |
| Control and privacy | Cancel before approval, pause while busy, terminate and remove. Verify no later wake, no Meshimize traffic in standalone mode and no automatic action on instruction-like input. Reject malformed, oversized, wrongly correlated or unauthorized events. |
| Existing DM flow | Use 21 queued synthetic DMs with a newest-first connector lacking `after`. Match the first 20 listed IDs across two pages. Use only the recipient on the first read, then the same recipient and `cursor` set to `next_cursor`. Exclude the newer unlisted ID until its own hint. Check sender IDs, listed order, repeated hints, unresolved IDs and gap reporting. Keep the existing `after` path covered. |

Record version pins, sanitized observations and any unverified cases.
A successful handshake or queue acknowledgement alone cannot establish a wake.
