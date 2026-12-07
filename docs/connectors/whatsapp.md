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

## Storage (`~/.middlebird/data/connectors/whatsapp/`, dir 0700, files 0600)

| File | Contents |
|---|---|
| `session.db` | whatsmeow device keys and session (whatsmeow `sqlstore`). |
| `messages.db` | Middlebird's own message, chat and contact index, with SQLite FTS5 for search. whatsmeow does not keep messages, so Middlebird stores live messages, the history sync WhatsApp sends at link time (typically the last few months), and older messages it then asks the phone for in the background, 50 per chat at a time, while the phone is online. |

Both use `modernc.org/sqlite` (pure Go, no cgo). The Keychain is not practical for whatsmeow's session store, which is a SQL database. At-rest protection therefore relies on file permissions plus FileVault. `middlebird whatsapp unlink` logs the device out and deletes both files.

## Tools

WhatsApp has no tools of its own. Its chats are read, searched and answered through the shared `inbox_*` tools (scope `whatsapp:read` or `inbox:read` to read, `whatsapp:send` or `inbox:send` to answer with `inbox_reply`); `inbox_list_accounts` shows the connection state, linked number and history-sync progress. See [docs/reference.md](../reference.md).

## Health

`ok` = connected, `degraded` = reconnecting, `down` = never linked or logged out from the phone (the detail says to run `middlebird whatsapp link`).

## CLI

- `middlebird whatsapp link [--phone +12025550123]`
- `middlebird whatsapp unlink`
- `middlebird whatsapp status`

## Testing

- **Unit tests:** ingest, the store, reading through the inbox network and sending run against an index filled with synthetic chats. Nothing touches the network.
- **Live check:** sending is tested only to yourself ("Message yourself" chat).
