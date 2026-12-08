# Why Middlebird?

The invite came to one of your Gmail accounts. Someone sent the address on WhatsApp. Then the time changed. Was that in iMessage or Telegram? You just want to know when to show up.

With Middlebird, you can ask your agent “What time are we meeting?” It searches the accounts you connect, including Slack, LinkedIn and Messenger. You can also ask your [ChatGPT dot](https://learn.chatgpt.com/docs/dots) to let you know when the plan changes. For conversations you choose to follow, Middlebird sends updates to your agent in real time.

[Guided setup for ChatGPT or Codex](https://jannosiilbek.github.io/Middlebird/) · [API reference](docs/reference.md) · [MIT license](LICENSE)

## Set up with your agent

Open the [Middlebird setup page](https://jannosiilbek.github.io/Middlebird/) and copy the prompt into your agent’s chat. For ChatGPT, the page also has a setup plugin. Your agent uses the [setup skill](skills/middlebird-setup/SKILL.md) to install Middlebird and check the connection. You choose the first account and approve access. Keep your Mac awake to receive updates.

### Claude Code

```text
/plugin install middlebird --marketplace jannosiilbek/Middlebird
```

On Claude Code before 2.1.275, run `/plugin marketplace add jannosiilbek/Middlebird`, then `/plugin install middlebird@middlebird`.

The plugin connects Claude Code to Middlebird and adds skills for setup and everyday use: searching, triage, replies, calendar, contacts and tasks. See [Privacy](docs/privacy.md).

## Optional features

- [Similarity search](docs/accounts.md#similarity-search) uses Ollama on your Mac. Keyword search works without model downloads.
- [Inbox events](docs/inbox-events.md) notify a subscribed client when an incoming message matches its filters.
- [Calendar, contacts and tasks](docs/reference.md) cover Apple and Google accounts. [Architecture](docs/architecture.md) describes indexing, event delivery and storage.

## Development

```sh
make test   # Go tests with the race detector
make lint
make e2e    # end-to-end tests against simulated accounts
```

Run `make docs` after changing tool or route metadata. Middlebird's code is [MIT-licensed](LICENSE). Dependencies have their own licenses.
