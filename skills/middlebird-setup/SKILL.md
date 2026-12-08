---
name: middlebird-setup
description: Connect one messaging account on a Mac and verify a read from ChatGPT, local Codex or Claude Code. Resume from the installed service and account state.
---

# Set up Middlebird

The goal is one chosen account returned by `inbox_list_accounts` **in the intended client**, using a dedicated provider-read token. Report the provider and state only. An empty list, a successful health request, and tool discovery are intermediate results.

## Check before installing

1. Confirm you have a shell on the Mac that will host the service (`uname -s` returns `Darwin`) and access to its user's graphical login session. If you only have a cloud shell, hand the landing-page prompt to a local coding agent. Have the person enter passwords and handle macOS permissions or account consent on the Mac.
2. For ChatGPT, first check the intended workspace on the web can add **Plugins → Add custom MCP server → Tunnel**. Confirm a tunnel can be associated with that workspace and a restricted runtime key is available from the Platform organization. See [tunnel prerequisites and recovery](https://github.com/jannosiilbek/Middlebird/blob/main/skills/middlebird-setup/references/chatgpt.md) (bundled at `references/chatgpt.md`). If access is blocked, explain the missing permission and offer local Codex before installing anything.
3. Choose one account with the user. For a Mac already using Messages, the path below uses iMessage if the user accepts Full Disk Access for Middlebird. For another choice follow just that row in the [channel guide](https://github.com/jannosiilbek/Middlebird/blob/main/docs/accounts.md), including its login order, and substitute its read scope and account ID below.

## Resume from the Mac

Check `command -v middlebird`, the permanent checkout's binary if known, and whether `~/.middlebird` or `~/.gatey` exists. With an installed binary run:

```sh
middlebird service status --account imessage
```

Use the selected provider or exact account ID locally (for example `gmail:personal`). Repeat after each completed step or blocker. The JSON gives service installation/running flags for the login service, listener health, selected account state, a blocker code and the next action. Health can be degraded because of an unrelated connector. Once the chosen account is `ok` or `syncing`, proceed to the client read. The local check always reports `client_read: unverified`.

If an older CLI lacks this flag, reuse `middlebird service status` and verify the account in the client. Reuse the installation and the selected account's existing read-only client credential if available. If a legacy home, occupied listener, or conflicting service is found, identify the owner locally before acting. Keep migration, replacement and re-pairing outside first-run setup.

## Install the service

On a **fresh** Mac check `xcode-select -p`, `git`, `make`, and `go version` against the `go` directive in the checkout's `go.mod`. Resolve missing build tools first. Clone to a permanent path without spaces and keep it there; the installed command links to the build.

```sh
git clone https://github.com/jannosiilbek/Middlebird.git
cd Middlebird
make sign-setup
make install BINDIR="$HOME/.local/bin"
export PATH="$HOME/.local/bin:$PATH"
middlebird version
middlebird index merge
```

Run signing in an interactive Mac terminal so the user can set and save the keychain password locally. If signing needs a terminal, resume at that command. For later shells add the user bin directory to PATH or use the absolute binary path. Create the empty shared index only on a confirmed fresh install.

For iMessage, have the user allow the signed checkout's `bin/middlebird` under **System Settings → Privacy & Security → Full Disk Access**. Use `middlebird service install` once to start it at login. After a permission change, allow 30 seconds for the iMessage connector to retry, then run the account check again. Keep the default loopback listener.

Use a dedicated read-only token in the local client environment. If creating one, capture stdout privately from `middlebird token create --name first-read --scopes imessage:read` with tracing off; store it locally and supply it as `MIDDLEBIRD_TOKEN`. Never print its value in chat. Reuse it on retry. A provider scope can cover multiple accounts of that provider. Run the account check again with the token loaded.

## Verify the read

Use the bundled tunnel guide to connect ChatGPT. If ChatGPT access is unavailable and the user chooses local Codex, use the same Mac and the [local Codex configuration](https://github.com/jannosiilbek/Middlebird/blob/main/docs/clients.md). Launch Codex with the read token in its environment.

If the user chose Claude Code and has the Middlebird plugin (`/plugin install middlebird --marketplace jannosiilbek/Middlebird`), have them run `/plugin configure middlebird@middlebird`, paste the read token into **Middlebird token**, keep the default server, and run `/reload-plugins`. Remove a Middlebird server added earlier with `claude mcp add` (`claude mcp remove middlebird`) so the tools aren't listed twice.

In a fresh client conversation select Middlebird and ask: “Call inbox_list_accounts for iMessage. Verify that the chosen account is connected. Return only the provider and state.” Adjust the provider for the chosen account. Success is the actual scoped tool result for that account in state `ok` or `syncing`. Record which client succeeded. A local Codex read leaves ChatGPT verification outstanding.

Stop here. Additional accounts, writes, inbox push and Ollama similarity models can wait until the user wants them.
