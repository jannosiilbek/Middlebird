# Troubleshooting

## The Middlebird MCP server doesn't connect

"No bearer token" or HTTP 401 means the plugin has no valid token; any other connection error usually means the daemon isn't running. Use the `middlebird-setup` skill: it checks the service, creates a token and configures the plugin. For a daemon on another Mac, set **Middlebird server** to its `/mcp` URL with `/plugin configure middlebird@middlebird`; that Mac must be awake. `system_get_status` (scope `system:read`) shows each connector's state.

## A tool is missing or access is denied

Tools appear only for scopes the token holds. Add scopes to the existing token without changing its secret, effective immediately:

```sh
middlebird token list
middlebird token scopes <name> --add inbox:send
```

Useful scope sets:

| Use | Scopes |
|---|---|
| Read all messages and mail | `inbox:read`, `email:read` |
| Reply and send everywhere | add `inbox:send`, `email:send` (narrower: `whatsapp:send`, `gmail:send`, …) |
| Mark read, archive, label, drafts | add `inbox:write`, `email:write` |
| Calendar, tasks, contacts | `calendar:read`/`write`, `todo:read`/`write`, `contacts:read` (`contacts:manage` to merge contacts) |
| Status and audit log | `system:read` |

Provider scopes (`gmail:read`, `slack:read`, …) limit a token to one network. Suggest the smallest set that covers what the user asked for, and let them run the command; don't widen access on your own.

For Outlook, sending and changes also need the mailbox login to include them: `middlebird outlook login --alias <name> --write --send`, then `middlebird service restart`.

## An account shows nothing or looks stale

Call the domain's accounts tool (`inbox_list_accounts`, `calendar_list_accounts`, `todo_list_accounts`, `contacts_list_accounts`). It gives each account's state, sync progress, the oldest and newest indexed item, and what the user must do when a login expired. On the Mac, `middlebird service status --account <provider or account ID>` prints a redacted check of that account's setup. Per-channel logins and permissions are in the [channel guide](https://github.com/jannosiilbek/Middlebird/blob/main/docs/accounts.md).

Mail older than the sync window is still reachable with `email_search_threads` (Gmail). Semantic search needs Ollama with the configured models (`middlebird index spaces`); without it, keyword search still works.
