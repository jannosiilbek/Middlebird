# Messenger connector

Status: **built (read and send)**. docs/architecture.md and docs/reference.md are authoritative for details.

## Why messagix

There is no official API for a personal Messenger inbox: the Messenger Platform serves Facebook Pages and Instagram professional accounts only, and only within 24 hours of the user's last message. Middlebird therefore uses `pkg/messagix` from [mautrix-meta](https://github.com/mautrix/meta), the Go protocol client behind Beeper's Messenger bridge, imported as a library (no Matrix homeserver). It is maintained monthly; Meta changes break it a few times a year, so the dependency needs regular bumps. It is pinned in `go.mod`, together with the `github.com/beeper/req/v3` replace that mautrix-meta itself uses. It is pinned to upstream commit 2e7f46f (2026-10-24, after v0.2610.0), which fixes `bk.action.mins.Ge`/`Le` rejecting float operands. Without that fix, entering an emailed or texted login code failed with `expected int64 in mins.ge, got float64` (guarded by `TestBloksNumericCompare`). Move back to a tagged release once one includes it.

## How it connects

- **Login** (`middlebird messenger login`, in the user's terminal): the Messenger Android flow, the only one that also registers push for encrypted chats. Middlebird drives Messenger's login steps: email or phone, password (hidden), then whatever Facebook asks for (a 2FA code, choosing a verification method, approving the login in the Facebook app). Nothing is passed as a flag or through MCP.
- **Two transports, one index.** Unencrypted chats and groups use Lightspeed, the protocol messenger.com uses: an inbox snapshot when connecting, then sync tables pushed over a websocket. End-to-end encrypted chats (the default for one-to-one chats since late 2023) run on the WhatsApp protocol through whatsmeow, with Middlebird registered as one of the account's devices.
- **Encrypted history.** Messenger keeps encrypted chats in an encrypted backup ("secure storage") protected by a 6-digit PIN. If the user enters it during `login`, Middlebird enrolls a history device and can page back through encrypted chats. Without it, encrypted chats contain messages from the moment Middlebird connected. Unencrypted history is fetched from Messenger on demand.
- **Initial sync:** the whole thread list, then the recent messages of the 50 most recently active chats. Everything else follows in the background, one batch a second, and an agent paging back with `inbox_get_messages` fetches it at once.
- **Behaviour that protects the account and the phone:** one long-lived session reused across restarts (no new login per start), marks chats read only when asked (`inbox_update_conversations`), never sends typing or presence.

## IDs

`messenger:<number>` for conversations and people. A one-to-one thread is keyed by the other person's Facebook ID, which is also the user part of the encrypted chat's address, so a direct conversation's ID equals that person's ID (the `sender_id` of their messages), whichever transport carries the chat. Groups use their thread ID. Message IDs are `<conversation>/<Messenger message ID>`.

## Storage (`~/.middlebird/data/connectors/messenger/`, dir 0700, files 0600)

| Item | Contents |
|---|---|
| Keychain `middlebird` / `messenger/session` | Session cookies, the Messenger Android session, the encrypted-chat device ID and, if enrolled, the history device keys. Falls back to `session.json` (0600) only if the Keychain rejects it as too large. |
| `e2ee.db` | whatsmeow's store for Middlebird's encrypted-chat device (keys and sessions). |
| `messenger.db` | Thread types, encrypted/unencrypted mapping, group members, per-chat history progress, message→chat index. |
| `messages.db` | The shared messaging index with full-text search. |

`middlebird messenger logout` deletes the session and these files (`--keep-messages` keeps `messages.db`). The Facebook login itself is ended under Facebook → Settings → Password and security → Where you're logged in.

## Tools

None of its own: Messenger is read through the shared `inbox_*` tools (scope `messenger:read` or `inbox:read`), with `inbox_list_accounts` for its state, and answered with `inbox_reply` (scope `messenger:send` or `inbox:send`): text, quoted replies and local files up to 25 MB, in unencrypted and encrypted chats. Only existing conversations can be targeted. `inbox_update_conversations` (scope `messenger:write` or `inbox:write`) marks chats read; Messenger has no way to mark them unread or archive them. There are no tools to react, delete or start chats.

## Risks and limits

- Unofficial and against Meta's terms. When a checkpoint happens Middlebird reports it in `inbox_list_accounts` and stops reconnecting until the user clears it and restarts `middlebird serve`. Keep 2FA on and approve "new login" alerts.
- mautrix-meta is AGPL-3.0. See the [upstream license](https://github.com/mautrix/meta/blob/main/LICENSE).
- Since mautrix-meta v26.10, Messenger's server only serves encrypted history through the PIN-protected backup. Older, pre-encryption one-to-one history may be missing.
- Disappearing-message settings of a chat are not applied to messages Middlebird sends.
- Reactions and presence are not indexed; polls are indexed by their question only.
