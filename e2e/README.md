# End-to-end features

User stories in Gherkin (`features/*.feature`) run against the real Middlebird binary in a simulated world: `middlebird serve --sim <world.yaml>`. Every scenario gets its own process, Middlebird home and world, and drives Middlebird only through its public surfaces (the REST API at `/v1`, as described by `/v1/openapi.json`) plus the simulation's control API (`/sim/v1`). Nothing reaches the network, the Keychain or the user's data.

```bash
make e2e                 # every feature (about 80 s)
make e2e TAGS=@inbox     # by tag: @inbox @groups @tasks @calendar @contacts @faults
make sim                 # Middlebird on worlds/demo.yaml, to look around
```

`make e2e` is `MIDDLEBIRD_E2E=1 go test ./e2e`; without `MIDDLEBIRD_E2E` the suite skips, so `make test` stays fast. godog flags go after `-args` in pflag form: `go test ./e2e -args --godog.format=progress --godog.tags='@tasks && ~@quarantine'`. Scenarios run in parallel (one per CPU) in random order; `@quarantine` ones are left out. `MIDDLEBIRD_E2E_JUNIT=<file>` also writes a JUnit report (CI does).

A failed scenario keeps `world.yaml`, `middlebird.log`, `outbox.json` (what Middlebird did to the networks) under `out/<scenario>-…/`.

## What is simulated, and where

The rule is to simulate at the narrowest interface Middlebird already owns, so everything above it is the production code:

| Port | Simulation |
|---|---|
| WhatsApp, Telegram, LinkedIn, Messenger, iMessage | `sim.Chat`, a connector under the network's ID that plugs into the inbox like the live one and copies its capabilities (`ChatConfig`): what it can mark read, unread or archive, and what Middlebird keeps itself. |
| Gmail, Google Tasks, Google Calendar, Google Contacts | The real connectors, each with an in-memory fake of its Google API (`connectors/<id>/fake.go`, the same fakes their unit tests use), one Google account per `me.gmail` alias. |
| Embeddings | `messaging.HashEmbedder` (no Ollama). |
| Time | A manual process clock: time moves only when a step lets it (`Settle`). |
| Secrets | In memory; the Google accounts are logged in with made-up tokens. |
| Apple Reminders, Calendar, Contacts | Not simulated (they read macOS itself); they run switched off. |

Any other connector that would reach the outside world makes `--sim` refuse to start. The process makes no requests beyond loopback, refuses a Middlebird home that is not empty or is `~/.middlebird`, and marks its home so live commands refuse it.

## Writing a scenario

A scenario reads as world, then actions, then outcomes. `Given` steps describe the world before Middlebird starts; the first `When` or `Then` starts it and lets 10 simulated seconds pass (indexing and linking). An arriving message lets a minute pass (Gmail polls every 45 s); `N minutes pass` moves time on and waits until Middlebird is quiet: every timer that fired has been taken up (at most 250 ms of real time each) and Middlebird's state stays unchanged for 60 ms.

People are named in full (`Ann Example`); their key is the slug of the name (`ann-example`), so `Ann Example` and `Ann Example Jr` are two people. A person gets the phone number or email address a network needs, derived from the name unless a step gives one. Networks are `whatsapp`, `telegram`, `linkedin`, `messenger`, `imessage` and Gmail accounts `gmail:<alias>` (`gmail` alone is the first alias the scenario named); Google Tasks, Calendar and Contacts use the user's first Google account (`work` unless a step names a Gmail account first). Wherever a step names a person on a network it can name a group instead: `the group "Book club"`. Fault targets are networks or `gmail:`, `gtasks:`, `gcal:`, `gcontacts:` accounts.

Every outcome is exact (a whole text, an exact set), and a negative passes only when its lookup found nothing: a failed call or a broken lookup fails it rather than passing it. An action whose failure no `that fails with "…"` step checks fails the scenario, as does an `ok: false` from the API.

The steps:

