@agents
Feature: The assistant drafts replies, tasks and events when the user asks
  The assistant answers at once and saves nothing: it writes the reply in
  the composer or the task or event in its editor, and the user sends the
  reply or saves the task or event. The model gets the conversation and
  looks up what else bears on it with Middlebird's tools: the calendar on a day
  someone proposes, the open tasks about the person.

  Background:
    Given the assistant is on

  Scenario: The assistant drafts a reply, which is not sent
    Given Ann Example wrote on whatsapp 1 hour ago: "Can we meet on Friday?"
    And the model drafts the reply "Friday works, see you at 10." to Ann Example
    When I ask for a reply to Ann Example on whatsapp
    Then the draft says "Friday works, see you at 10."
    And the model was asked by assistant about Ann Example, given "Can we meet on Friday?"
    And nothing was sent

  Scenario: The assistant reads the calendar on the day someone proposes
    Given Ann Example wrote on whatsapp 1 hour ago: "Can we meet on Friday?"
    And my calendar has "Team standup" at 2026-10-30T14:00
    And the model reads my calendar on 2026-10-30, then drafts the reply "Friday works after my standup, say 15:30?" to Ann Example
    When I ask for a reply to Ann Example on whatsapp
    Then the draft says "Friday works after my standup, say 15:30?"
    And the assistant looked up "Team standup"
    And nothing was sent

  Scenario: The assistant looks up the open tasks, then drafts a task, which the user saves
    Given my tasks have "Call Ann Example about the lease"
    And Ann Example wrote on gmail:work 1 hour ago: "Please send the signed contract by Friday."
    And the model looks for my open tasks about Ann Example, then drafts the task "Send the signed contract to Ann" due 2026-10-31
    When I ask for a task from Ann Example on gmail:work
    Then the draft is titled "Send the signed contract to Ann"
    And the drafted task comes from my conversation with Ann Example on gmail:work
    And the model was asked by assistant about Ann Example
    And the assistant looked up "Call Ann Example about the lease"
    When I save the drafted task
    Then that works
    And Google Tasks was told to create "Send the signed contract to Ann"
    And the task "Send the signed contract to Ann" is due 2026-10-31

  Scenario: The assistant rewrites a saved task in a chat, and saves nothing
    Given my tasks have "Call Ann about the lease"
    And the model rewrites the task as "Call Ann Example about the lease renewal" when I ask "Name her and say what for", replying "Named Ann and the renewal."
    When I ask the assistant about the task "Call Ann about the lease": "Name her and say what for"
    Then the draft is titled "Call Ann Example about the lease renewal"
    And the agent replies "Named Ann and the renewal."
    And gtasks:work was told nothing
    And the chat about the task "Call Ann about the lease" has 1 ask

  Scenario: The assistant rewrites an event in a chat, and saves nothing
    Given my calendar has "Team standup" at 2026-10-30T14:00
    And the model rewrites the event as "Team standup and demo" when I ask "Add the demo", replying "Added the demo."
    When I ask the assistant about the event "Team standup": "Add the demo"
    Then the draft is titled "Team standup and demo"
    And the agent replies "Added the demo."
    And gcal:work was told nothing
    And the chat about the event "Team standup" has 1 ask

  Scenario: The assistant writes a new task the user describes, and saves nothing
    Given my tasks have "Pay the electricity bill"
    And the model rewrites the task as "Renew the passport before the Lisbon trip" when I ask "passport runs out, renew before Lisbon", replying "Wrote it from what you said."
    When I ask the assistant for a new task: "passport runs out, renew before Lisbon"
    Then the draft is titled "Renew the passport before the Lisbon trip"
    And the agent replies "Wrote it from what you said."
    And gtasks:work was told nothing

  Scenario: A change the assistant wants beyond the task waits for the user
    Given my tasks have "Pay the electricity bill"
    And the model wants to complete the task when I ask "I paid it"
    When I ask the assistant about the task "Pay the electricity bill": "I paid it"
    Then the agent replies "It is done once you run it."
    And the agent holds a call of todo_complete_task
    And gtasks:work was told nothing
    When I run the held call
    Then Google Tasks was told to complete "Pay the electricity bill"
    And my completed tasks are "Pay the electricity bill"
    When I run the held call
    Then that fails with "already answered"

  Scenario: A skipped call does not run
    Given my tasks have "Pay the electricity bill"
    And the model wants to complete the task when I ask "I paid it"
    When I ask the assistant about the task "Pay the electricity bill": "I paid it"
    And I skip the held call
    Then gtasks:work was told nothing
    And my open tasks are "Pay the electricity bill"

  Scenario Outline: The model <fails>, so the draft fails
    Given Ann Example wrote on telegram 1 hour ago: "Are you coming?"
    And the model <fails> when assistant asks
    When I ask for a reply to Ann Example on telegram
    Then that fails with "<error>"
    And nothing was sent

    Examples:
      | fails                | error                    |
      | is overloaded        | overloaded               |
      | rejects the key      | rejected the key         |
      | refuses              | declined this case       |
      | runs out of tokens   | exceeded                 |
