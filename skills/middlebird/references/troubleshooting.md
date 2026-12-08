# Troubleshooting

## The Middlebird MCP server doesn't connect

Check these in order, on the Mac that runs Middlebird:

1. **Installed and running:** `middlebird service status` and `curl -fsS http://127.0.0.1:7777/healthz`. If `middlebird` isn't found, use the `middlebird-setup` skill to install it.
2. **Token set in the plugin:** the plugin sends the token from its configuration. Create one if needed (below), then run `/plugin configure middlebird@middlebird` in Claude Code, paste it into **Middlebird token**, and run `/reload-plugins`. From a shell: `claude plugin configure middlebird@middlebird` with the values as JSON on stdin.
3. **Server URL:** the default `http://127.0.0.1:7777/mcp` is the daemon on this Mac. For a daemon on another Mac, set **Middlebird server** to its `/mcp` URL (for example over Tailscale), and that Mac must be awake.
4. **Duplicate servers:** if Middlebird was also added by hand (`claude mcp add … middlebird`), remove that entry with `claude mcp remove middlebird` so the tools aren't listed twice.

`system_get_status` (scope `system:read`) shows each connector's state and why it is degraded or down.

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

Call the domain's accounts tool (`inbox_list_accounts`, `calendar_list_accounts`, `todo_list_accounts`, `contacts_list_accounts`). It gives each account's state, sync progress, the oldest and newest indexed item, and what the user must do when a login expired. On the Mac, `middlebird service status --account <provider or account ID>` prints a redacted check of that account's setup. Typical fixes, run by the user on the Mac:

- WhatsApp unlinked: stop the service, `middlebird whatsapp link`, scan the code under **Linked devices**, start the service.
- iMessage empty: grant Full Disk Access to the signed `middlebird` binary (or `Middlebird.app`), then `middlebird service restart`.
- Gmail or Outlook expired: `middlebird gmail login --alias <name>` or `middlebird outlook login --alias <name>`.
- Slack conversation missing: only selected conversations are followed; see `docs/connectors/slack.md` in the Middlebird repository.

Mail older than the sync window is still reachable with `email_search_threads` (Gmail). Semantic search needs Ollama with the configured models (`middlebird index spaces`); without it, keyword search still works.
