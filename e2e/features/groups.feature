@inbox @groups
Feature: Group chats
  Middlebird shows group chats with who said what, and answers in the group.
  LinkedIn has no group chats Middlebird reads, and email threads are not
  groups.

  Scenario Outline: A message in a <network> group arrives with its sender
    Given Ann Example wrote to the group "Book club" on <network> 1 day ago: "Next book?"
    And Bob Demo wrote to the group "Book club" on <network> 1 day ago: "Dune!"
    When Ann Example writes to the group "Book club" on <network>: "Dune it is."
    Then my conversation with the group "Book club" on <network> ends with Ann Example's message "Dune it is."
    And my conversation with the group "Book club" on <network> is unread

    Examples:
      | network   |
      | whatsapp  |
      | telegram  |
      | messenger |
      | imessage  |

  Scenario Outline: A reply in a <network> group goes to the group
    Given Ann Example wrote to the group "Book club" on <network> 1 day ago: "Next book?"
    When I reply to the group "Book club" on <network>: "See you Thursday."
    Then that works
    And <network> delivered to the group "Book club": "See you Thursday."
    And my conversation with the group "Book club" on <network> ends with my message "See you Thursday."

    Examples:
      | network   |
      | whatsapp  |
      | telegram  |
      | messenger |
      | imessage  |
