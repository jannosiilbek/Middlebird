# Slack workspaces

Middlebird connects as a Slack member using desktop OAuth with PKCE. Each authorized workspace has its own user token in the system keychain. Socket Mode uses an app-level token to receive events for the installations of one Slack app. Use a private app for a single Middlebird instance. Workspace installation and user consent follow each workspace's app policies.

## Connect

1. Create a Slack app from the [manifest](../../packaging/slack/manifest.yaml). Confirm desktop PKCE and the exact loopback redirect are enabled. Generate an app-level token with `connections:write`. To authorize additional workspaces the app must be installable there. Slack may require enabling distribution and workspace approval. Keep the app-level token private to the operator of this instance.
2. Run `middlebird slack setup --client-id YOUR_CLIENT_ID`. Paste the app-level token at the hidden prompt. If you rotate the app-level token, restart the Middlebird daemon to reconnect it.
3. Run `middlebird slack login --all-conversations` to connect as yourself across the public and private channels you belong to, DMs and group DMs. For an existing private Slack app, add the four user scopes `channels:read`, `groups:read`, `im:read` and `mpim:read` in OAuth & Permissions before this login. The consent screen requests them to discover your memberships. For a fixed selection, use `middlebird slack login --channel C123,D456` (1–32 IDs). Either mode is read-only unless you add `--allow-send`. Authorize each workspace separately. Reconnecting with the all-conversations option expands an existing selection for the same member. To narrow coverage or switch people, disconnect that workspace first.
4. Use the usual shared index and daemon. On a fresh installation run `middlebird index merge` while the daemon is stopped, then `middlebird serve`. New authorizations are picked up while the daemon runs. Ask your agent to list inbox accounts with source `slack`.

## Read, reply and subscribe

A workspace named Work can appear as `slack:T123`. Its display name can change. Use the returned account ID in filters and keep complete IDs from the API when replying. For example, `slack:T123/C456` is a conversation and `slack:T123/C456/1760000000.000123` is a message.

- List conversations with `{"sources":["slack"],"accounts":["slack:T123"]}`. To read both workspaces in one query, pass both IDs in `accounts`.
- Subscribe to `inbox.message.created` with `{"account":"slack:T123","conversation_id":"slack:T123/C456"}`. Each subscription selects one workspace. Sender IDs also belong to a workspace. Tags and mail envelope filters are unavailable for Slack.
- Reply with `inbox_reply` and an existing conversation ID. Supply `reply_to_message_id` for a thread reply. A local client needs `slack:send` or `inbox:send`, and the workspace login must have allowed sending. Only text sends are supported. Use an idempotency key. After an ambiguous network failure with that key, inspect the conversation before requesting another send.
- A token with `slack:read` can read all authorized Slack workspaces on this Middlebird instance. Account filters select results. Deploy separate instances for principals with different workspace access requirements.

## History and disconnection

Socket events matching the installed app, workspace, user authorization and conversation selection feed the normal inbox. Committed inbound creations can trigger MCP events. Duplicate deliveries, self-sends, edits, deletions and history imports do not produce new arrival notifications.

In all-conversations mode, catch-up discovers active memberships with the workspace user's paginated `users.conversations` call. Replies check the current membership before sending. Membership changes affect future sync; already indexed messages remain until the workspace is disconnected. Live events must identify both the installation and the authorized human. All-conversation events also check the last complete membership list. On startup or just after joining, the first message may wait for Slack to retry after discovery. An unavailable or stale membership list suspends live ingestion for that workspace.

The first history sweep imports up to 15 recent top-level messages per selected conversation. Later sweeps page forward from the last completed interval, round-robin across that workspace's conversations. Each workspace gets at most one history request per minute, with Slack's longer Retry-After honored. Older history and thread replies missed while offline can be absent. Channel and sender IDs may appear as display names. File downloads and uploads are outside this connector's current coverage.

To disconnect, stop the daemon and run `middlebird slack logout T123`. This removes the workspace's local token and indexed messages and stops its event subscriptions. Other workspaces remain configured. Manage or revoke the app installation itself in Slack. No public event receiver is needed for this private Socket Mode setup.

[Slack desktop OAuth](https://docs.slack.dev/authentication/using-pkce/) · [Socket Mode](https://docs.slack.dev/apis/events-api/using-socket-mode/) · [Slack conversation history](https://docs.slack.dev/reference/methods/conversations.history/)
