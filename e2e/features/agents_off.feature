@agents
Feature: Agents run only when they are on
  A world runs no agent unless it is switched on, so nothing reaches the
  model by itself, and new messages wait for their review.

  Scenario: A message arrives while the attention agent is off
    When Ann Example writes on whatsapp: "Hello?"
    And 10 minutes pass
    Then the model was not asked
    And Attention shows no attention for Ann Example
    And the review of Ann Example's message "Hello?" is waiting
