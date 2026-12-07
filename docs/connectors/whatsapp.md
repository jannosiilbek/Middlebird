# WhatsApp connector

## How it connects

- Library: [whatsmeow](https://github.com/tulir/whatsmeow) (`go.mau.fi/whatsmeow`, pure Go). It implements the WhatsApp multi-device protocol, so Middlebird becomes a **linked device**, like WhatsApp Web or Desktop. The phone keeps working normally.
- It is **unofficial**. WhatsApp does not sanction third-party clients, and accounts using them can be restricted or banned.
- Pairing: `middlebird whatsapp link` shows a QR code in the terminal (WhatsApp → Settings → Linked devices → Link a device). It also offers `--phone +12025550123` to pair with an 8-character code instead.
- Only one live session per linked device, so the connection lives only in the `middlebird serve` daemon. `link` refuses to run while the daemon holds the session (lock file), and the daemon picks up the new session on start.
- Behaviour that protects the phone experience:
  - Never send "online" presence, so the phone keeps getting notifications.
  - Send read receipts only when a chat is marked read with `inbox_update_conversations`, so reading through Middlebird leaves messages unread on the phone.
  - Never send typing indicators.

## Storage and unlinking

The linked device’s keys and session live in `data/connectors/whatsapp/session.db` under the Middlebird home. The messaging index uses `data/index/index.db` when the shared index is active. Older installations can still have a connector-local `messages.db`. These SQLite files rely on local file permissions and disk encryption for protection at rest.

The index receives live messages and the history WhatsApp supplies at pairing. While the phone is available, the background reader can request older history in batches of 50 per chat.

Stop the daemon before running `middlebird whatsapp unlink`. It attempts to log the device out remotely, removes its local session and clears WhatsApp’s indexed messages. Use `--keep-messages` to retain the local history.

## Tools

WhatsApp has no tools of its own. Its chats are read, searched and answered through the shared `inbox_*` tools (scope `whatsapp:read` or `inbox:read` to read, `whatsapp:send` or `inbox:send` to answer with `inbox_reply`); `inbox_list_accounts` shows the connection state, linked number and history-sync progress. See [docs/reference.md](../reference.md).

## Health

`ok` = connected, `degraded` = reconnecting, `down` = never linked or logged out from the phone (the detail says to run `middlebird whatsapp link`).

Use `middlebird whatsapp status` to inspect the local session.
