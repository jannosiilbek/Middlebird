# Middlebird

Connect your AI agent to multiple Gmail accounts and Slack workspaces, plus Messenger, Telegram, WhatsApp, iMessage and LinkedIn. Middlebird runs on your Mac and gives the agent one inbox to search over MCP or REST. Real-time push lets your [ChatGPT dot](https://learn.chatgpt.com/docs/dots) follow a project chat or flag mail from a client. You choose which accounts it can read and where it can send.

[Guided setup for ChatGPT or Codex](https://jannosiilbek.github.io/Middlebird/) · [API reference](docs/reference.md) · [MIT license](LICENSE)

## Set up with your agent

Open the [Middlebird setup page](https://jannosiilbek.github.io/Middlebird/) and copy the prompt into your agent’s chat. For ChatGPT, the page also has a setup plugin. Your agent uses the [setup skill](skills/middlebird-setup/SKILL.md) to install Middlebird and check the connection. You choose the first account and approve access. Keep your Mac awake to receive updates.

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
