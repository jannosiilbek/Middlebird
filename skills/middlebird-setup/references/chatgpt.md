# Connect ChatGPT through a private tunnel

Middlebird listens on localhost. OpenAI's tunnel client runs on the same Mac and makes the outbound connection. Use one combined MCP connection for ChatGPT. Its catalog and startup guidance follow the token’s permissions. The REST API stays on the daemon and does not need a tunnel profile. People allowed to use the connector get the access granted by its Middlebird token. Restrict it to the intended user or workspace.

1. In [OpenAI Platform tunnel settings](https://platform.openai.com/), select your organization, create or select a tunnel, and associate your ChatGPT workspace. The operator needs permission to use the tunnel and add a custom MCP server.
2. Install OpenAI's `tunnel-client` and run `tunnel-client help quickstart`. On the Mac, supply the restricted control-plane credential and a separate read-scoped `MIDDLEBIRD_TOKEN` through the local secret environment.
3. Initialize a named stdio profile. Set `TUNNEL_ID` to the tunnel ID shown in Platform. Use an absolute executable path; a launch service may have a different PATH from your shell.

   ```sh
   tunnel-client init --sample sample_mcp_stdio_local \
     --profile middlebird --tunnel-id "$TUNNEL_ID" \
     --mcp-command "$(command -v middlebird) mcp"
   tunnel-client doctor --profile middlebird --explain
   tunnel-client run --profile middlebird
   ```

4. Once the client reports active polling, use the tunnel client's service instructions to run that profile at login. Supply the credentials to the service too. If the service uses a wrapper, have it load the Middlebird token locally and exec the absolute Middlebird binary with the `mcp` argument.
5. In ChatGPT Plugins, add a custom MCP server, choose **Tunnel**, and select your tunnel. In a new chat, ask it to call `inbox_list_accounts` and return only provider names and connection states.

If the tunnel is missing, check workspace association and tunnel permissions. If discovery fails, check polling and the stdio command. If the tool is visible but access is denied, check the Middlebird token scope. [OpenAI Secure MCP Tunnel guide](https://developers.openai.com/api/docs/guides/secure-mcp-tunnels)
