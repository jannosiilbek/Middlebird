# Middlebird architecture

## Goal and scope

Middlebird gives AI agents, and UIs, access to personal data sources. It is an API layer with two transports: every operation is an MCP tool and a REST route under `/v1`. Middlebird is connectors, transports, authentication, scopes, audit and documentation. Middlebird's own agents (attention and the assistant) run inside the daemon as clients of the same operations, each as its own caller (see [Agents and Attention](#agents-and-attention)). Send policy (when to send, rate limiting, approval flows) is out of scope; it belongs to the agents that send, or to a separate layer.

For the optional signed MCP webhook and its delivery guarantees, see [Inbox events](inbox-events.md).

## Process model

```
 Claude Code / Codex / any MCP client          UI / scripts (REST + OpenAPI)
        │  Streamable HTTP + Bearer token               │  HTTP + JSON + Bearer token
        │  (or stdio → `middlebird mcp` → HTTP)              │
        ▼                                               ▼
 ┌──────────────────────── middlebird serve (one process) ────────────────────────┐
 │  HTTP mux: /mcp  /mcp/{connector}  /v1/…  /v1/openapi.json  /healthz      │
 │  bearer auth (SDK RequireBearerToken + token store), Host check, CORS     │
 │  MCP servers (official Go SDK): one combined + one per connector          │
 │  REST handler: route → input object (path, query or JSON body)            │
 │  api.Invoker (both transports): scope check, input validation with        │
 │    defaults, handler, output validation, audit                            │
 │  connector registry + supervisor (Start/Stop/Health)                      │
 │     └── connectors/echo, later whatsapp, …                                │
 └───────────────────────────────────────────────────────────────────────────┘
        │ ~/.middlebird/data: tokens.json (hashes), audit.jsonl, connectors/<id>/
        │ macOS Keychain (service "middlebird"): connector credentials
```

All connectors live in the single daemon, because some data sources (WhatsApp, for example) allow only one live session. `middlebird mcp` therefore never starts connectors itself. It is a thin stdio↔HTTP proxy that mirrors the daemon's server info, instructions, tools and resources.

## Packages

| Package | Responsibility |
|---|---|
| `cmd/middlebird` | CLI (cobra): `serve`, `mcp`, `token`, `docs`, `version`. |
| `internal/config` | YAML config, `MIDDLEBIRD_HOME`, loopback-only listen check. Never holds secrets. |
| `internal/secrets` | `Store` interface; macOS Keychain backend (go-keyring) and in-memory backend. |
| `internal/auth` | Token store (`gat_` + 256-bit random, SHA-256 hashed at rest, reloaded on change), scope matching, SDK `TokenVerifier`. |
| `internal/audit` | Append-only JSONL audit log of API calls (with their transport) and argument redaction. |
| `internal/api` | The operation model shared by both transports: `Spec` (name, route, effect, scope, schemas), `New` with typed handlers, schema refinements, `Caller`, error kinds (`Invalid`, `NotFound`, …) and the `Invoker`. |
| `internal/connector` | `Connector` interface, `Manifest`, `Resource` with scopes, shared input helpers, registry and lifecycle supervisor. |
| `internal/gateway` | Builds the MCP tools and the REST routes from the registry's operations, the MCP policy middleware, HTTP handler, OpenAPI document, stdio proxy, `Describe` (metadata as seen over the protocol). |
| `internal/docs` | Renders `docs/reference.md` from `Describe` and `docs/openapi.json` from the operations. |
| `internal/messaging` | Shared chat domain for all messaging connectors: model (conversation, participant, message, media), SQLite store (pure Go, FTS5, keyset paging, change feed), the people linker behind contacts, and the `Network` each messaging connector registers for the inbox tools. |
| `internal/email` | Email domain: model, email's part of the messaging index (`Store`: every write updates the conversation rows and the `email_*` rows together), and the read and write operations an email connector exposes. |
| `internal/contacts` | Contacts domain: the address-book `Source` interface, its registry and lifecycle over the shared messaging index. |
| `internal/addressbook` | Read-only reader of the macOS address book files, shared by `applecontacts` and iMessage names. |
| `connectors/*` | Connector implementations; `connectors.Builtin()` lists them. |

## Connector contract

```go
type Connector interface {
    Manifest() Manifest                   // id, title, version, description, capabilities
    Start(ctx context.Context, env Env) error   // env: private data dir, secrets, logger
    Stop(ctx context.Context) error
    Health(ctx context.Context) Health
    Operations() []api.Operation          // api.New(api.Spec{…}, typedHandler); MCP tools and REST routes
    Resources() []Resource                // MCP only
}
```

An operation is declared once, with typed Go input/output structs, and is served over both transports:

