# Why Middlebird?

The invite came to one of your Gmail accounts. Someone sent the address on WhatsApp. Then the time changed. Was that in iMessage or Telegram? You just want to know when to show up.

With Middlebird, you can ask your agent “What time are we meeting?” It searches the accounts you connect, including Slack, LinkedIn and Messenger. You can also ask your [ChatGPT dot](https://learn.chatgpt.com/docs/dots) to let you know when the plan changes. For conversations you choose to follow, Middlebird sends updates to your agent in real time.

## Set up with your agent

Open the [setup page](https://jannosiilbek.github.io/Middlebird/) for the ChatGPT plugin or a prompt to give your agent. The [setup skill](skills/middlebird-setup/SKILL.md) guides installation on your Mac. You choose the accounts and approve access. The Mac must be awake to deliver updates.

## What you can connect

- Search conversations across connected accounts. [Similarity search](docs/accounts.md#similarity-search) adds local Ollama embeddings. Keyword search works without a model download.
- Follow new messages or Gmail label changes with [filtered inbox events](docs/inbox-events.md).
- Work with calendars, contacts and tasks from Apple and Google. See the [API reference](docs/reference.md) for available operations and permissions.

## Development

```sh
make lint
make test             # Go tests with the race detector
make e2e              # end-to-end scenarios against simulated accounts
make e2e TAGS=@inbox  # run just the inbox scenarios
```

Each [scenario](e2e/features) starts the real binary with its own temporary home. To reproduce a case interactively, run `make sim` with the [demo world](e2e/worlds/demo.yaml) or pass `WORLD=path/to/world.yaml`. For a failing test, inspect the world, service log, outbox and model calls in `e2e/out/`.

Use existing [feature steps](e2e/suite.go) and [model fixtures](e2e/fixtures/llm.yaml) when adding a scenario. Scripted answers can extend earlier templates. The suite detects unused steps and unmatched model requests. The [simulator control API](internal/sim/control.go) handles test input and time.

Read the [architecture guide](docs/architecture.md) for the service and storage design. Run `make docs` after changing tool or route metadata. Middlebird is [MIT-licensed](LICENSE).
