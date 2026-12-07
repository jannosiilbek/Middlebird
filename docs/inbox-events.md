# Inbox events

Middlebird can deliver an incoming message to a ChatGPT Work chat or dot through the existing private MCP connection. The inbound MCP tunnel carries discovery, subscribe, renew, unsubscribe and authorized tool reads. Middlebird separately sends signed HTTPS requests to the verified public callback that the subscriber supplies.

## Enablement

Delivery defaults to off. It requires the inbox connector, Middlebird's shared messaging index, a writable secrets store for the encryption key, and outbound HTTPS to the callback. A Middlebird installation using per-connector databases must complete its existing index merge before enabling events. During a separately scheduled rollout, set the top-level `inbox_events: true` in Middlebird's configuration and start the updated daemon. Rescan the plugin. Both `/mcp` and `/mcp/inbox` advertise `inbox.message.created`. The usual hourly inbox reader can keep its own cursor throughout the pilot.

Subscribe with one exact account from `inbox_list_accounts`. The optional `conversation_id` and `sender_id` narrow matching. Scopes are the same as the inbox reader. A network read grant authorizes that network and an inbox read grant authorizes every network. A subscription binds its exact filters, callback, immutable Middlebird credential ID and source account owner. Other clients sharing a bearer credential share its authority. iMessage refers to this Mac's local Messages store. Each callback contains conversation and message IDs. These IDs can contain personal handles. To resolve an event, fetch the conversation with `inbox_get_messages` and match its message ID, paging if needed.

### Groups and message tags

Select a group or channel on any supported network with the same `conversation_id` filter. Use `inbox_list_conversations` with `sources`, `name_contains`, and `types: ["group", "channel"]` to find candidates. If a name matches multiple chats, ask which one to use. The subscription follows the selected ID through title changes.

An account with `supports_message_tags: true` accepts optional `include_any_tags` and `exclude_any_tags` arrays. For example, `{"account":"gmail:personal","include_any_tags":["Invoices"],"exclude_any_tags":["Spam","Trash"]}` matches a new message with at least one included tag and none of the excluded tags. Sender and conversation filters still apply. Middlebird resolves trimmed, case-insensitive names within that account when registering, and retains the stable IDs through renewals and tag renames. Unknown or ambiguous names, empty lists and unsupported accounts produce errors. A later tag edit does not generate an arrival. Retries and replays use tags observed with the first live receipt. The callback contains only the usual message and conversation IDs in its data.

## Delivery and recovery

Each adapter records positive evidence of an incoming message in the same SQLite transaction as the normalized record. A message first seen in history can acquire a receipt later. Only the first live observation creates a receipt. Initial historical imports, self-sends, drafts, edits, reactions and deletes produce no create notification. Middlebird keeps a small receipt with each eligible indexed message, including while outbound delivery is disabled. A brand new subscription starts at the current receipt sequence.

Each subscription advances one durable cursor in receipt order. The worker wakes on commit and scans every two seconds for missed wakeups. A 2xx acknowledges receipt. A lost acknowledgement can cause redelivery. Consumers should deduplicate their workflow by source message ID and action, including when a pull fallback sees the same message. Middlebird checks the current credential and account at dispatch. Revocation prevents new attempts once observed. A receiver may already have accepted an in-flight request.

Callbacks have a six-second timeout and four concurrent delivery slots across the daemon. A failed connection, 408, 429 or 5xx triggers jittered backoff and honors Retry-After. Affected subscriptions retain their cursor and quiet period through restart. After twelve failed attempts delivery parks. Renew with a cursor to request another attempt budget. A 410, 413 or permanent rejection stops the subscription. For replacement, unsubscribe and enroll again. Resolve any intervening gap through scoped inbox reads. Expiry stops delivery. Middlebird grants up to 24 hours per renewal, retains replay for seven days, reports truncation on renew and removes expired subscription metadata after the replay window. Limits are 64 stored subscriptions per credential and 256 per instance. The callback and signing keys are encrypted at rest. Back up the matching key with the database using the installation's normal secrets backup process.

## Arrival filters and preview

One subscription selects an exact account. All supplied criteria must match. Tag exclusions always win. Accounts reporting `supports_mail_envelope` currently capture these Gmail facts when Middlebird first records a live receipt.

| Field | Match |
| --- | --- |
| `sender_domain` | Exact domain of the parsed From address, normalized to lowercase IDNA ASCII. Subdomains require their own rule. Treat this as routing information. Sender authentication requires separate evidence. |
| `subject_contains` | One literal, Unicode case-folded substring, up to 256 UTF-8 bytes after normalization. |
| `has_attachment` | True for at least one non-inline attachment. False requires positive knowledge of the envelope. |
| `attachment_type` | One exact MIME type such as `application/pdf`, or a final filename extension such as `.pdf`. Matching ignores case and MIME parameters. An extension checks the filename even when the MIME type is generic. Inline parts do not count. |

