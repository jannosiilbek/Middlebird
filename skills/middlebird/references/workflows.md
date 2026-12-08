# Workflows

Recipes for requests that need several tools. Adapt them to the tools the token actually exposes; skip a step whose tool is missing and say what was left out.

## Triage: "what needs me?"

1. `inbox_list_conversations` with `status: needs_me` (add `after` for "today" or "this week", `limit` 30 to 50).
2. Group the results: people awaiting a reply first (direct chats before groups), then unread that is only informational. Drop obvious automated mail unless the user asked for it.
3. For each one worth acting on, give who, network, how long they've been waiting and a one-line gist. Read the thread with `inbox_get_messages` only where the last message alone is unclear.
4. Offer next steps: draft replies, mark read (`inbox_update_conversations`), or turn items into tasks. Don't mark anything read without being asked, since that changes what the user sees on their phone.

For a "morning brief", add today's agenda (`calendar_list_events` with `after` today and `before` tomorrow), new invitations (events whose `my_response` is `needs_action`) and overdue or due-today tasks (`todo_list_tasks` with `due_before` tomorrow).

## Catch up with a person

1. Resolve the person: `contacts_list_contacts` with the name. With several matches, ask which one; with one, use its contact ID (`p_…`).
2. `inbox_get_messages` with `contact` and `after` (for example the last 30 days). Add `include_groups: true` only if the user wants group chatter too.
3. Optionally `calendar_list_events` with `contact` for past and upcoming meetings, and `todo_list_tasks` with `query` for open commitments.
4. Summarize: open questions, promises either side made, plans and dates, and anything awaiting the user's reply.

## "When / where are we meeting?"

1. `inbox_search` with the question and a recent `after`. Also check `calendar_list_events` with `query` or `contact`.
2. Open the best hit's conversation (`inbox_get_messages`) and read forward from it. Later messages often move the time or place.
3. Answer with the latest agreed time and place and its source, and flag anything unconfirmed or conflicting.

## Meeting prep

1. `calendar_get_event` for attendees, description and link.
2. For each attendee with a `contact_id`, check recent threads (`inbox_get_messages` with `contact`, a short window).
3. `inbox_search` for the meeting topic to surface related discussion and documents; `inbox_get_attachment` for a file they need.
4. Produce a short brief: purpose, who's coming and recent context with each, open items.

## Schedule from a conversation

1. Read the thread for the proposed times and who's involved.
2. `calendar_find_free_time` over the relevant window (it knows only the user's own calendars).
3. Propose slots to the user, and after confirmation either reply with them (`inbox_reply`) or create the event (`calendar_create_event`). Add attendees only if the user asks.

## Messages to tasks

When a message contains a commitment ("send the deck by Friday"), offer `todo_create_task` with the title, due date and `from` set to the message, so the task links back to it. Check `todo_list_accounts` first if the user names a list.

## Follow changes

To check what's new since a point in time, call `inbox_get_updates` once with `since` (and `sources` or `accounts` filters), then keep the returned cursor and pass it with the same filters next time; call again right away while `has_more` is true. The same pattern works for `calendar_get_updates` and `todo_get_updates`. In Claude Code, the user can run this on a schedule with `/loop`, for example `/loop 15m check Middlebird for new messages from Kristi and tell me if plans changed`. Report only what changed, not the whole history.

## Clean up email

- Find candidates with `inbox_list_conversations` (`email: primary`, `labels`, `status`) or `email_search_threads` for Gmail queries.
- Archive, star or label with `email_update_messages` after the user agrees to the list. For labeling by query, use the preview and apply flow in [actions.md](actions.md).
- `email_unsubscribe` acts on one message's List-Unsubscribe header; do it only when asked, and pass on the URL when the sender only offers a web page.