```go
api.New(api.Spec{
    Name: "todo_get_task", Route: "GET /v1/todo/tasks/{task_id}", Title: "Get task",
    Description: "…", Effect: api.Read(false), Scope: "todo:read",
    Input: api.Schema[GetTaskInput](api.Required("task_id")),
}, func(ctx context.Context, in GetTaskInput) (TaskOutput, string, error) { … })
```

`api.New` infers JSON Schema 2020-12 from the structs. The `api.Invoker` checks the caller's scopes, validates the input (applying defaults), calls the handler, validates the output and writes the audit entry, the same way for every transport. Over MCP the output is `structuredContent` and the handler's text (or the JSON when it returns none) the text block; over REST it is the response body. Handlers classify their errors (`api.Invalid`, `api.NotFound`, `api.Conflict`, `api.Precondition`, `api.Unavailable`, `api.PermissionDenied`); MCP clients read the message, REST clients also get the kind and its status code (400, 404, 409, 412, 503, 403; unclassified errors are 500). A connector that fails to start is reported as `down` and does not stop the others. Unauthenticated `GET /healthz` answers 200 while the process serves (a liveness check) with `status` (`ok`, or `degraded` when any connector is not ok) and each connector's state (`ok`, `degraded`, `down`); the reasons, which can name accounts, are only in the authenticated status tools. `middlebird service status` includes it. Source connectors derive their health from their accounts with one rule (`sources.HealthOf`): ok when every account is ok, degraded while one is starting or failing but another works (or all are starting), down when none works.

## API conventions (enforced by `internal/gateway/metadata_test.go`)

- Server: `name`, `title`, `version`, and `instructions` that explain the server to the model.
- Tool names are `snake_case`, unique across the gateway, and are either the connector ID or start with `<connector>_`.
- Every tool has a `title` and a description of at least 80 characters covering what it does, when to use it and how it fails.
- Every tool has typed `inputSchema` and `outputSchema`, and every property has a description.
- Annotations are set honestly, with `destructiveHint` and `openWorldHint` always explicit (their spec defaults are `true`).
- Each tool and resource declares a scope `<connector>:<access>` (for example `echo:read`, later `whatsapp:send`).
- Resources use `middlebird://<connector>/...` URIs and have a name, title, description and `mimeType`.
- Tool failures are returned as tool errors (`isError: true`) with an actionable message, not as protocol errors.
- Every operation has a route `METHOD /v1/<connector>/…`: `GET` exactly for read-only operations, `DELETE` only for destructive ones, `POST` or `PATCH` otherwise. Path wildcards name scalar input fields; `GET` and `DELETE` inputs are flat, so they fit a query string.
- REST errors are `{"error": {"code": "<kind>", "message": "…"}}` with the kind's status; the message is the one MCP clients read. `internal/gateway/rest_test.go` calls every operation over both transports and requires the same answer.

## Security

- Binds to loopback by default. The SDK's localhost and DNS-rebinding protection stays enabled.
- Every MCP and REST request needs a bearer token; unauthenticated requests get `401` with `WWW-Authenticate: Bearer`.
- MCP and REST validate the Host header on loopback listeners. REST uses the configured CORS origin allowlist.
- Scopes are checked per operation and resource. Tools a token cannot use are hidden from `tools/list`, and routes from its `/v1/openapi.json`.
- Token files and the audit log are `0600`, in a `0700` data directory. Plaintext tokens are never stored.
- The audit log redacts values under credential-like keys (`password`, `token`, `api_key`, `session`, …).

## API clients

Middlebird accepts bearer tokens on MCP and REST. Client pairing (`POST /v1/pair`) and short-lived file grants (`POST /v1/file-grant`) are available through the REST service. A file grant authenticates only a file download and expires or becomes invalid when the issuing token is revoked.

## Transport notes

The HTTP transport runs **stateless** (no `Mcp-Session-Id`). Middlebird sends no server-to-client requests, and this matches the sessionless MCP 2026-07-28 revision, so clients can negotiate any protocol version from 2024-11-05 to 2026-07-28. If a future connector needs server push (for example resource subscriptions for new messages), this is the place to revisit.

## Sending

Sending is shared too: `inbox_reply` (scope `inbox:send` or `<network>:send`) calls the network's `Reply`, and for chats `messaging.WriteConfig` does the common part once for all networks. It validates everything before the network is touched: the conversation exists (or is the user's own self-chat), the reply target is in the same conversation and not deleted, and the attachment path is absolute, a regular non-empty file within the size limit, outside Middlebird's data dir (symlinks resolved), with its MIME type mapped to a kind. It handles `idempotency_key` (recorded in the store; a retry returns the original with `duplicate: true`), writes the sent message into the index, and resets unread. Connectors only implement `Send(ctx, SendRequest) (Message, error)`:

