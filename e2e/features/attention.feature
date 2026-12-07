@agents @attention
Feature: Attention shows what needs the user
  Every new message meets the attention filter first, and what a rule
  skips no model reads. The attention agent reviews the rest, one
  conversation's new messages at a time, and decides with tools: it
  makes an attention per ask, adds what continues one, and closes one
  that the user's reply settles. Every message ends with its review:
  skipped by a rule, linked to an attention, or why it needs nothing.

  Background:
    Given the attention agent is on

  Scenario Outline: A question on <network> becomes a reply attention
    Given the model makes a reply attention for Ann Example: "Ann asks for the contract by Friday."
    When Ann Example writes on <network>: "Can you send the contract by Friday?"
    And 4 minutes pass
    Then the model was asked by attention about Ann Example, given "Can you send the contract by Friday?"
    And Attention shows a reply attention for Ann Example saying "Ann asks for the contract by Friday."
    And the review of Ann Example's message "Can you send the contract by Friday?" is linked

    Examples:
      | network    |
      | whatsapp   |
      | telegram   |
      | linkedin   |
      | messenger  |
      | imessage   |
      | gmail:work |

  Scenario: An ask on two networks is one attention
    # Her contact card is what ties her number to her address.
    Given Ann Example has the email address ann@example.example
    And Ann Example is in my Google contacts
    And Ann Example wrote on gmail:work about "Contract" 2 days ago: "Here is the draft."
    And the model makes a reply attention for Ann Example: "Ann asks for the contract, on WhatsApp and by email."
    And the model adds Ann Example's next messages to the attention
    When Ann Example writes on whatsapp: "Did you see my email?"
    And Ann Example writes on gmail:work about "Contract": "Please send the contract."
    And 4 minutes pass
    Then the model was asked by attention about Ann Example, given "Please send the contract."
    And Attention shows one attention for Ann Example, on whatsapp and gmail:work
    And the review of Ann Example's message "Here is the draft." is linked

  Scenario: An ask for action becomes an act attention
    Given the model makes an act attention for Bob Demo: "Bob needs the signed invoice back."
    When Bob Demo writes on gmail:work about "Invoice": "Please sign and send it back."
    And 4 minutes pass
    Then Attention shows an act attention for Bob Demo saying "Bob needs the signed invoice back."

  Scenario: Group talk that is not for me is skipped without the model
    When Bob Demo writes to the group "Book club" on whatsapp: "Dune it is."
    And 4 minutes pass
    Then the review of Bob Demo's message "Dune it is." is skipped: "Group and channel talk not for me"
    And the model was not asked

  Scenario: A newsletter needs nothing, and then a rule skips it
    Given Acme News is an automated sender
    And the model finds Acme News's messages need nothing: "A weekly newsletter."
    When Acme News writes on gmail:work about "This week at Acme": "Our news this week."
    And 4 minutes pass
    Then the review of Acme News's message "Our news this week." is no attention: "A weekly newsletter."
    When I add the filter rule "Acme newsletter" that skips messages from Acme News
    And Acme News writes on gmail:work about "Next week at Acme": "More news."
    And 4 minutes pass
    Then the review of Acme News's message "More news." is skipped: "Acme newsletter"
    And Attention shows no attention for Acme News

  Scenario: My reply settles the attention, so the agent closes it
    Given the model makes a reply attention for Ann Example: "Ann asks about the report."
    And the model closes the attention when I reply to Ann Example: "I said the report is on its way."
    When Ann Example writes on telegram: "Is the report ready?"
    And 4 minutes pass
    Then Attention shows a reply attention for Ann Example saying "Ann asks about the report."
    When I reply to Ann Example on telegram: "Yes, sending it now."
    And 4 minutes pass
    Then Attention shows no attention for Ann Example
    And Ann Example's attention is done: "I said the report is on its way."

  Scenario: A message sent back to the agent is reviewed again
    Given the model finds Ann Example's messages need nothing: "Ann only says thanks."
    When Ann Example writes on whatsapp: "Thanks for the gift!"
    And 4 minutes pass
    Then the review of Ann Example's message "Thanks for the gift!" is no attention: "Ann only says thanks."
    Given the model makes an info attention for Ann Example: "Ann thanks you for the gift."
    When I send Ann Example's message "Thanks for the gift!" back to the attention agent
    And 4 minutes pass
    Then Attention shows an info attention for Ann Example saying "Ann thanks you for the gift."
    And the review of Ann Example's message "Thanks for the gift!" is linked

  Scenario: Review now runs the paused agent
    Given the model makes a reply attention for Ann Example: "Ann asks about the report."
    When I pause the attention agent
    And Ann Example writes on telegram: "Is the report ready?"
    And 4 minutes pass
    Then the review of Ann Example's message "Is the report ready?" is waiting
    And the model was not asked
    When I run the attention agent
    Then Attention shows a reply attention for Ann Example saying "Ann asks about the report."

  Scenario Outline: The model <fails>, so the review is <state>
    Given the model <fails> when attention asks
    When Ann Example writes on telegram: "Is the report ready?"
    And 4 minutes pass
    Then the review of Ann Example's message "Is the report ready?" is <state>
    And Attention shows no attention for Ann Example

    Examples:
      | fails                | state   |
      | is overloaded        | waiting |
      | refuses              | failed  |
      | runs out of tokens   | failed  |
      | answers invalid JSON | failed  |
