# Local MCP clients

Use a running [Mac service](../skills/middlebird-setup/SKILL.md#install-the-service) and a dedicated token for the [sources](accounts.md) this client may read. For terminal clients, supply the token through the local `MIDDLEBIRD_TOKEN` environment variable before launching the client.

## Codex

Add this to `~/.codex/config.toml`, then start Codex with the token in its environment:

```toml
[mcp_servers.middlebird]
url = "http://127.0.0.1:7777/mcp"
bearer_token_env_var = "MIDDLEBIRD_TOKEN"
```

## Claude Code

Add the entry to the project's `.mcp.json`. Claude Code expands the environment reference at launch. [Claude Code MCP configuration](https://code.claude.com/docs/en/mcp#environment-variable-expansion-in-mcpjson)

```json
{
  "mcpServers": {
    "middlebird": {
      "type": "http",
      "url": "http://127.0.0.1:7777/mcp",
      "headers": {"Authorization": "Bearer ${MIDDLEBIRD_TOKEN}"}
    }
  }
}
```

## Claude Desktop

From the checkout, run `make mcpb`, then `open bin/middlebird.mcpb`. Enter the token in the extension's **Middlebird token** field.

## Other stdio clients

Set the command to the absolute path from `command -v middlebird`, with one argument, `mcp`. Provide `MIDDLEBIRD_TOKEN` through the client's secret settings. The stdio process forwards calls to the running daemon.

In a new chat, call `inbox_list_accounts` for messaging or mail, or the account-listing tool for your [calendar, contacts or tasks](accounts.md#calendars-contacts-and-tasks). Check the returned connection state.
