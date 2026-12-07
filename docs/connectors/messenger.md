# Messenger connector

Middlebird connects to a personal Messenger account using the unofficial messagix Go client. The dependency is pinned in [go.mod](../../go.mod). `TestBloksNumericCompare` covers the numeric login-step regression that motivated the pin.

## How it connects

- **Login** (`middlebird messenger login`, in the user's terminal): the Messenger Android login flow. Middlebird drives Messenger's login steps: email or phone, password (hidden), then whatever Facebook asks for (a 2FA code, choosing a verification method, approving the login in the Facebook app). Nothing is passed as a flag or through MCP.
- **Two transports, one index.** Unencrypted chats and groups use Lightspeed, the protocol messenger.com uses: an inbox snapshot when connecting, then sync tables pushed over a websocket. End-to-end encrypted chats run on the WhatsApp protocol through whatsmeow, with Middlebird registered as one of the account's devices.
- **Encrypted history.** Messenger keeps encrypted chats in an encrypted backup ("secure storage") protected by a 6-digit PIN. If the user enters it during `login`, Middlebird enrolls a history device and can page back through encrypted chats. Without it, encrypted chats contain messages from the moment Middlebird connected. Unencrypted history is fetched from Messenger on demand.
- **Initial sync:** the whole thread list, then the recent messages of the 50 most recently active chats. Older messages arrive through background backfill. Reading the oldest indexed page with `inbox_get_messages` requests priority for that conversation.
- **Behaviour that protects the account and the phone:** one long-lived session reused across restarts (no new login per start), marks chats read only when asked (`inbox_update_conversations`), never sends typing or presence.

## IDs

`messenger:<number>` for conversations and people. A one-to-one thread is keyed by the other person's Facebook ID, which is also the user part of the encrypted chat's address, so a direct conversation's ID equals that person's ID (the `sender_id` of their messages), whichever transport carries the chat. Groups use their thread ID. Message IDs are `<conversation>/<Messenger message ID>`.

## Storage and logout

Connector files live under `data/connectors/messenger/` in the Middlebird home.

| Item | Contents |
|---|---|
| Keychain `middlebird` / `messenger/session` | Session cookies, the Messenger Android session, the encrypted-chat device ID and, if enrolled, the history device keys. Falls back to `session.json` (0600) only if the Keychain rejects it as too large. |
| `e2ee.db` | whatsmeow's store for Middlebird's encrypted-chat device (keys and sessions). |
| `messenger.db` | Thread types, encrypted/unencrypted mapping, group members, per-chat history progress, message→chat index. |

Messages live in `data/index/index.db` when the shared index is active. Older installations can still have a connector-local `messages.db`. Stop the daemon before running `middlebird messenger logout`. Logout removes the local session and connector state and clears Messenger’s indexed messages by default. Pass `--keep-messages` to retain the indexed history. To end the Facebook login itself, use Facebook’s session settings.

## Tools

None of its own: Messenger is read through the shared `inbox_*` tools (scope `messenger:read` or `inbox:read`), with `inbox_list_accounts` for its state, and answered with `inbox_reply` (scope `messenger:send` or `inbox:send`): text, quoted replies and local files up to 25 MB, in unencrypted and encrypted chats. Only existing conversations can be targeted. `inbox_update_conversations` (scope `messenger:write` or `inbox:write`) marks chats read; Messenger has no way to mark them unread or archive them. There are no tools to react, delete or start chats.

## Risks and limits

- If Facebook requires an account checkpoint, Middlebird reports it in `inbox_list_accounts` and stops reconnecting. Complete Facebook’s verification before restarting the daemon.
- mautrix-meta is AGPL-3.0. See the [upstream license](https://github.com/mautrix/meta/blob/main/LICENSE).
- Since mautrix-meta v26.10, Messenger's server only serves encrypted history through the PIN-protected backup. Older, pre-encryption one-to-one history may be missing.
- Disappearing-message settings of a chat are not applied to messages Middlebird sends.
- The index tracks additions and removals of message reactions. Polls are represented by their question. Presence is omitted.