| Kind | Steps |
|---|---|
| World | `Ann Example has the phone number +12025550160` · `… has the email address …` · `… works at Acme OÜ` · `the user is on whatsapp only` · `Ann Example wrote on whatsapp 2 hours ago: "…"` · `I wrote to Ann Example on telegram 1 day ago: "…"` · `Ann Example wrote on gmail:work about "Subject" 2 days ago: "…"` · `Ann Example wrote to the group "Book club" on whatsapp 1 day ago: "…"` · `I read my conversation with Ann Example on telegram` · `I archived my conversation with …` |
| Tasks, calendar, contacts | `my tasks have "…" due 2026-11-02` · `my "Work" list has "…"` · `my tasks have "…" done` · `my calendar has "…" at 2026-10-30T10:00 with Ann Example` · `Ann Example is in my Google contacts` |
| Arrivals and time | `Ann Example writes on whatsapp: "…"` · `… writes to the group "…" on telegram: "…"` · `… writes on gmail:work about "…": "…"` · `4 minutes pass` |
| Actions | `I reply to Ann Example on whatsapp: "…"` · `I reply to the group "…" on whatsapp: "…"` · `I mark my conversation with Ann Example on telegram as read` · `I archive …` · `I unarchive …` · `I add the task "…" to "Work" due …` · `I complete the task "…"` · `I reopen …` · `I delete the task "…"` · `I schedule "…" at 2026-11-03T14:00 with Bob Demo` · `I move "…" to …` · `I cancel the event "…"` |
| Faults | `whatsapp fails to send` · `gmail:work fails to sync` · `gtasks:work fails to update 2 times` · `… because it is unavailable` / `it is rate limited` / `the login was revoked` / `the scope is missing` / `the history expired` (Google only; plain is unreachable) · `gmail:work works again` |
| Outcomes on the networks | `whatsapp delivered to Ann Example: "…"` · `… delivered to the group "…": "…"` · `nothing was sent` · `telegram was told to read my conversation with Ann Example` · `… was not told to archive …` · `imessage was told nothing` · `Google Tasks was told to complete "…"` (also `create`, `update`, `reopen`, `delete`) |
| Outcomes in Middlebird | `my conversation with Ann Example on whatsapp ends with my message "…"` · `… ends with Ann Example's message "…"` · `… is unread` / `read` / `archived` / `in the inbox` · `the gmail:work account is ok` (or `error`, `auth_error`, `not_logged_in`) · `the messenger account says unread is kept in Middlebird only` (or `made on the network`) · `that works` · `that fails with "…"` · `my open tasks are "A" and "B"` · `the task "…" is due …` · `… is in "Work"` · `my calendar shows "…" at …` · `my calendar does not show "…"` · `"…" invites Ann Example` · `my contact Ann Example has a Google Contacts card` · `… has a whatsapp handle` · `my contact Ann Example is at Acme OÜ` · `Ann Example and Ann Example Jr are different contacts` |

Steps live in `steps_world.go`, `steps_inbox.go` and `steps_apps.go`; add a step only when a feature needs it, worded as the user would say it. `TestSteps` (part of `make test`) fails on a step no feature uses. A capability that differs by network belongs in one outline over all six sources (see `inbox_state.feature`, `inbox_reply.feature`), with the difference as a column, not in a scenario per network.

## The world and the control API

A world file (`internal/sim.World`, see `worlds/demo.yaml`) is the outside world at boot: `now`, `timezone`, `me` (name, phone, `gmail` aliases, `networks`), `people`, `conversations` (direct or group, with messages at relative times such as `-2h`), `tasks` and `events`. Loading checks that every person can be reached on their conversation's network.

The Google fakes share `internal/google/googlefake`: one fault hook and one write hook, the same error kinds the live classifiers know (`Unavailable`, `RateLimited`, `AuthRevoked`, `ScopeMissing`, `NotFound`), and `Ops`, which maps every fake method to `sync`, `send` or `update`.

`/sim/v1/` (loopback only) drives a running simulation: `GET token` (a bearer token for `/v1`), `POST inbound` (a message arrives), `GET`/`POST faults` (`{"target", "op", "kind", "count"}`, checked), `DELETE faults?target=…` (all faults without a target), `GET clock`, `POST settle` (`{"advance": "90s"}` or `{"to": RFC 3339}`, not in the past), and `GET outbox`.
