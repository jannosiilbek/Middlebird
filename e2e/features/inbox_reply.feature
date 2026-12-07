@inbox
Feature: Reply from the inbox on every network
  Middlebird answers a conversation on whichever network it is on, through
  that network, and shows the answer in the conversation at once.

  Scenario Outline: Reply to a message on <network>
    Given Ann Example wrote on <network> 2 hours ago: "Can you send me the contract?"
    When I reply to Ann Example on <network>: "Sending it today."
    Then that works
    And <network> delivered to Ann Example: "Sending it today."
    And my conversation with Ann Example on <network> ends with my message "Sending it today."

    Examples:
      | network    |
      | whatsapp   |
      | telegram   |
      | linkedin   |
      | messenger  |
      | imessage   |
      | gmail:work |

  Scenario Outline: A message that arrives on <network> shows as unread
    Given I wrote to Ann Example on <network> 1 day ago: "Lunch tomorrow?"
    When Ann Example writes on <network>: "Yes, at noon."
    Then my conversation with Ann Example on <network> ends with Ann Example's message "Yes, at noon."
    And my conversation with Ann Example on <network> is unread

    Examples:
      | network    |
      | whatsapp   |
      | telegram   |
      | linkedin   |
      | messenger  |
      | imessage   |
      | gmail:work |

  Scenario Outline: A reply that <network> cannot send fails and leaves nothing behind
    Given Ann Example wrote on <network> 2 hours ago: "Are you there?"
    And <network> fails to send
    When I reply to Ann Example on <network>: "Yes."
    Then that fails with "<network> is unreachable"
    And nothing was sent
    And my conversation with Ann Example on <network> ends with Ann Example's message "Are you there?"

    Examples:
      | network    |
      | whatsapp   |
      | telegram   |
      | linkedin   |
      | messenger  |
      | imessage   |
      | gmail:work |
