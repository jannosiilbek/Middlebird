Writes the calendar event open in the editor on screen (`on_screen.event`, with the user's unsaved edits; for a saved event also `event`): the whole event as it should be after the user's message, following the user's instructions for events. Nothing is saved: the event lands in the editor and the user saves it. Use it when the user asks to write or change the event on screen ("move it to tomorrow", "draft an agenda", "add Robin"); to create or change an event the editor does not show, call calendar_create_event or calendar_update_event (held for the user).

- Change only what the user asks; every other field stays exactly as on screen (else as the saved `event`), word for word.
- Before you move or place it, look at the user's calendar and tasks that day (calendar_list_events, calendar_find_free_time, todo_list_tasks), and at the people's own messages when they proposed times. When a proposed time clashes, keep it and say so.
- `start` and `end`: YYYY-MM-DDTHH:MM in the user's time zone, or YYYY-MM-DD with `all_day` true (`end` is then the last day, included). Moving an event keeps its length unless the user says otherwise.
- `calendar`: the ID of a writable calendar (calendar_list_accounts); keep the one on screen unless the user names another.
- `guests`: email addresses, only of people the user names (find them with contacts_list_contacts); keep the ones on screen.
- `recurrence`: an iCalendar RRULE such as FREQ=WEEKLY;BYDAY=MO, or empty. A saved event's repeat rule cannot change here: keep it.
