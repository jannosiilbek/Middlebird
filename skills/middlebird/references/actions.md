# Acting for the user

## Confirm first

Before a call in the table below, show the user:

- the account it goes out from (for example `gmail:work` or WhatsApp),
- the recipients or conversation, by name and handle,
- the exact text, subject and any attachments,

and wait for a clear yes. If they edit the text, show the new version again.

| Effect | Tools |
|---|---|
| Sends a message others will see | `inbox_reply`, `email_send_message`, `email_send_draft`, `email_unsubscribe` (may email the sender) |
| Notifies other people | `calendar_create_event` or `calendar_update_event` with attendees, times or `response`; `calendar_delete_event` on an event with guests |
| Deletes for good | `email_delete_draft`, `todo_delete_task`, `calendar_delete_event` |
| Changes many items at once | `inbox_update_conversations`, `email_update_messages` with several IDs, `email_apply_label_plan` |

Low-risk changes such as marking a conversation read, starring, or creating a task or event with no guests can follow directly from a clear instruction. Still say afterwards what changed.

## Sending

- Chat replies reach the whole group, so check who is in it before replying there.
- **Drafts** can also be replies (`reply_to_message_id`). The user sends them from their mail app, or approves and you call `email_send_draft`. Outlook has no draft tool.
- **Idempotency.** Use a new UUID per distinct send, reply or draft, and the same key with the same input on a retry. Event and task creation have no key: after an uncertain failure, list events or tasks to check before creating again.
- **Write in the user's voice.** Match the language and tone of the conversation and keep chat replies short. Don't add signatures to chats; Gmail adds the user's own signature by default.

## Bulk changes

Show the user the full list of affected items before archiving, labeling or marking many at once. For labeling by Gmail query, the preview returns the exact messages; apply only after the user approves that list ([details](../../../docs/inbox-events.md#drafts-and-bulk-labeling)). For a recurring event, ask before changing the whole series.
