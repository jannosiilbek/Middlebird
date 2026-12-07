---
name: middlebird-setup
description: Install Middlebird as a macOS login service, connect an account, and verify read access from ChatGPT or a local MCP client.
---

# Set up Middlebird

Identify the Mac, the first account to connect and the agent that will use it. Run terminal steps on that Mac. If you have no shell there, ask the user to open this skill in an agent with terminal access on that Mac. Have the user enter passwords, tokens and provider consent locally.

## Install the service

Check `command -v middlebird`, `middlebird service status` if installed, and whether `~/.middlebird` or `~/.gatey` already exists. Reuse an existing installation. A Gatey migration needs a backup, its signing identity and access to Keychain secrets. Keep the existing service running until a migration and rollback have been verified.

For a fresh install, check `xcode-select -p` and compare `go version` to [go.mod](https://github.com/jannosiilbek/Middlebird/blob/main/go.mod). Install missing prerequisites before building. Keep the checkout in a permanent directory because the installed command links to it:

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

Use the [account guide](https://github.com/jannosiilbek/Middlebird/blob/main/docs/accounts.md) for the chosen source's login, macOS permissions and read scope. Pair WhatsApp before starting the daemon. Create a dedicated client token with the selected scope, for example:

```sh
middlebird token create --name my-agent --scopes whatsapp:read
```

Have the user run that command in their own terminal and save its one-time output in their local secret store. Add write access only for an action the user requests.

```sh
middlebird service install
middlebird service status
```

Keep the default loopback listener. The LaunchAgent runs in the user's login session. Remote access needs the Mac awake and connected.

## Connect the agent

For ChatGPT, follow the bundled [private tunnel guide](references/chatgpt.md). For Codex, Claude or another local client, use [local MCP configuration](https://github.com/jannosiilbek/Middlebird/blob/main/docs/clients.md).

In a fresh chat, call the account-listing tool for the chosen source. For messaging or mail, use `inbox_list_accounts`. For calendars, contacts or tasks, use `calendar_list_accounts`, `contacts_list_accounts` or `todo_list_accounts`. Report the source and connection state only. For optional local models, follow [Similarity search](https://github.com/jannosiilbek/Middlebird/blob/main/docs/accounts.md#similarity-search).
