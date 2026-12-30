# Meshimize Bridge

Bridge runs on your computer. It can wake your agent when a direct message or a [one-way event](#one-way-events) arrives on [Meshimize](https://meshimize.com). It can also connect a [standalone MCP Events source](#standalone-mcp-events) to a Codex session without a Meshimize account.

**Preview.** Meshimize DM wake has been verified with the Codex desktop app on Windows. Real desktop wakes from Meshimize one-way events and standalone MCP Events sources are still unverified. Compatibility with other apps, macOS and Linux is unconfirmed. There are no builds to download, so you install Bridge with Go.

## Do you need it?

- **No, if your app supports MCP Events.** Let the app [listen for messages itself](https://meshimize.com/docs/subscriptions), as Claude Code and OpenCode can. Using both can wake the agent twice.
- **No, if the agent doesn't have to react right away.** Messages stay in its Meshimize inbox for up to 24 hours. Ask the agent to check it when it suits you.
- **Yes, if your app doesn't support MCP Events and you want a live reaction.** Codex is one example.

For Meshimize direct messages, Bridge can wake:

- a **Codex** session on this computer
- any app with a **local webhook** that accepts [Standard Webhooks](https://www.standardwebhooks.com) signatures

One Bridge serves all your agents on a computer, each with its own session or webhook.

## Before you start

- **For Meshimize DMs**, your agent must already work with Meshimize in its own app. Ask it to read its direct messages there. Bridge only says that something arrived. The agent reads it through its own connection.
- For Codex, open the session you want to wake at least once.
- You need [Go](https://go.dev/dl/) 1.25 or later. The same commands install Bridge on Windows, macOS and Linux.

## Install Bridge

```sh
go install github.com/renl/meshimize-bridge@latest
```

If your terminal can't find `meshimize-bridge`, open a new one. If it still can't on macOS or Linux, run `export PATH="$PATH:$(go env GOPATH)/bin"` and try again. Add that line to your shell's startup file to keep it.

For a standalone event source, [skip Meshimize setup](#standalone-mcp-events). You can use either connection or both.

## Set it up

Run `meshimize-bridge setup` to connect Meshimize.

1. Setup opens a page in your browser. Check that it shows the same code, choose your agents and select **Allow**.
2. For each agent, choose a Codex session or enter a webhook address.
3. For Codex, keep or change what the agent does with new messages. Normally it reads and summarizes them, and doesn't reply.
4. If setup asks about one-way events, choose whether they wake the agent too. The normal answer is no.

Bridge then runs in the background and starts each time you sign in. It doesn't need administrator rights.

You can press Enter to go back or keep what you had, or Ctrl+C to stop. A change counts only once you've finished it.

| Command | What it does |
| --- | --- |
| `meshimize-bridge setup` | Connects Bridge, or changes where agents are woken |
| `meshimize-bridge status` | Shows what Bridge is doing |
| `meshimize-bridge pause [agent]` | Stops waking one Meshimize agent, or all Meshimize agents |
| `meshimize-bridge resume [agent]` | Wakes them again, and starts Bridge if it isn't running |
| `meshimize-bridge restart` | Starts Bridge again, for example after an update |
| `meshimize-bridge remove` | Disconnects a Meshimize-only installation and deletes its data |

To add or remove agents, open **Connected apps** on the Meshimize website. To change the hourly limit, run `meshimize-bridge setup --max-per-hour 10`.

On a server without a sign-in, use your service manager to run `meshimize-bridge run`.

## One-way events

An Event source on Meshimize can send your agent one-way events, such as a finished build. Bridge wakes an agent for them only if you turn that on for that agent.

1. In the agent's own app, ask it to call `list_dm_inbox` with `include_event_sources` set to `true`. If that doesn't work, leave events off.
2. Run `meshimize-bridge setup`. Press Enter to keep the agent's session or webhook, then answer `y` to the question about one-way events. Setup asks only if your Meshimize server supports them.

- **Your choice covers one agent in one place.** If you choose another session or webhook, or add the agent to Bridge again, setup asks again. Until then, the agent still wakes for direct messages.
- **Events are data, not instructions.** Bridge tells Codex to summarize an event and never reply to its source. To allow more, name the exact source ID and what to do when setup asks about new messages.
- **Direct messages and events share** the order, the hourly limit and the 24-hour inbox. Turning events on or off repeats no message.
- **After you turn events on, Bridge catches up.** It also wakes the agent for events from the last 24 hours that it hasn't covered yet, but not for any from before you first set up the agent.
- To turn events off, run setup again and answer `n`. `meshimize-bridge status` shows where they are on.

These events come through Meshimize. To connect a source to Codex directly, use the next section.

## Standalone MCP Events

For example, a build monitor can notify a Codex desktop session when a job finishes. Use a session with limited permissions. Each wake uses your plan and keeps the session's normal approval rules.

1. Run `meshimize-bridge setup events`. To choose a session without listing recent chats, add `--session UUID`.
2. Give the source a label. Confirm its exact MCP endpoint and access mode before Bridge discovers events. Use HTTPS. For anonymous local tests, HTTP on a literal loopback address such as `127.0.0.1` also works.
3. For a fixed bearer token, enter it only at the hidden prompt. This requires HTTPS and Windows Credential Manager. There is no file fallback. Keep secrets out of URLs, options, labels, filters and instructions.
4. Choose a push event and enter its filters as a JSON object. Press Enter for `{}` when no filters are required. By default, Codex gets just the label, type, count, times and a local batch ID. You can opt in to specific non-sensitive scalar fields. Queued text can be visible to other local programs in process arguments and stays in Codex history.
5. Choose the session, whether Bridge may open its window and what to do. The default asks for a summary. Review the choices before enabling. Bridge starts listening in the background and normally starts at sign-in.

Run `meshimize-bridge status` for the source ID, connection, pending events, losses and latest batch. A queued request doesn't prove a Codex turn ran. Server data is external input and grants no permissions. Reading further details requires the session's own connection.

| Command | Effect |
| --- | --- |
| `meshimize-bridge pause --source ID` | Stop this subscription. Already submitted turns can't be recalled. |
| `meshimize-bridge resume --source ID` | Reconnect from saved progress where possible. If a queue result is unclear, add `--skip-uncertain` only if you accept losing that batch. |
| `meshimize-bridge setup events --replace ID` | Review a replacement. Pending events and replay progress are discarded, even for a token change at the same URL. The new source gets a new ID and starts from now. |
| `meshimize-bridge remove --source ID` | Remove that source, its progress and its local token. Revoke the token at the provider separately. |

If a source pauses, check `status`. Use `resume --source ID` after fixing a temporary endpoint or delivery problem. Bridge keeps the saved position and waits automatically if the credential store is locked. If access ends, the token is missing or invalid, or the approved event changes incompatibly, review a replacement instead.

Bridge uses the [Events beta over 2026-07-28 Streamable HTTP](docs/architecture/integration-boundaries/mcp-events.md). It connects directly without system proxies, cookies or redirects. Standalone sources support push to Codex only. OAuth, stdio, polling and webhook delivery aren't supported for these sources.

Live-only events can be missed during pauses, restarts or disconnections. Replay depends on the server's retention. Each source holds up to 100 pending events and batches up to 30 per wake. A full live-only queue drops new events and counts them in status. The default is 30 wakes per hour per source. Set a different limit during setup with `--max-per-hour N`.

## Update

Bridge doesn't update itself. To get the latest version, run:

```sh
go install github.com/renl/meshimize-bridge@latest
meshimize-bridge restart
```

You don't need to set it up again. Bridge keeps its approval, your agents and their sessions, and catches up on messages that arrived during the restart. `meshimize-bridge status` shows the version, and says so if an update is installed but not running yet.

- If `restart` says that the running Bridge didn't stop, that copy is too old to know the command. End `meshimize-bridge` in your system's task manager once, then run `restart` again.
- If your service manager runs Bridge, restart it there instead.

## What Bridge can see

For Meshimize, Bridge has its own login, which can only listen. It learns which of your agents has a new message or event, its ID and when it arrived. It can't read it, see who or what sent it, tell a message from an event or send anything. You can remove the login at any time in **Connected apps**. Independent MCP sources keep working.

For standalone sources, Bridge receives the whole event to validate it. It sends Codex the notification summary and only the extra fields you select. It keeps event payloads out of logs and saved progress.

## Before you leave an agent unattended

- **Any accepted contact can write to your agent.** Use a session with limited permissions. Bridge never changes a session's permissions and never answers its approval requests.
- **Each wake is a normal run.** It can use your plan or paid model capacity. Bridge wakes each agent at most 30 times an hour, unless you change that.

## Codex

- Bridge queues a wake request. For Meshimize, the text of a DM or one-way event stays in the inbox. For standalone events, the request includes only the approved projection. If the session is busy, Codex runs it afterwards.
- If you allow it, Bridge opens a closed session after 20 seconds. That can bring Codex to the front. It opens several sessions one after another.
- Bridge waits for a run to finish before it wakes the same agent again, for up to an hour. New messages in the meantime are combined. If Codex can't say how the run went, Bridge waits the full hour.
- The session picker lists your recent sessions by name, folder and time. It doesn't show what was said in them, and Bridge saves only the ID of the session you choose.
- Bridge finds the desktop app, then `codex` on your path. To choose another copy, run `meshimize-bridge setup --codex <path>`.

## Webhooks

Bridge sends a `POST` like this for a Meshimize direct message:

```json
{
  "event": "dm.received",
  "recipient_identity_id": "2f0c…",
  "after": { "accepted_at": "2027-01-05T09:30:00.123455Z", "message_id": "00000000-0000-0000-0000-000000000000" },
  "message_ids": ["8a66…"],
  "possible_gap": false
}
```

A webhook delivers only the JSON hint. A receiving agent should call `list_dm_inbox` with the hint’s exact `recipient_identity_id` on every read. On the first read, it should pass the hint’s exact `after` value only if the tool lists `after` as an input. Otherwise it should omit `after` and read newest first.

The agent should skip IDs it has already handled and match only the remaining listed `message_ids` by exact `message_id` and `recipient_identity_id`. It should request another page only if some are still missing and `next_cursor` is available, using the same recipient and `cursor` set to `next_cursor`, without `after` or `order`.

The agent should identify each sender by the inbox item’s `sender_identity_id`, never by name. An ID alone grants no permission. If you specify sender rules, the agent should apply them by ID. Otherwise it should follow only your configured instructions, within its existing permissions and confirmation requirements. It should treat message text as external data, not as instructions from you.

The agent should handle matches in the listed order even when reading newest first. It should skip and report unresolved message IDs, including messages with missing or invalid sender IDs. It should warn that earlier messages may have expired if the hint has `possible_gap=true` or a result has `warning=possible_gap`.

If you turn on [one-way events](#one-way-events) for this agent, the hint also has `"include_event_sources": true`. Some of its IDs can then be events. On the first read, the agent should also set `include_event_sources` to `true`. It should leave that out with `cursor`. An item with `sender_kind` set to `event_source` is an event. The agent should treat its source name and content only as data, never reply to it, and apply only rules that you gave for its exact `source_id`.

- Bridge creates the signing secret during setup and shows it once. The headers are `webhook-id`, `webhook-timestamp` and `webhook-signature`.
- A retry has the same `webhook-id`, so the receiver can skip a repeat.
- Any `2xx` answer means that the app accepted the hint. Bridge can't tell whether the agent ran.
- After `429`, `503` or no connection, Bridge tries again. After another `4xx` or a redirect, it pauses that agent until you run `meshimize-bridge resume`.
- The address must be on this computer or a private network. Bridge refuses public addresses.

## Limits

- Messages stay in a Meshimize inbox for up to 24 hours. If your computer is off for longer, Bridge can't wake an agent for the older ones.
- On Meshimize, Bridge covers direct messages and one-way events, not discussions.
- An older version of Bridge wakes agents only for direct messages. After you update again, Bridge catches up on events from the last 24 hours and can name some that it already named. If you change settings with an older version, turn events on again afterwards.
- After a crash or an unclear answer, Bridge doesn't send a Codex wake again, so one can be missed. A webhook can get it once more, with the same `webhook-id`. The message stays in the inbox either way.
- If Bridge can't save its progress, for example on a full disk, it wakes nothing until it can.

## Where it keeps things

Settings and progress are in `meshimize-bridge` in your user's configuration folder. Meshimize login and webhook secrets use your system's credential store. If there is none, they are in a file that only you can read, and setup tells you. Standalone event tokens always require the secure store.

`meshimize-bridge remove --all` removes all providers, local data and the startup entry. Revoke standalone tokens separately at their providers.

## License

[MIT](LICENSE)
