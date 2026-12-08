# Privacy

Middlebird is software you run on your own Mac. It has no hosted service and its code contains no telemetry or analytics.

- **Where data lives.** Messages, mail, calendar, contacts and tasks are indexed in SQLite under `~/.middlebird` on your Mac. Connector credentials are stored in the macOS Keychain. Client tokens are stored only as SHA-256 hashes.
- **Who Middlebird talks to.** The providers you connect (for example Google, Microsoft, Slack, WhatsApp, Telegram, Meta and LinkedIn), to sync and to carry out actions you or your agent request. Similarity search uses Ollama on the same Mac. Inbox events, when you enable them, send matching messages to the callback a subscriber registered.
- **Who can read it.** Only clients holding a token you created. The listener defaults to `127.0.0.1`. A token's scopes limit which tools and accounts a client can use, and every call is recorded in a local audit log (`system_list_audit`).
- **Agents.** What an agent reads through Middlebird is sent to that agent's provider (for example Anthropic for Claude, OpenAI for ChatGPT) under that provider's terms. Grant each agent only the scopes it needs, and revoke a token with `middlebird token revoke`.
- **Removal.** Remove the service with `middlebird service uninstall`. Deleting `~/.middlebird` and the Keychain items under service `middlebird` removes everything.
