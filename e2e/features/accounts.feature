@accounts
Feature: The networks the user is on
  Middlebird runs every network, and says which ones the user is not logged
  in to.

  Scenario: Networks the user is not on are not logged in
    Given the user is on whatsapp only
    Then the whatsapp account is ok
    And the telegram account is auth_error
