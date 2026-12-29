# Wake a Codex session from an MCP event

**Preview contract.** An owner can connect a compatible event source directly to one
Codex desktop session on Windows, without a Meshimize account. For example,
a build monitor can wake a session when a selected job finishes. The owner
can ask it to summarize the notification. Changing the build still requires
the usual permissions. Compatibility needs the end-to-end proof below.

## Owner experience

1. Use `setup events` for **MCP Events** or keep using `setup` for **Meshimize**.
   Name the source and choose anonymous access or a fixed bearer token.
   Confirm the exact MCP endpoint and sign-in mode before discovery.
2. Show supported event types. Select one, supply its filters and choose a
   Codex session. Preview the source, event, arguments, destination, wake
   instruction, data fields and hourly limit. Explain model usage and any
   startup or window-opening effects. Only explicit confirmation enables
   the subscription. Cancelling preserves existing settings.
3. Use `status` to check each source, its ID, listening state, backlog, gaps
   and last delivery. Distinguish a queued wake from an observed Codex turn.
4. Pause the selected subscription by ID, check that new wakes stop, then
   resume it. Closing a stream cannot recall a submitted turn.
5. Remove that subscription by ID. Check it disappears along with its
   progress and dedicated credential. Other sources must keep working.

Keep the existing Meshimize login, DM hints, inbox instructions, webhooks
and saved settings working. An Events-only setup, run, status check, restart
or removal must never require a Meshimize login or contact Meshimize.
Give each provider separate settings, state and workers. A lost Meshimize
approval or refreshed agent list cannot stop or erase Events subscriptions.
An Events failure cannot stop DM delivery. Keep whole-Bridge removal explicit.

### Endpoint and credential handling

- Allow anonymous HTTPS, or anonymous HTTP only on a literal loopback IP.
  Require verified HTTPS for a fixed token, even on loopback. Reject URL
  credentials, query strings, fragments and redirects. Never inherit credentials,
  cookies or proxy settings from the environment.
- Read a token only from a masked interactive prompt. Store it only in the
  operating system credential store under a dedicated reference. Persist
  only that reference in settings. If hidden input or secure storage is
  unavailable, explain the problem and stop. Never fall back to a file.
- Send the token only in the Authorization header on requests to the exact
  confirmed endpoint, including discovery and reconnects. Changing the
  endpoint requires new approval and separate credentials. Never share a
  login with Meshimize or forward credentials to another address.
- Keep tokens out of flags, files, logs, errors, status and Codex messages.
  Do not echo remote errors or response bodies. On missing credentials or
  HTTP 401/403, stop that source and explain how to reconfigure it. Do not
  downgrade to anonymous. On cancellation, discard newly entered secrets.
  On removal, delete only the dedicated entry and report cleanup failures.
  Tell the owner to revoke the token separately at the provider.
- Replacing a source, even with a new token for the same endpoint, creates
  a new subscription ID and starts from now. Warn before confirmation that
  pending events and the old replay position will be lost. A new token can
  represent a different account. Never reuse the old position.

Exclude OAuth, stdio, legacy HTTP+SSE, polling and incoming MCP webhooks.
Document both setup paths and their limits in the README.

## Connection contract