- WhatsApp: `SendMessage` with `ExtendedTextMessage` + `ContextInfo` for quoted replies, and `Upload` + Image/Video/Audio/Document messages for files. An idempotency key derives a deterministic message ID.
- Telegram: `messages.sendMessage` / `messages.sendMedia` with uploaded photo or document and `InputReplyToMessage`. An idempotency key derives `random_id`, so Telegram rejects duplicates itself. Sends are bounded to 60 s including flood waits, and FLOOD_WAIT, forbidden chats, blocks and PEER_FLOOD become clear tool errors. The send's updates are fed to the updates engine so its sequence stays consistent.
- iMessage: AppleScript (`osascript -` with the script on stdin and every value in `argv`) sends to `chat id "<guid>"` of the most recently used chat for that conversation; on error -1728 for a one-to-one chat it falls back to `participant "<address>"` of the iMessage or SMS account. AppleScript returns no message ID and can report success for messages Messages.app drops, so the send is confirmed by polling `chat.db` for a new outgoing row with the same text (or an attachment): no row within 15 s or a non-zero `error` column fails the send; a row still pending after 10 more seconds counts as sent (it is in the outbox). Files are copied into `~/Library/Messages/Attachments/middlebird/` first. Threaded replies are refused.
- Messenger: unencrypted threads get a Lightspeed `SendMessageTask` (files are uploaded first with a Mercury upload; replies carry reply metadata); the sent message's ID comes from the response's optimistic-message replacement. Encrypted chats get a `ConsumerApplication` sent with whatsmeow's `SendFBMessage` (files uploaded with whatsmeow's `Upload`, with the thumbnail size Messenger's apps require; replies as a quoted message). Middlebird sends no read-mark task with it, unlike the Messenger web client. Bounded to 90 s.

Annotations: `readOnlyHint: false`, `destructiveHint: false`, `idempotentHint: false`, `openWorldHint: true`.

Marking read and archiving work the same way: `inbox_update_conversations` (scope `inbox:write` or `<network>:write`) calls the network's `Update` for each ID. For chats `messaging.WriteConfig` checks the conversation, hands the connector's optional `MarkRead` and `Archive` hooks the newest indexed message, and mirrors the change into the index (unread 0, or at least 1 when marked unread; archived), so the inbox shows it before the network echoes it back. A network without a hook fails that ID with a precondition error. Email threads go through the same label change as `email_update_messages` (`UNREAD`, `INBOX`).

