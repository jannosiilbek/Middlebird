# Connect an account

Start with one channel. Complete its login on the Mac that runs Middlebird, then create a client token with the corresponding read scope.

| Channel | Setup | Read scope |
| --- | --- | --- |
| WhatsApp | Stop Middlebird before pairing. Run `middlebird whatsapp link`, scan the QR code under **Linked devices**, then start the service. [WhatsApp details](connectors/whatsapp.md) | `whatsapp:read` |
| Telegram | Create a desktop app at [my.telegram.org](https://my.telegram.org). Run `middlebird telegram setup` with its API ID and hash, then `middlebird telegram login`. Scan the QR code in Telegram under **Settings → Devices**. | `telegram:read` |
| iMessage and SMS | Sign in to Messages on the Mac. In **System Settings → Privacy & Security → Full Disk Access**, add the signed `bin/middlebird` executable. The running connector retries every 30 seconds. Sending also requires Automation permission for Messages. | `imessage:read` |
| Gmail | Enable the Gmail API in your Google Cloud project and download a **Desktop app** OAuth client. Run `middlebird gmail setup /path/to/client.json`, then `middlebird gmail login --alias personal`. Repeat login with a different alias for another mailbox. | `gmail:read` |
| Outlook | Connect a Microsoft-hosted mailbox through delegated Microsoft Graph access. Repeat login for each personal or work account. [Outlook setup](#outlook) | `outlook:read` |
| Slack | Create a Slack app using the supplied manifest. Authorize each workspace and select conversation IDs. Workspace approval may be required. [Slack setup](connectors/slack.md) | `slack:read` |
| Messenger | Run `middlebird messenger login` and follow the local prompts for your own account. [Messenger setup and history limitations](connectors/messenger.md) | `messenger:read` |
| LinkedIn | Run `middlebird linkedin login` on the Mac and follow the local prompts for your own signed-in browser session. Check with `middlebird linkedin status`. | `linkedin:read` |

WhatsApp, Messenger and LinkedIn use unofficial clients. Platform changes can interrupt these connections or lead to account restrictions. Complete pairing and credential entry locally. Keep session details out of chat.

A provider scope such as `gmail:read` can expose multiple connected accounts of that provider. An account filter narrows a query. Grant only the provider scopes that client needs. An `inbox:send` token can send real messages across channels; a scope such as `whatsapp:send` limits sending to that provider.

## Outlook

Register a public-client app in Microsoft Entra. Choose the supported account types you want to connect. For both personal Outlook.com and work or school mailboxes, choose the option that supports accounts in any organizational directory and personal Microsoft accounts. Under **Authentication**, enable **Allow public client flows**. The device login uses the application (client) ID. An organization can restrict app consent or device login. [Microsoft device login guide](https://learn.microsoft.com/en-us/entra/identity-platform/v2-oauth2-device-code)

```sh
middlebird outlook setup YOUR_APPLICATION_CLIENT_ID
middlebird outlook login --alias personal
middlebird outlook login --alias work --write --send
middlebird outlook status
middlebird service restart
```

Complete each device login yourself in Microsoft's browser prompt and check which account is signing in. The default authority is `common`. Use `setup CLIENT_ID --tenant TENANT_ID` for a single organization. Local aliases stay bound to the original Microsoft identity. Login requests delegated `User.Read`, `Mail.Read` and `offline_access`. Add `--write` for `Mail.ReadWrite` and `--send` for `Mail.Send`. Repeat login with the desired flags and restart after changing access.

| Agent action | Middlebird tool | Access |
| --- | --- | --- |
| Read or search indexed conversations | `inbox_search`, `inbox_get_messages` | `outlook:read` or `inbox:read` |
| Mark a message or indexed thread read or unread | `email_update_messages` | `outlook:write` and login with `--write` |
| Send a new plain-text email | `email_send_message` | `outlook:send` and login with `--send` |
| Reply to an incoming message | `inbox_reply` | `outlook:send` or `inbox:send`, and login with `--send` |

For Outlook compose, set `account` to the full ID, for example `outlook:work`. With Gmail, an omitted account, a bare alias or an email address keeps its existing meaning. For a read-state change, pass `ids` from one provider and set `read` to true or false. An Outlook message ID updates one message. A thread ID updates the indexed members of that thread. Use one Outlook mailbox per update call. Existing `email:send` and `email:write` grants cover Gmail. Outlook requires the corresponding Outlook scope. A provider read token covers all configured Outlook aliases. A shared `inbox:read` token can read newly connected accounts. For Outlook replies, check `email.reply_to` in `inbox_get_messages`. Graph replies to those addresses, which can include several recipients. When the field is absent, it replies to the sender. Compose requires an idempotency key. A successful send or reply means Graph accepted the request. If submission is uncertain, check Sent Items before sending again. [Microsoft sendMail response](https://learn.microsoft.com/en-us/graph/api/user-sendmail?view=graph-rest-1.0)

Middlebird follows Inbox and Sent Items on a 45-second polling interval when caught up. New eligible Inbox arrivals feed the existing `message.created` subscriptions after local commit. A delayed change can still trigger once. An unseen message received after the baseline began and later moved into Inbox from an untracked folder can also trigger: the Inbox delta cannot distinguish that move from a delayed arrival. The first sync and recovery after an expired cursor index recent mail without emitting historical arrivals. Each folder starts with the last 30 days, subject to Graph's 5,000-message filtered-delta limit. Other folders, attachment downloads, reply-all and archive are outside this connector's coverage. The built-in email similarity space rebuilds once to include Outlook. [Microsoft delta query limits](https://learn.microsoft.com/en-us/graph/delta-query-messages)

To disconnect, stop the service, run `middlebird outlook logout --alias work`, then start it again. Logout removes that mailbox's local grant and indexed mail. Microsoft account or tenant settings control the app's consent at Microsoft.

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
