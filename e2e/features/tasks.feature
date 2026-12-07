@tasks
Feature: Tasks live in the user's task app
  Middlebird reads the user's Google Tasks and writes every change back to
  Google, so the task app and Middlebird always agree.

  Background:
    Given my tasks have "Pay the electricity bill" due 2026-11-02
    And my "Work" list has "Send the contract"
    And my tasks have "Book flights" done

  Scenario: Middlebird shows the tasks the user already has
    Then my open tasks are "Pay the electricity bill" and "Send the contract"
    And my completed tasks are "Book flights"
    And the task "Pay the electricity bill" is due 2026-11-02
    And the task "Send the contract" is in "Work"

  Scenario: A new task goes to Google Tasks
    When I add the task "Renew the passport" due 2026-11-15
    Then Google Tasks was told to create "Renew the passport"
    And the task "Renew the passport" is due 2026-11-15
    And my open tasks are "Pay the electricity bill", "Send the contract" and "Renew the passport"

  Scenario: A task added to a named list lands there
    When I add the task "Review the budget" to "Work"
    Then Google Tasks was told to create "Review the budget"
    And the task "Review the budget" is in "Work"

  Scenario: Completing and reopening a task
    When I complete the task "Send the contract"
    Then Google Tasks was told to complete "Send the contract"
    And my open tasks are "Pay the electricity bill"
    When I reopen the task "Send the contract"
    Then Google Tasks was told to reopen "Send the contract"
    And my open tasks are "Pay the electricity bill" and "Send the contract"

  Scenario: Deleting a task
    When I delete the task "Pay the electricity bill"
    Then Google Tasks was told to delete "Pay the electricity bill"
    And my open tasks are "Send the contract"

  Scenario: Google Tasks cannot take a change, so nothing changes
    Given gtasks:work fails to update
    When I add the task "Renew the passport"
    Then that fails with "unreachable"
    And gtasks:work was told nothing
    And my open tasks are "Pay the electricity bill" and "Send the contract"