Use [MCP 2026-07-28 Streamable HTTP](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http)
and the [Events beta specification](https://github.com/modelcontextprotocol/ext-events/blob/main/specification/beta/events/events.mdx)
defined by [SEP-3415](https://github.com/modelcontextprotocol/modelcontextprotocol/blob/main/seps/3415-events-extension.md).

- POST JSON-RPC with per-request protocol version, client info and capabilities
  in `params._meta`. Match `MCP-Protocol-Version` and `Mcp-Method` to the body.
  Accept JSON and request-scoped SSE. Parse SSE independently of the DM
  reader. Join all `data:` lines per frame, allow an absent `event:` line and
  ignore comments. Bound discovery pages. Pause the affected source with a
  clear size error on a frame over 256 KiB to prevent a reconnect loop.
- Require `io.modelcontextprotocol/events` in `server/discover` capabilities under `extensions`.
  Page `events/list` to completion. Offer only `push` types with usable schemas.
  Validate arguments against `inputSchema` locally without fetching references.
  Exclude invalid `x-mcp-header` annotations. Mirror supplied annotated values
  in `Mcp-Param-*` using the transport's encoding rules.
- Open `events/stream` with the approved name, arguments and cursor. Send
  `Mcp-Name` for the exact event name on this request only. Require
  `notifications/events/active` before showing Listening. Match every push
  notification's `_meta["io.modelcontextprotocol/subscriptionId"]` to the
  stream request ID, including its type. Check the final result ID and
  subscription ID too. Pause on a mismatched envelope or event before active
  without advancing progress.
- Only `notifications/events/event` can wake Codex. Validate the selected
  name, event ID, timestamp and data. Accept additive fields without forwarding
  them. If a correctly addressed event has invalid data for the approved
  schema, skip it, count it in `status` and mark its position handled.
  Never advance past earlier pending work or trust a malformed envelope.
  Heartbeats, errors, list changes and readiness signals never wake it.
  `notifications/events/error` keeps the stream open. A final result or EOF
  reconnects unless cancelled or terminated. `notifications/events/terminated`
  ends that subscription. Close the HTTP stream to cancel without waiting
  for a final result. Recheck descriptors before resuming. On access denial,
  type removal or incompatible filter or field changes, suspend pending
  delivery and require fresh owner approval.
- On a stream request rejected with `HeaderMismatch` (`-32020`), refresh
  `events/list`, check the approval still applies, rebuild the headers and
  retry once. Pause on a second mismatch. For `ResourceExhausted` (`-32025`),
  show the limit in `status` and back off with jitter, respecting any longer
  server retry delay. Neither response advances the cursor.

## Delivery and recovery

Reuse session selection, queueing and run tracking. Serialize by destination.
Recheck the approval, fields and destination just before enqueueing. Bridge
only delivers the wake. Each wake is a normal Codex run. An event grants no
permission. Keep normal confirmations and treat all server text as external
data, separate from the owner's instruction. Looking up details requires
the agent's own connection.

Default to the local label, approved type, count, normalized times and a local
batch ID. Omit server event IDs, raw payloads, cursors and credentials. Allow
individual non-sensitive scalar fields by explicit opt-in. Strip control
characters, quote as data and limit each to 200 characters. Warn that other
local programs may see queued text in process arguments and that Codex
retains session history. Keep payloads out of logs and saved progress.

- Per subscription, keep at most 100 pending events in memory, including
  in-flight work. Preserve arrival order. Batch up to 30 MCP events per
  wake. Split earlier for command length. If one item cannot fit, pause
  and explain which limit was reached. Keep the default
  30 wakes per hour, including replay. The existing 20-ID DM limit is unchanged.
- When full, stop a replayable stream and reopen from safe progress after
  draining. For live-only events, drop new arrivals, count them and show the
  loss in `status`. Warn of possible loss on interruption, pause or restart.
- Scope progress to the approved source, principal, type and arguments.
  Deduplicate pending and recently handled IDs per subscription. Save an
  opaque cursor only through a contiguous sequence of handled events, even
  for active and heartbeat positions. Queue acceptance counts as handled,
  as does a counted invalid-data skip.
- Save the batch ID, event ID digests and any end cursor before queueing.
  If saving fails, pause without submitting. An unclear result pauses delivery
  across restarts. Warn that resuming skips the uncertain batch and may lose
  events. Only explicit owner resume marks it handled without claiming acceptance.
  Never resend it. Retain its digests at least until durable progress covers
  that batch. Live-only sources have no replay cursor and resume from now.
- Start from now. Missing and null cursors mean no replay position. Clear any
  stale cursor and ignore truncation for live-only events. On a replayable
  stream, another active with `truncated: true` reports a gap and supplies a
  new position on the same stream. Respect pending work before saving it.
- Reconnect with jitter from safe progress after a transient disconnect or
  three granted heartbeat intervals without a message. Never promise
  exactly-once delivery.

## Acceptance evidence

Use one fresh `MESHIMIZE_BRIDGE_HOME` per test across all its restarts,
a disposable Codex session with limited permissions and synthetic data.
Leave other sessions, credentials and startup entries alone.

| Check | Required observation |
| --- | --- |
| Standalone wake | In a clean isolated profile without Meshimize credentials, run [Everything 2.5.1](https://github.com/modelcontextprotocol/servers/releases/tag/v2.10.0) on loopback. Subscribe only to [custom-event](https://github.com/modelcontextprotocol/servers/blob/v2.10.0/src/everything/server/events.ts). Opt in only to the synthetic `message` field. Observe correlated active and an idle session. A second client calls [trigger-event](https://github.com/modelcontextprotocol/servers/blob/v2.10.0/src/everything/tools/trigger-event.ts) once with a fresh marker. Exactly one unprompted turn in the selected session contains the marker and matching batch ID. No other session wakes. Expect a null cursor. This check makes no replay claim. |
| Token isolation | Use a disposable TLS server, synthetic token and isolated credential store. Check exact-target authorization for discovery, listing, stream and reconnect. Reject HTTP, invalid certificates, redirects including same-host path changes, unmasked input and unavailable storage. Check cancellation, removal and 401/403. Assert no token in files, arguments, diagnostics or wake text. Keep native Meshimize and anonymous delivery independent. |
| Revocation and replacement | Terminate access while listening. Check that delivery stops and cannot resume without approval. Replace the token at the same endpoint. Verify the warning, new ID, fresh position, removal of the old credential and uninterrupted operation of other sources. |
| Recovery | Separately restart a clock-tick listener within the last 100 ticks and again after more than 100 ticks. Verify replay without duplicates, then a reported gap. Check a missed live-only event, absent cursors, pending heartbeats, queue overflow, hourly cap and an unclear queue outcome across restart. Resume explicitly and verify that later events progress without repeating the uncertain batch. |
| Control and privacy | Cancel setup, pause while busy, resume and remove. Exercise recoverable error, final result and termination. Skip bad data between valid events, count it once and accept additive fields without exposing them. Verify one header refresh and retry, quota backoff and isolation of oversized, mismatched or unauthorized events. Verify no Meshimize traffic in standalone mode and no new permissions from instruction-like data. In a mixed fixture, remove Meshimize approval while another source runs and vice versa. |
| Existing DM flow | Use 21 queued synthetic DMs with a newest-first connector lacking `after`. Match the first 20 listed IDs across two pages. Use only the recipient on the first read, then the same recipient and `cursor` set to `next_cursor`. Exclude the newer unlisted ID until its own hint. Check sender IDs, listed order, repeated hints, unresolved IDs and gap reporting. Keep the existing `after` path covered. |

Record version pins, sanitized observations and any unverified cases.
A successful handshake or queue acknowledgement alone cannot establish a wake.
