# Connect an account

Start with one channel. Complete its login on the Mac that runs Middlebird, then create a client token with the corresponding read scope.

| Channel | Setup | Read scope |
| --- | --- | --- |
| WhatsApp | Stop Middlebird before pairing. Run `middlebird whatsapp link`, scan the QR code under **Linked devices**, then start the service. [WhatsApp details](connectors/whatsapp.md) | `whatsapp:read` |
| Telegram | Create a desktop app at [my.telegram.org](https://my.telegram.org). Run `middlebird telegram setup` with its API ID and hash, then `middlebird telegram login`. Scan the QR code in Telegram under **Settings → Devices**. | `telegram:read` |
| iMessage and SMS | Sign in to Messages on the Mac. In **System Settings → Privacy & Security → Full Disk Access**, add the signed `bin/middlebird` executable, then run `middlebird service restart`. Sending also requires Automation permission for Messages. | `imessage:read` |
| Gmail | Enable the Gmail API in your Google Cloud project and download a **Desktop app** OAuth client. Run `middlebird gmail setup /path/to/client.json`, then `middlebird gmail login --alias personal`. Repeat login with a different alias for another mailbox. | `gmail:read` |
| Slack | Create a Slack app using the supplied manifest. Authorize each workspace and select conversation IDs. Workspace approval may be required. [Slack setup](connectors/slack.md) | `slack:read` |
| Messenger | Run `middlebird messenger login` and follow the local prompts for your own account. [Messenger setup and history limitations](connectors/messenger.md) | `messenger:read` |
| LinkedIn | Run `middlebird linkedin login` on the Mac and follow the local prompts for your own signed-in browser session. Check with `middlebird linkedin status`. | `linkedin:read` |

WhatsApp, Messenger and LinkedIn use unofficial clients. Platform changes can interrupt these connections or lead to account restrictions. Complete pairing and credential entry locally. Keep session details out of chat.

A provider scope such as `gmail:read` can expose multiple connected accounts of that provider. An account filter narrows a query. Grant only the provider scopes that client needs. An `inbox:send` token can send real messages across channels; a scope such as `whatsapp:send` limits sending to that provider.

## Similarity search

Install [Ollama for macOS](https://docs.ollama.com/macos) and enable it at login. Run `middlebird index spaces` to see the configured models and indexing progress. For the default spaces:

```sh
ollama pull snowflake-arctic-embed2
ollama pull bge-m3
middlebird index spaces
```

After an item is indexed, ask your agent to search for it using different wording. Use `ollama ps` to see which models are loaded.

## Service settings

Middlebird reads `~/.middlebird/config.yaml`. The default listener is `127.0.0.1:7777`. For national phone numbers, set `MIDDLEBIRD_PHONE_REGION` to a two-letter region such as `GB` before installing the service. The compatibility default is `EE`.

For an existing installation, run `middlebird index status` before changing the index. Run `middlebird index merge --dry-run` to inspect a proposed merge. After rebuilding, run `middlebird service restart`. If signing fails, unlock the installed signing keychain. Unattended builds can receive `MIDDLEBIRD_SIGN_PASSWORD` through a secret store.
