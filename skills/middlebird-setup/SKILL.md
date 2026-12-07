---
name: middlebird-setup
description: Install Middlebird as a macOS login service, connect a communication account, and verify read access from ChatGPT or a local MCP client.
---

# Set up Middlebird

Identify the Mac, the first account to connect and the agent that will use it. Run terminal steps on that Mac. If you have no shell there, ask the user to open this skill in an agent with terminal access on that Mac. Have the user enter passwords, tokens and provider consent locally.

## Install the service

Check `command -v middlebird`, `middlebird service status` if installed, and whether `~/.middlebird` or `~/.gatey` already exists. Reuse an existing installation. A Gatey migration needs a backup, its signing identity and access to Keychain secrets. Keep the existing service running until a migration and rollback have been verified.

For a fresh install, check `xcode-select -p` and the Go version in the [public repository](https://github.com/jannosiilbek/Middlebird). Install missing prerequisites before building. Keep the checkout in a permanent directory because the installed command links to it:

```sh
git clone https://github.com/jannosiilbek/Middlebird.git
cd Middlebird
make sign-setup
make install
middlebird version
middlebird index merge
```

Ask the user to save the signing keychain password in their password manager. Go fetches the connector libraries. If the install target is unwritable, set `BINDIR` to a user-writable directory on PATH.

## Connect one account

Follow [the channel guide](https://github.com/jannosiilbek/Middlebird/blob/main/docs/accounts.md). Pair WhatsApp before starting the daemon. Have the user open Linked devices on their phone and scan the pairing code. For iMessage, grant Full Disk Access to the signed binary. For Gmail, the user supplies a desktop OAuth client and authorizes each mailbox. Slack needs its app setup, workspace authorization and selected conversation IDs.

Create a separate token for the client. For example, WhatsApp read access uses:

```sh
middlebird token create --name my-agent --scopes whatsapp:read
```

The token is displayed once. Store it locally. Offer write scopes only when the user asks to send.

```sh
middlebird service install
middlebird service status
curl -fsS http://127.0.0.1:7777/healthz
```

For a branded macOS privacy-settings entry, run `make macos-app` in the checkout and install the service with `bin/Middlebird.app/Contents/MacOS/middlebird service install`. Select `bin/Middlebird.app` in Full Disk Access. Rebuild that bundle with `make macos-app` for updates.

Keep the default loopback listener. The LaunchAgent runs in the user's login session. Remote access needs the Mac awake and connected.

## Connect the agent

For ChatGPT, follow [Connect ChatGPT](https://github.com/jannosiilbek/Middlebird/blob/main/skills/middlebird-setup/references/chatgpt.md), also bundled as `references/chatgpt.md` in the plugin. For Codex, Claude or a stdio client, use [local MCP configuration](https://github.com/jannosiilbek/Middlebird/blob/main/docs/clients.md). In a fresh chat, call `inbox_list_accounts` and return only the provider and connection state. This verifies the actual client, token and account without reading a message.

## Optional local models

For similarity search, check `middlebird index spaces` and `ollama list`. Install [Ollama for macOS](https://docs.ollama.com/macos) if needed and enable it at login. Pull the missing models for the configured spaces. The defaults are `snowflake-arctic-embed2` and `bge-m3`. Verify with a paraphrased search for a harmless item once it is indexed.