For example, use `{"account":"gmail:work","sender_domain":"example.org","subject_contains":"invoice","attachment_type":".pdf","include_any_tags":["Accounts"],"exclude_any_tags":["Spam"]}` as the arguments to `inbox.message.created`. Unknown facts on receipts predating this version cannot satisfy an envelope filter. A message already labeled at arrival can match the arrival event.

To preview, call `inbox_preview_event_filter` with the same flat arguments and optional `event` and `limit`. The REST equivalent is `GET /v1/inbox/events/preview?account=gmail%3Awork&sender_domain=example.org&has_attachment=true&limit=100`. The sample is the newest eligible receipts in that account from the last seven days, capped at 500. Middlebird returns counts, coverage, whether more were available and up to three message IDs. This local query does not fetch mail, mark it read, create a task or invoke a callback.

## Tag additions after arrival

`inbox.message.tag_added` takes an exact `account` and required `include_any_tags`, for example `{"account":"gmail:personal","include_any_tags":["Follow up"]}`. Accounts advertising `supports_tag_additions` support it. Gmail supplies this history today. It observes explicit additions to eligible, previously indexed incoming messages, including older messages. Applying a native Gmail rule and manually adding a label can produce the same provider history evidence. Middlebird cannot identify who added a tag. Prefer native Gmail rules for richer mail classification, then subscribe to the resulting label. The callback contains the existing message and conversation IDs only.

A removal followed by a new addition can trigger again. Repeated additions to an already-labeled message, replayed history IDs, baseline imports and resync snapshots produce no tag-added receipt. Middlebird commits the history fence and receipt together. A newly discovered message in the same catch-up batch, or an addition already reflected in the local index, is ambiguous and is skipped. When Gmail returns an expired history cursor, Middlebird resumes from a fresh checkpoint. It cannot reconstruct intermediate tag transitions from the surviving labels. Preview reports only captured receipts.

## Drafts and bulk labeling

* List draft message IDs with `email_list_drafts`, for example `{"account":"gmail:personal","limit":25}`. Pass `next_cursor` as `cursor` on the same mailbox. Listing fetches no message bodies.
* Dry run `email_preview_label_by_query` with an exact account, native Gmail message query and one existing user label name, for example `{"account":"gmail:work","query":"from:billing@example.org has:attachment newer_than:7d","label":"Accounts"}`. Review the exact message IDs with the user. A partial result or an empty result has no plan. Narrow the query if it exceeds 100 distinct messages or ten provider pages. The standard messages listing excludes spam and trash.
* Only after the user approves, call `email_apply_label_plan` with the same account, the returned plan ID and `approved:true`. A plan is bound to the caller, mailbox owner, label ID and exact message IDs, expires after ten minutes and disappears on restart. Apply adds the label at message level. It cannot create a label, remove Inbox, expand to a thread or pull in a later match. A repeat of an accepted plan returns the original count. After an uncertain provider response a retry adds the same label to the same pinned set. After restart, preview and obtain approval again.

Provider references: [Gmail history](https://developers.google.com/workspace/gmail/api/reference/rest/v1/users.history/list), [draft listing](https://developers.google.com/workspace/gmail/api/reference/rest/v1/users.drafts/list), [message search](https://developers.google.com/workspace/gmail/api/reference/rest/v1/users.messages/list), [message label updates](https://developers.google.com/workspace/gmail/api/reference/rest/v1/users.messages/batchModify).

## Validation and rollout

1. Run `go test ./internal/mcpevents ./internal/gateway ./connectors/...` for isolated fixtures. They exercise callback signing, both discovery versions, duplicates, rollback, ambiguous acknowledgement, retry, permissions and replay. No real channel account is needed.
2. On a consenting pilot, use the default dispatch-off mode to compare local receipt counts and eligible inbox updates through restart, cold history and sleep. Include late or missing events in the comparison.
3. Enable one read-only workflow and one conversation. Confirm one matching and one nonmatching synthetic event end to end. Measure source time to local observation, local observation to callback 2xx, and callback acceptance to assistant run or visible notification separately. Delivery logs include network, attempt count and the first two intervals. Source device clock skew affects the first interval.
4. Expand by account after validating coverage and latency with the hourly reader. Disabling delivery stops the event worker on the next daemon start. The pull reader keeps working. An expired Gmail history cursor, Telegram channel gap, unavailable Messenger history, or provider state restored from a backup can leave messages recoverable only through normal source reconciliation. Middlebird cannot deliver while its host sleeps. Acknowledgement does not establish assistant execution or notification latency.

[MCP Events](https://developers.openai.com/plugins/build/mcp-events) · [Secure MCP tunnels](https://developers.openai.com/api/docs/guides/secure-mcp-tunnels)
