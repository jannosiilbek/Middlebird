@calendar
Feature: The calendar lives in the user's calendar app
  Middlebird reads the user's Google Calendar and writes every change back to
  Google, which invites the guests.

  Background:
    Given my calendar has "Team standup" at 2026-10-30T10:00
    And my calendar has "Lunch with Ann" at 2026-10-31T12:00 with Ann Example

  Scenario: Middlebird shows the events the user already has
    Then my calendar shows "Team standup" at 2026-10-30T10:00
    And my calendar shows "Lunch with Ann" at 2026-10-31T12:00
    And "Lunch with Ann" invites Ann Example

  Scenario: A new event with a guest goes to Google Calendar
    When I schedule "Contract review" at 2026-11-03T14:00 with Bob Demo
    Then Google Calendar was told to create "Contract review"
    And my calendar shows "Contract review" at 2026-11-03T14:00
    And "Contract review" invites Bob Demo

  Scenario: Moving an event keeps its guests
    When I move "Lunch with Ann" to 2026-10-31T13:00
    Then Google Calendar was told to update "Lunch with Ann"
    And my calendar shows "Lunch with Ann" at 2026-10-31T13:00
    And "Lunch with Ann" invites Ann Example

  Scenario: Cancelling an event
    When I cancel the event "Lunch with Ann"
    Then Google Calendar was told to delete "Lunch with Ann"
    And my calendar does not show "Lunch with Ann"

  Scenario: Google Calendar cannot take a change, so nothing changes
    Given gcal:work fails to update
    When I move "Team standup" to 2026-10-30T11:00
    Then that fails with "unreachable"
    And gcal:work was told nothing
    And my calendar shows "Team standup" at 2026-10-30T10:00
