@faults
Feature: A Google account that cannot be synced
  Middlebird says which account it cannot sync and why, keeps what it has,
  and catches up once the account works again. Every Google source is
  held to it alike, and Google's own errors are handled as Google means
  them: a server error or throttling is waited out, a revoked login
  needs the user, a lost history is read again in full.

  Scenario Outline: <account> cannot be reached, keeps what it has, and catches up
    # Google Contacts syncs every quarter hour, the others within a minute.
    Given Ann Example has the email address ann@example.example
    And Ann Example is in my Google contacts
    And my tasks have "Pay the electricity bill"
    And my calendar has "Team standup" at 2026-10-30T10:00
    And Ann Example wrote on gmail:work about "Invoice" 1 day ago: "Here it is."
    When <account> fails to sync
    And 20 minutes pass
    Then the <account> account is error
    And my open tasks are "Pay the electricity bill"
    And my calendar shows "Team standup" at 2026-10-30T10:00
    And my contact Ann Example has a Google Contacts card
    And my conversation with Ann Example on gmail:work ends with Ann Example's message "Here it is."
    When <account> works again
    And 20 minutes pass
    Then the <account> account is ok

    Examples:
      | account        |
      | gmail:work     |
      | gtasks:work    |
      | gcal:work      |
      | gcontacts:work |

  Scenario: New mail waits until Gmail can be synced again
    Given Ann Example wrote on gmail:work about "Invoice" 1 day ago: "Here it is."
    When gmail:work fails to sync
    And Ann Example writes on gmail:work about "Invoice": "Did you get it?"
    Then my conversation with Ann Example on gmail:work ends with Ann Example's message "Here it is."
    When gmail:work works again
    And 2 minutes pass
    Then my conversation with Ann Example on gmail:work ends with Ann Example's message "Did you get it?"

  Scenario Outline: Gmail <fails> a sync, and Middlebird waits it out
    Given Ann Example wrote on gmail:work about "Invoice" 1 day ago: "Here it is."
    When gmail:work fails to sync because <fails> 1 time
    And Ann Example writes on gmail:work about "Invoice": "Did you get it?"
    And 2 minutes pass
    Then the gmail:work account is ok
    And my conversation with Ann Example on gmail:work ends with Ann Example's message "Did you get it?"

    Examples:
      | fails               |
      | it is unavailable   |
      | it is rate limited  |
      | the history expired |

  Scenario: A revoked Google login needs the user
    Given Ann Example wrote on gmail:work about "Invoice" 1 day ago: "Here it is."
    When gmail:work fails to sync because the login was revoked
    And 2 minutes pass
    Then the gmail:work account is auth_error
    And my conversation with Ann Example on gmail:work ends with Ann Example's message "Here it is."
