# First read in ChatGPT

Check access before building. In [ChatGPT Plugins on the web](https://chatgpt.com/plugins) the intended workspace must allow adding and using a custom MCP server with **Connection → Tunnel**. In [Platform tunnel settings](https://platform.openai.com/settings/organization/tunnels) use a tunnel associated with that workspace. Creating or editing a tunnel requires **Tunnels Read + Manage**. The runtime principal and the person selecting the tunnel need **Read + Use**. A workspace admin handles custom-server access; a Platform organization owner or RBAC admin handles tunnel access.

1. After Middlebird's local account check succeeds, install the tunnel client from Platform settings or the [official releases](https://github.com/openai/tunnel-client/releases/latest). Run `tunnel-client help quickstart`. Reuse an existing Middlebird profile if it already targets the correct tunnel and Mac. Keep the Mac awake and connected.
2. In the local environment supply the restricted runtime key as `CONTROL_PLANE_API_KEY`, the tunnel ID as `TUNNEL_ID`, and the dedicated provider-read token as `MIDDLEBIRD_TOKEN` for the Middlebird subprocess. Keep all secret values out of prompts, command arguments and logs. Confirm `command -v middlebird` resolves to the intended executable.
3. For a fresh profile run the following. Keep the foreground runner active during discovery and the first tool call.

   ```sh
   tunnel-client init --sample sample_mcp_stdio_local \
     --profile middlebird --tunnel-id "$TUNNEL_ID" \
     --mcp-command "$(command -v middlebird) mcp"
   tunnel-client doctor --profile middlebird --explain
   tunnel-client run --profile middlebird
   ```

4. Once the runner is polling, select the tunnel in **Add custom MCP server**. Create the private runtime plugin, install it in the intended workspace, then select it with **@** in a fresh chat. The downloaded Middlebird Setup plugin supplies setup instructions. The runtime plugin provides the inbox tools.
5. Call `inbox_list_accounts` for the chosen provider. Confirm the selected account and return only its provider and state. After this succeeds, configure the tunnel client's login service with the same secret references and absolute executable path. Repeat the read after switching from foreground to service.

If the tunnel is missing, check the workspace association and Read + Use. If no tools appear, check the installed runtime plugin, active polling and the stdio executable. On access denied, check the runner's Middlebird token and provider read scope. For an empty or disconnected account, follow the local `middlebird service status --account PROVIDER` result. Keep the listener private. When workspace policy blocks the tunnel, the local Codex fallback uses the same daemon and read token. Report ChatGPT as pending.

[OpenAI Secure MCP Tunnel](https://developers.openai.com/api/docs/guides/secure-mcp-tunnels) · [Add a custom MCP server](https://developers.openai.com/api/docs/guides/custom-mcp-server)