Files are returned the same way everywhere: an operation whose output is `api.File` (name, MIME type, bytes, at most 50 MB) is served over HTTP as the file itself (its Content-Type, inline, `nosniff`, a sandbox CSP and a private one-hour cache), over MCP as image, audio or embedded-resource content with the file's metadata as structured content, and in OpenAPI as a binary 200. `inbox_get_attachment` calls the network's `Attachment`; for chats `NetworkConfig` checks the message has undeleted media, loads the download reference the connector stored at ingest (`media_refs`, removed with the message), and calls the connector's optional `Download` hook: WhatsApp keeps the media sub-message (keys, direct path, without thumbnail) and downloads and decrypts it with whatsmeow, Telegram fetches the message again for a fresh file reference and downloads its largest photo size or document, and iMessage reads the attachment's file, only from `~/Library/Messages/Attachments`. Email takes the attachment by index from the raw source. `contacts_get_photo` asks each contacts source for a card's photo (`contacts.Source.Photo`): Apple Contacts reads the card's thumbnail or image from its address-book file (inline, or the external-data file Core Data points to), Google Contacts fetches the photo URL its last sync saw (not Google's default letter image).

- WhatsApp: `MarkRead` receipt for the newest message when someone else wrote it, then the `BuildMarkChatAsRead` / `BuildArchive` app-state patch, so the phone and other linked devices follow.
- Telegram: `messages.readHistory` (`channels.readHistory` for channels) up to the newest message plus `messages.markDialogUnread`; archiving moves the peer to folder 1 with `folders.editPeerFolders`.
- LinkedIn: `MarkConversationRead` / `MarkConversationUnread`. No archive.
- Messenger: a Lightspeed `ThreadMarkReadTask`, or a whatsmeow read receipt in encrypted chats. Read only.
- iMessage: neither (`chat.db` is read-only and Messages.app has no scripting for it).

Annotations: `readOnlyHint: false`, `destructiveHint: true` (as every update tool), `idempotentHint: true`, `openWorldHint: true`.

## Messaging connectors

Chat networks share `internal/messaging`. A connector only ingests its network's events into its view of the shared `messaging.Store` and registers a `messaging.Network` (accounts, reading a conversation, replying) in `messaging.Networks`; Gmail registers one from `internal/email`. Gmail is a source like the chat networks, and its mail lives in the same index: `email.Store` writes an email once, as a message of its thread's conversation (type `email`, text = subject and the whole plain-text body, sender handle `gmail:<address>`, the user's own addresses and send-as aliases are the user) plus its `email_*` rows (headers, labels, attachment metadata, thread summaries, identities, sync state; schema step 9), in one transaction, and the thread's conversation, unread and archived state, participants and handles are brought up to date in the same write. `inbox_*` and `email_*` read the same rows; a thread found with Gmail's own search outside the sync window is indexed through the same write when it is first read. Middlebird before this kept `connectors/gmail/mail.db`, which `email.Open` moves in once (resumable, then renamed `mail.db.migrated`). What only email has what only email has (new mail, drafts, labels, organizing, the provider's own search) is served by the `email` connector as `email_*` tools, built by `email.ConnectorOperations` from the configuration the provider connector exposes, with `email:<access>` scopes and the provider's own (`gmail:<access>`) as alternatives. Like the todo and calendar sources, messaging connectors have no tools of their own: the `inbox` connector serves one set of `inbox_*` tools and the resource template `middlebird://inbox/conversations/{+id}` across every network, with identical schemas. IDs are namespaced (`whatsapp:<jid>`, `whatsapp:<jid>/<message id>`).

Older history: a network that can fetch older messages sets `NetworkConfig.Backfill` (Telegram, LinkedIn, Messenger, WhatsApp). `NetworkConfig.StartHistory`, called from each connector's `Start` and stopped by `messaging.Release`, waits until the account is connected and its initial sync is done, then walks every conversation, most recently active first, calling `Backfill` until it reports the history complete, at the network's pace (see Outbound pacing); a pass runs again every hour for new conversations. `Backfill` keeps its own progress, so passes over complete conversations make no network calls. A conversation that fails is retried on the next pass; three failures in a row or a lost connection pause the runner with backoff (5 minutes up to 6 hours). The runner is the only caller of `Backfill`: reading never waits on a network. A page that reaches a conversation's oldest indexed message asks for it (`NetworkConfig.Want`, never blocking), and the runner fetches that conversation next, between its own batches or between passes; the older messages reach the reader through the index and its change events.

The store keeps one row per message with a `change_seq` that increases on every insert, edit or delete. `inbox_get_updates` is a cursor over that sequence, so polling agents also see edits and deletions. Deleting for everyone erases the stored text. Reactions belong to their message (one per person, in the `reactions` column): networks that report them one at a time call `Batch.React`, those that report a message's reactions as a whole call `Batch.SetReactions`; a change bumps the message's `change_seq` but never its conversation's activity, unread count or reply state, since a reaction is not a reply. Names have a confidence rank (address book > group/chat name > push name > number), so a better name is never overwritten by a worse one.

### WhatsApp

- whatsmeow multi-device client, device name "Middlebird". `session.db` (whatsmeow sqlstore) and `messages.db` live in `data/connectors/whatsapp/` (0600). A `flock` makes sure only one process holds the session.
- Ingest: history sync, live messages, edits and revokes, reactions (live, and with history messages), push names, address-book contacts, groups and members, and read state from the phone. LID addresses are mapped to phone-number JIDs when known. Status updates, broadcast lists and channels are skipped.
- Older history: `Backfill` sends the phone an on-demand history request (`BuildHistorySyncRequest` via `SendPeerMessage`) for the 50 messages before a chat's oldest indexed one and waits up to 90 s for the `ON_DEMAND` history-sync chunk, which is indexed like any other but leaves the chat's unread and archived state alone. One request runs at a time, so the next `ON_DEMAND` chunk is its answer. A chat is complete (meta key `whatsapp.history_complete:<id>`) when an answer brings nothing older, or when it has no message to ask before.
- Messages are acknowledged only after they are stored (`SynchronousAck`).
- Never sends presence or typing; messages only via `inbox_reply` (`whatsapp:send` or `inbox:send`). Read receipts and the read, unread and archive app-state patches go out only through `inbox_update_conversations` (`whatsapp:write` or `inbox:write`).
- whatsmeow logs are limited to warnings and errors, because its info and debug output can include message metadata.

### Telegram

- MTProto user client via gotd/td (pure Go). TDLib would need cgo, and the Bot API cannot read personal chats.
- Secrets: `api_id`/`api_hash` and the session (auth key) are in the Keychain under service "middlebird". The session falls back to a 0600 file only if the Keychain rejects the item as too large.
- `telegram.db` holds the updates engine's pts/qts/seq and per-channel pts (so gaps are recovered with getDifference after downtime), user and channel access hashes, per-chat backfill progress, and an ID index for private-chat deletes. `messages.db` is the shared messaging store.
- Initial sync: every dialog (unread counts, archive state, names), then the latest 100 messages of each chat, resumable. Older history: `NetworkConfig.Backfill` fetches 100-message batches in the background.
- Middleware: floodwait.SimpleWaiter (waits out FLOOD_WAIT and similar, up to 5 minutes, 5 retries) plus a 4 req/s token bucket.
- Types: private chats are `direct`, basic groups and supergroups `group`, broadcast channels `channel`. Contacts' names come from the user's address book (`RankContact`).
- Reactions come with each message and in `updateMessageReactions`, as a whole; Telegram names who reacted in private chats and small groups, and in a private chat without names the user's own choice tells the two apart.
- When not set up or not logged in (or Telegram ends the session), the connector releases its session lock and polls the secret store every 15 s (`messaging.AwaitLogin`, taking the lock only briefly per poll), so `middlebird telegram login` can run while `middlebird serve` keeps serving, and the new login connects without a restart.

### LinkedIn

- linkedingo (`go.mau.fi/mautrix-linkedin/pkg/linkedingo`, AGPL-3.0) talks to LinkedIn's private Voyager/GraphQL endpoints and the `/realtime/connect` event stream with the user's browser cookies. It is wrapped in a small `api` interface (`safeAPI` turns the library's panics on unexpected responses into errors) so tests run against a fake.
- Login takes a request copied "as cURL" from the user's browser (clipboard, or `--stdin`): the Cookie header, `x-li-track` and `x-li-page-instance`, and the browser's `user-agent` and `sec-ch-ua*` headers. Middlebird sends those identity headers on every request (`Client.SetBrowserHeaders`, upstream since 2026-10, hence the pinned commit rather than v26.09), so LinkedIn sees the cookies used by the browser they were issued to. The session is validated with `/voyager/api/me` and stored in the Keychain, falling back to a 0600 `session.json` when the Keychain rejects it as too large (LinkedIn sets many cookies). Cookies LinkedIn refreshes are written back, unless a newer login replaced the session.
- The connector never stops for a missing or rejected session: it polls the secret store every 15 s and connects as soon as `middlebird linkedin login` stores a new one, so login never needs the lock or a daemon restart.
- IDs: `linkedin:<thread key>` for conversations and `linkedin:<thread key>/<message key>` for messages, the keys being the last element of LinkedIn's URN tuples with `/` replaced by `_`. People are `linkedin:<profile id>`. `linkedin.db` maps IDs back to full URNs (needed to send and reply), and holds per-conversation paging cursors and the conversations sync token.
- Initial sync: the sync-token query first (so later catch-ups start from it), then every inbox conversation newest first, then 20 recent messages per conversation, resumable. Every read goes through `safeAPI`, which also paces it (see Outbound pacing). Older history: `NetworkConfig.Backfill` pages back with LinkedIn's `prevCursor`. On every realtime (re)connect and on badge-only events, the sync token returns changed conversations, and their newest messages are refetched.
- Realtime: new, edited (`EDITED`) and recalled (`RECALLED`) messages, reactions (who added or took back which emoji) and conversation updates are indexed; system notices, typing and seen receipts are ignored. Fetched one-to-one messages set their reactions from LinkedIn's counts (the user's flagged, the rest the other person's); in groups counts do not say who reacted, so only realtime events set them. Unread counts are derived from LinkedIn's read flag and last-read time. Spam and conversations the user has left are skipped.
- Types: group conversations are `group`, everything else (including InMail and company messages) `direct`. Names are the members' self-chosen LinkedIn names (`RankPushName`) or the group title.
- Sending: images are uploaded as photo attachments, other files as file attachments; replies carry LinkedIn's quoted-message block. The idempotency key derives the message's client token.

### iMessage

- Reads `~/Library/Messages/chat.db` with `mode=ro` (pure-Go SQLite, no cgo); needs Full Disk Access for whatever starts `middlebird serve`. Without it the connector reports `down` and retries every 30 s. The schema is checked at start (required columns; optional ones such as `date_edited` fall back to constants).
- Text comes from `message.text`, else from `attributedBody` (an NSArchiver typedstream; Middlebird extracts the first NSString). Tapbacks (`associated_message_type` 2000–2006, taken back 3000–3006) become reactions on the message in `associated_message_guid` (tapbacks read before Middlebird kept them are indexed once); sticker tapbacks and group events (`item_type` ≠ 0) are skipped; `thread_originator_guid` becomes `reply_to_id`; `date_edited` / `date_retracted` mark edits and unsends.
- IDs use `chat.chat_identifier`, which is stable across services and the macOS 26 `any;` GUID change, so a person's iMessage and SMS chats merge into `imessage:<address>`. Groups are `imessage:chat<digits>`. The user's own messages have sender `imessage:me`.
- Watching: a 1 s stat of `chat.db` and `chat.db-wal` triggers a pass, plus a full pass every 30 s. A pass indexes rows above the persisted ROWID watermark (re-reading the last 20), rows edited or unsent since a persisted mark, and unread counts (`is_read = 0`, incoming). Chats, members and address-book names (read from `AddressBook-v22.abcddb` files, matched by full digits or a unique 8-digit suffix) refresh every 5 minutes or when a new chat appears.
- `messages.db` in `data/connectors/imessage/` is the shared messaging store; a `flock` guards it.

### Messenger

- `pkg/messagix` from mautrix-meta (pinned; needs the `github.com/beeper/req/v3` replace that mautrix-meta itself uses). Login is the Messenger Android flow (bloks login steps driven from the terminal), which yields web session cookies plus a native session; both, the encrypted-chat device ID and the optional history device are one JSON item in the Keychain (`messenger/session`, 0600 file fallback if too large).
- Two transports merged into one index. Lightspeed: `LoadMessagesPage` gives the inbox snapshot, the socket pushes sync tables (contacts, threads, members, messages, edits, unsends). Encrypted chats: whatsmeow with Middlebird's device in `e2ee.db`, registered once with `RegisterE2EE`; `events.FBMessage` carries messages, edits, revokes and reactions; on Lightspeed reactions come as `LSUpsertReaction` / `LSDeleteReaction`.
- IDs: `messenger:<number>`. A one-to-one thread's key is the other person's Facebook ID and an encrypted chat's JID user part is the same number, so a direct conversation ID equals the person ID and one chat stays one conversation whichever transport carries it. Threads moved to encryption under a new key are mapped (`hybrid_threads`).
- `messenger.db` holds each conversation's thread type and whether it is encrypted, group members (merged from incremental updates), per-chat backfill progress, and a message→conversation index for edits, which arrive without a thread key.
- Initial sync: the whole thread list (`FetchMoreThreads`, at most 100 pages), then the latest messages of the 50 most recently active chats. Older history via `NetworkConfig.Backfill`: `FetchMessagesTask` for unencrypted threads (the page usually arrives as a separate sync table, which the fetch waits for), and the encrypted backup (`securehistory`) for encrypted chats when the user enrolled a history device with their PIN.
- Errors: an invalid session or an unauthorized socket waits for a new login with "run `middlebird messenger login`" (`messaging.AwaitLogin`, as at Start without a session, so a login connects within 15 s without a restart); a Facebook checkpoint stops it with instructions; an encrypted-chat device rejected by Messenger is forgotten and re-registered on the next connection; everything else reconnects with backoff.
- Marks chats read only through `inbox_update_conversations` (Messenger cannot mark them unread or archive them) and never sends typing or presence. messagix and whatsmeow logs are limited to warnings and errors.

## Outbound pacing

Middlebird talks to the user's own accounts, and a provider that sees one account make requests too fast or too regularly may throttle it, ask for a security check, or lock it. So every connector declares one `connector.Pace` for its provider, as it declares its `messaging.NetworkRules`, and every request it makes in the background (initial syncs, history backfill, polls, catch-ups) goes through a `connector.Pacer` made from it: one per chat network (`NetworkConfig.Pace`, made by `StartHistory`, read with `NetworkConfig.Pacer()`), one per Google account (`google.Pool.Pace`, handed to `Connect`; `google.Call` is the only way the Google connectors call an API). A Pacer spaces requests at least `Every` apart (`Burst` may go back to back), stretches each gap at random by up to `Jitter`, and, when the provider signals a rate limit or a bot check (`Pace.Limited`), pauses every request of that account: as long as the provider asked (Retry-After, Gmail's "Retry after", Telegram's FLOOD_WAIT), otherwise `Cooldown`, doubling up to `MaxCooldown` while the signals repeat. A pause of up to a minute is sat out; a longer one comes back as `*connector.Limited` at once, so a request the user waits on fails fast with when to try again, and background loops sleep it out (`connector.SleepOut`) instead of counting failures or retrying. Sends are not spaced out, but their errors are observed, so a rate limit hit by a send pauses the background too. Account status lines show a running pause.

| Provider | Pace | Pause on |
| --- | --- | --- |
| Messenger | 1 per 4–8 s | 429; a checkpoint or challenge mid-sync pauses 12 h |
| LinkedIn | 1 per 3–6 s | 429, 999 (bot check); 30 min doubling to 12 h |
| WhatsApp (history requests to the phone) | 1 per 10–15 s | rate-overlimit (429) |
| Telegram | 1 history page per 1–1.5 s, plus gotd's 4/s limit and flood-wait middleware | FLOOD_WAIT over 5 minutes, PEER_FLOOD |
| Gmail | 50 quota units/s per account, burst 120 | 429 or 403 rate-limit reasons, with Retry-After |
| Google Contacts, Calendar, Tasks | 1, 5, 5 calls/s | as Gmail |

This protects the accounts; Middlebird's own API has no rate limits.

## Task sources and the todo connector

`internal/todo` is the task counterpart of `messaging` and `email`: one model (account, list, task with notes, URL, due date with optional time, priority, completion, parent and position), one SQLite index `index/todo.db` with FTS5 over title and notes and a `change_seq` feed, and the `todo.Source` interface: `Status`, `Capabilities`, `Create`, `Update` (which also completes, reopens and moves) and `Delete`, each returning the task as the source now has it. Every source opens the index (immediate transactions, so several connectors write without upgrade deadlocks), syncs into it with `ReplaceTasks` (full snapshot) or `SyncTasks` (incremental), and registers itself with `todo.Register`. The `todo` connector owns the tools and calls the registered source, then stores the result, so a new task app only implements sync and the source interface. `Capabilities` lets the tools refuse fields a source would drop (due times, priority, URL, subtasks) before anything changes.

Source connectors have no tools, so the gateway gives them no `/mcp/{id}` endpoint; they still appear in the server instructions and health.

- Reminders: EventKit through a small Objective-C bridge (cgo, JSON in and out). The binary embeds an Info.plist (`packaging/macos/Info.plist`, linked into `__TEXT,__info_plist`) with `NSRemindersFullAccessUsageDescription`, so the LaunchAgent can ask for access; the stable signature keeps the grant across rebuilds. `EKEventStoreChangedNotification` triggers a full re-read after 2 s of quiet, plus one every 5 minutes. Each `EKSource` is an account; its alias comes from its title (`local` for On My Mac). An account that disappears from the Mac leaves the index (its tasks are reported deleted), as in Apple Calendar; a logged-out Google account instead stays listed as `not_logged_in`, because logging in again brings it back.
- Google Tasks: `internal/google` holds what Gmail and Tasks share: the OAuth client, one login per account with both scopes (granted scopes are recorded), Keychain items, and rate-limited retrying calls. `tasks.list` with `updatedMin` (and `showDeleted`) every minute, a full read every 30 minutes, `tasks.move` for list and parent changes. A login without the Tasks scope is reported as `auth_error` with the login command.

## Calendar sources and the calendar connector

`internal/calendar` mirrors `internal/todo` for events: one model (account, calendar, event with description, location, link, meeting link, timed or all-day span, free/busy, attendees with answers, series ID and repeat rule), one SQLite index `index/calendar.db` with FTS5 over title, description, location and attendee names and addresses, an `event_emails` table for the contact filter, a `change_seq` feed, and the `calendar.Source` interface: `Status`, `Capabilities` (invite, respond, URL), `Create`, `Update(event, changes, span)` and `Delete(event, span)`. Sources index a window of two years back and ahead with recurring events expanded into occurrences, using `ReplaceEvents` (full snapshot of one calendar's window) or `SyncEvents` (incremental). The `calendar` connector owns the tools; it opens the shared messaging index to name attendees (`messaging.PeopleByEmail`) and to resolve `contact` to addresses (`messaging.EmailsOf`). Free time is computed from the index (`Store.Busy`, `FreeSlots`).

What the domains share lives below them: `internal/sources` (accounts, account states, namespaced IDs, the generic source registry, and `sources.Domain`, the access checks, account resolution and get_updates preamble of the todo and calendar tools), `internal/sqlindex` (used by every index: messaging, email, todo, calendar and the connectors' state files; opening a file several connectors write, write transactions, row helpers, millisecond times, change sequence and change feed, cursors, FTS5 queries, kv tables), `internal/ekit` (EventKit access, change following, account aliases, the `Runner` lifecycle and a shared Objective-C bridge header for Reminders and Calendar) and `google.Pool` (one sync loop per logged-in Google account with scope checks, backoff and status, used by Gmail, Tasks and Calendar; Gmail runs its long-lived history session in the pool's `Run` mode). The chat connectors share `messaging.OpenConnector` (data dir, lock, index and registering the network), `messaging.NetworkConfig` (reading and backfill), `messaging.WriteConfig` (sending), `messaging.Summarize`/`ConnState` for their account status and `internal/wakit` (whatsmeow store and logs); Telegram, Messenger and LinkedIn keep their session in a `secrets.SessionBlob` (Keychain with a 0600 file fallback) and reconnect with `connector.Backoff`; their state files are `sqlindex.StateDB`s. Keychain reads are cached process-wide (`secrets.NewKeychainAt`); every Middlebird write rewrites `secrets.gen` in the data dir, so a CLI login is seen by a running `serve` on its next read. The messaging, todo and calendar indexes are opened through `sqlindex.OpenShared`: one writer connection, a read pool and one write mutex per file per process. Connectors start concurrently.

- Apple Calendar: its own EventKit bridge on the shared `ekit` header (the Reminders bridge is separate; both hold access at once). Native event IDs are EventKit's event identifier, plus the original start for occurrences, base64url-encoded. Series changes are saved on the first occurrence with `EKSpanFutureEvents`; new times become a start and end shift. EKSources that are copies of a Google login are skipped (titled with its address, or titled like a Google account with a calendar title in common with the login's gcal calendars) and removed from the index; when Calendar's default calendar is in one, `DefaultCalendarID` points the tools at the matching gcal calendar. EventKit does not notify about Middlebird's own changes, so every write asks for a re-read. The Info.plist carries `NSCalendarsFullAccessUsageDescription`.
- Google Calendar: `events.list` with `singleEvents`, the window as `timeMin`/`timeMax`, and `updatedMin` plus `showDeleted` every minute; a full read every hour. Series rules come from fetching each series once. Writes use `sendUpdates=all` when the event has guests. Google names occurrences by their start, so a series move renames them; the tool returns the occurrence's new ID.

## Contacts sources and the contacts connector

Contacts live in the shared messaging index, not in a database of their own, because a contact is the person behind messaging handles. `internal/messaging/link.go` (`Store.KeepLinked` in the background, so lookups only read links; it is incremental: a writer that changes a handle's link inputs (a new handle, name, identifier or card, or a manual link) queues the handle in `link_queue` in the same transaction, and every 5 s the linker closes the queued handles under shared phones and emails, the same full name (`people.full_name`), the same person and the user's own handles, and runs the rules on that neighbourhood alone; `RelinkPeople`, the full run, is a repair (`middlebird contacts relink`) and runs by itself when the rules change (`meta people:rules`) or a neighbourhood passes 5000 handles; the linker also keeps the user's handles in `me_handles`, which reply state reads) groups handles into persons (`p_…`) with union-find over phone and email identifiers and the user's own handles. An address-book card is a handle too (`people.card = 1`, ID `<source>:<account>/<card>`, its phones and emails in `identifiers`, written by `Batch.SetContactCards` one account at a time), so cards join chat and email handles (and duplicate cards each other, whatever their names) through ordinary edges, and a card that matches nothing is a contact of its own. A card's full name also joins a group with no phone, email or card (Messenger, LinkedIn) when exactly two groups carry the name, both read replies (`messaging.ReadsReplies`, one rule per network registered by its connector), and the union stays one handle per network; such `name` links are kept on later runs unless the user splits them. The user's `confirmed` and `rejected` links are never touched. Person IDs survive by voting on the previous run's IDs, and a retired ID resolves through `person_aliases`. A person is a `contact` (`persons.tier`, set by the linker) when one of its handles has an address-book card, a one-to-one chat or an email thread the user wrote in, or the user confirmed a link; everyone else (people only seen in groups, mail never answered) is an `acquaintance`, linked and findable but left out of `contacts_list_contacts` listings unless `tier` asks for them. `ListPeople` lists and finds persons (by name, phone, email, username, handle or ID) with message counts and last contact. A person's organisation is the one the user set with `contacts_update_contact` (`person_details`, keyed by person ID and read through retired IDs too, so it survives merges), else the first linked card's (`people.organization`, which is not a linking input). It shows on contacts and on the inbox's `contact` refs. Unread, archived and organisation changes count in `meta.state_seq`, which `Store.ChangeSeq` adds to the message sequence so clients following change events see them.

`internal/contacts` holds the domain (`contacts.Source`, `Registry`, `Lifecycle`, `sources.Domain` for scopes, accounts and health; contact IDs span accounts, so only card IDs are `<account>/<native>`). The sources are tool-less: `applecontacts` reads the macOS address book files (`internal/addressbook`: `AddressBook-v22.abcddb` for On My Mac and `Sources/<UUID>/…` per synced account, read-only, card IDs from `ZUNIQUEID`) every 5 minutes, and `gcontacts` reads the People API (`connections.list` and `otherContacts.list`) through `google.Pool` every 15 minutes. A failed account read keeps its cards; accounts are dropped only after a read where every account succeeded. The `contacts` connector owns the tools; handles and conversations in its output are limited to the networks the caller may read. `sqlindex.Migrate` writes `<file>.pre-v<N>` with `VACUUM INTO` before applying schema steps to an existing file, so every index has a way back.

## Simulation and end-to-end tests

`middlebird serve --sim <world.yaml>` runs the real gateway and domain connectors against a simulated outside world (`internal/sim`), for the Gherkin features in `e2e/` ([e2e/README.md](../e2e/README.md)). The seams are the narrowest interfaces Middlebird already owns: `connectors.Builtin(wire)` hands every connector to `sim.Wire`, which replaces the chat networks with `sim.Chat` (same ID, the live connector's `ChatConfig`), gives the Google connectors in-memory fakes of their API (`UseFakes`), and the inbox the hash embedder (`UseEmbedder`), switches Apple's apps off and refuses anything else that reaches out. Time is the process clock (`internal/clock`), manual in a simulation, so `Settle` moves it on timer by timer and waits until Middlebird is quiet. A simulation needs an empty Middlebird home, which it marks so live commands refuse it, allows only loopback traffic and serves its control API at `/sim/v1/`.
