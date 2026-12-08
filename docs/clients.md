# Local MCP clients

Start the [Mac service](../skills/middlebird-setup/SKILL.md#install-the-service) and create a token for the channels the client may read. Supply it locally as `MIDDLEBIRD_TOKEN`.

## Codex

Add this to `~/.codex/config.toml`, then start Codex with the token in its environment:

```toml
[mcp_servers.middlebird]
url = "http://127.0.0.1:7777/mcp"
bearer_token_env_var = "MIDDLEBIRD_TOKEN"
```

## Claude Code

Install the plugin, which adds the connection and skills for setup and everyday use:

```text
/plugin install middlebird --marketplace jannosiilbek/Middlebird
```

On Claude Code before 2.1.275, run `/plugin marketplace add jannosiilbek/Middlebird`, then `/plugin install middlebird@middlebird`.

Enter the token when asked, or later with `/plugin configure middlebird@middlebird`, then run `/reload-plugins`. The server defaults to `http://127.0.0.1:7777/mcp`.

To add only the MCP server instead:

```sh
claude mcp add --transport http middlebird http://127.0.0.1:7777/mcp \
  --header "Authorization: Bearer $MIDDLEBIRD_TOKEN"
```

This registers the bearer token in the client's configuration. Use a dedicated token you can revoke.

## Claude Desktop

From the checkout, run `make mcpb`, then `open bin/middlebird.mcpb`. Enter the token in the extension's **Middlebird token** field.

## Other stdio clients

Set the command to the absolute path from `command -v middlebird`, with one argument, `mcp`. Provide `MIDDLEBIRD_TOKEN` through the client's secret settings. The stdio process forwards calls to the running daemon.

Verify access from a new chat by calling `inbox_list_accounts`. If discovery succeeds but the call is denied, check the token's provider read scope.
