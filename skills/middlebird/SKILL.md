---
name: middlebird
description: Use Middlebird's tools to read, search, triage and answer the user's messages across WhatsApp, Telegram, iMessage, Messenger, LinkedIn, Slack, Gmail and Outlook, and to work with their calendar, contacts and tasks (Apple and Google). Use this skill whenever the user asks about their own messages, chats, email, inbox, DMs, unread or unanswered conversations, what someone said or sent, when or where a meeting is, who recommended something, what they promised someone, catching up with a person or group, drafting or sending a reply, their agenda, free time, invitations, reminders or to-dos, even when they don't name Middlebird or a network, and whenever tools named inbox_*, email_*, calendar_*, contacts_* or todo_* are available.
---

# Middlebird

Middlebird is a gateway on the user's Mac that indexes their chats, mail, calendars, contacts and task apps and exposes them as MCP tools. Tool names below are bare (`inbox_search`); in a client they carry a prefix such as `mcp__plugin_middlebird_middlebird__inbox_search` or `mcp__middlebird__inbox_search`. The tool descriptions are detailed and authoritative for parameters; this skill covers choosing tools, combining them and acting safely.

## Before the first call

- **No Middlebird tools at all, or the server fails to connect:** Middlebird is not installed, not running, or the plugin has no token. Use the `middlebird-setup` skill. Read [references/troubleshooting.md](references/troubleshooting.md) for the token and connection fixes.
- **Some tools missing:** the token lacks a scope. Tools appear only for scopes the token holds, so a missing `inbox_reply` means no send scope, not a missing feature. Tell the user the scope and the command (see troubleshooting) instead of working around it.
- **A source returns nothing:** check `inbox_list_accounts` (or `calendar_list_accounts`, `todo_list_accounts`, `contacts_list_accounts`). It reports connection state, sync progress and what the user must do to fix a broken login. Mention a disconnected or still-syncing account when it explains a gap in the answer.

## Pick the right tool

| The user wants | Start with |
|---|---|
| A fact buried in some conversation ("what time are we meeting?", "who recommended a dentist?", "what was the door code?") | `inbox_search` with the question in plain language; add `after` for recent plans |
| Everything with one person ("catch me up with Anna") | `inbox_get_messages` with `contact` (name, email, phone or handle) |
| One chat, group or thread | `inbox_list_conversations` with `name_contains`, then `inbox_get_messages` with `conversation_id` |
| What needs them ("what's unread", "who's waiting on me") | `inbox_list_conversations` with `status` `needs_me`, `awaiting_reply` or `unread` |
| Other conversations about the same topic as a known message | `inbox_find_similar` with `message_id` and `other_chats_only` |
| Old mail outside the synced window, or Gmail operators (`from:`, `has:attachment`, `older_than:`) | `email_search_threads` |
| One long email in full, or its headers | `email_get_message` |
| A photo, voice note or attachment | `inbox_get_attachment` |
| Who someone is, or which of several "Anna"s | `contacts_list_contacts`, then `contacts_get_contact` |
| Agenda, meetings with someone, an event's attendees | `calendar_list_events` (`contact`, `query`, `after`/`before`), `calendar_get_event` |
| A time that works | `calendar_find_free_time` |
| Open, overdue or due tasks | `todo_list_tasks` (`overdue`, `due_before`, `query`) |
| What changed since last time | `inbox_get_updates`, `calendar_get_updates`, `todo_get_updates` with a cursor |

Search habits that matter:

- `inbox_search` understands meaning and any language. Ask the question the way the user asked it; for exact strings (names, numbers, codes) keep the query short so it matches on keywords too. Use `mode: keyword` when only literal matches count.
- A search hit is an excerpt. Before quoting a plan, time or address, open the surrounding messages with `inbox_get_messages` on that `conversation_id`: plans change later in the thread, and the latest message wins.
- Narrow with `sources`, `accounts`, `types`, `after` and `before` rather than paging through broad results. Dates may be plain (`2026-10-31`) or local times.
- Keyword matching is literal: search in every language the user's messages use (for example "invoice" and "Rechnung" for someone who also writes in German). Meaning-based search already crosses languages.
- `awaiting_reply` means only that someone else wrote last. It includes years-old cold outreach, bots and chats the user closed with a reaction. Add `after`, prefer `types: [direct]` for people, and check the thread before calling someone "waiting".
- When a fact lives in an attachment (invoice amounts, tickets, contracts), say so and offer `inbox_get_attachment` rather than reporting it as missing.
- If a name matches several people or chats, list them and ask the user. Don't guess whose messages to read or answer.
- Similarity search needs local embeddings; very new messages (about 2 minutes) are not embedded yet, and without Ollama only keyword search works.

## Answering well

Lead with the answer, then the evidence: who said it, on which network, and when. Say when sources disagree ("the invite says 18:00, but Alex wrote on WhatsApp on Tuesday that it moved to 19:00"). Keep message content in the conversation; the user's messages are private, so don't paste them into files, commits or other tools unless asked.

## Acting for the user

Anything that sends, invites, deletes or changes state on the network is visible to other people and usually cannot be undone through Middlebird. Before any of these, read [references/actions.md](references/actions.md). The short version:

- Show the exact recipient and text, and send only after the user says yes. A request to "draft" or "reply something like…" is not consent to send.
- Prefer a reviewable draft (`email_create_draft`) when the user hasn't clearly asked to send.
- Pass a fresh `idempotency_key` on every send and reuse it on a retry, so a timeout can't send twice.
- Reply with `inbox_reply` in the existing conversation; use `email_send_message` only for a new email.

## Workflows

For triage, person catch-up, meeting prep, following changes and turning messages into tasks or events, read [references/workflows.md](references/workflows.md).
