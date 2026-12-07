# Middlebird

Connect your AI agent to multiple Gmail accounts and Slack workspaces, plus Messenger, Telegram, WhatsApp, iMessage and LinkedIn. Middlebird runs on your Mac and gives the agent one inbox to search over MCP or REST. Real-time push lets your [ChatGPT dot](https://learn.chatgpt.com/docs/dots) follow a project chat or flag mail from a client. You choose which accounts it can read and where it can send.

[Guided setup for ChatGPT or Codex](https://jannosiilbek.github.io/Middlebird/) · [API reference](docs/reference.md) · [MIT license](LICENSE)

## Install on macOS

Use a Mac that will stay awake while your agent needs it. Install [Go 1.27.3 or later](https://go.dev/dl/) and the Xcode command line tools (`xcode-select --install`). The build downloads the connector libraries.

```sh
git clone https://github.com/jannosiilbek/Middlebird.git
cd Middlebird
make sign-setup
make install
middlebird version
```

Choose a signing keychain password and save it in your password manager. The signing identity keeps macOS permissions valid across rebuilds. Keep the checkout in place because `make install` links to its executable.

## Connect your first account

On a fresh installation, initialize the message index before starting the service:

```sh
middlebird index merge
```

For WhatsApp, run the following while the service is stopped. On your phone, open **Linked devices → Link a device** and scan the QR code. Wait for the command to finish.

```sh
middlebird whatsapp link
middlebird token create --name my-agent --scopes whatsapp:read
```

For another channel, use its [account setup and read scope](docs/accounts.md). The token is printed once. Save it in your client's secret store.

```sh
middlebird service install
middlebird service status
curl -fsS http://127.0.0.1:7777/healthz
```

The service starts at login. With the token loaded into your shell as `MIDDLEBIRD_TOKEN`, check account access:

```sh
curl -fsS -H "Authorization: Bearer $MIDDLEBIRD_TOKEN" \
  http://127.0.0.1:7777/v1/inbox/accounts
```

Look for your channel and its connection state. Initial history sync can continue after the account connects.

## Connect your agent

- **ChatGPT:** [Set up a private MCP tunnel](skills/middlebird-setup/references/chatgpt.md). Keep the Mac service and the tunnel client running.
- **Codex or Claude:** [Configure a local MCP client](docs/clients.md). The default endpoint is `http://127.0.0.1:7777/mcp`.
- **REST:** Fetch `/v1/openapi.json` with the same bearer token to see the operations it can use.

In a new chat, ask your agent to call `inbox_list_accounts` and return the provider and connection state. A read-scoped token is sufficient. Grant sending separately if you want the agent to reply from your account.

## Optional features

- [Similarity search](docs/accounts.md#similarity-search) uses Ollama on your Mac. Keyword search works without model downloads.
- [Inbox events](docs/inbox-events.md) notify a subscribed client when an incoming message matches its filters.
- [Calendar, contacts and tasks](docs/reference.md) cover Apple and Google accounts. [Architecture](docs/architecture.md) describes indexing, agent runs and storage.

## Development

```sh
make test   # Go tests with the race detector
make lint
make e2e    # end-to-end tests against simulated accounts
```

Run `make docs` after changing tool or route metadata. Middlebird's code is [MIT-licensed](LICENSE). Dependencies have their own licenses.
