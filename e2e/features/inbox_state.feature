@inbox
Feature: Read and archived follow the networks
  Marking a conversation read or unread and archiving it reach the
  network where it can make the change, so the user's phone shows it
  too. Where the network cannot, Middlebird keeps the change itself and the
  account says so. Every source is held to the same four changes.

  Scenario Outline: Marking a conversation on <network> read
    Given Ann Example wrote on <network> 1 hour ago: "Hi!"
    When I mark my conversation with Ann Example on <network> as read
    Then that works
    And <network> <told> told to read my conversation with Ann Example
    And my conversation with Ann Example on <network> is read
    And the <network> account says read is <where>

    Examples:
      | network    | told    | where                 |
      | whatsapp   | was     | made on the network   |
      | telegram   | was     | made on the network   |
      | linkedin   | was     | made on the network   |
      | messenger  | was     | made on the network   |
      | imessage   | was not | kept in Middlebird only    |
      | gmail:work | was     | made on the network   |

  Scenario Outline: Marking a conversation on <network> unread
    Given Ann Example wrote on <network> 1 hour ago: "Hi!"
    And I read my conversation with Ann Example on <network>
    When I mark my conversation with Ann Example on <network> as unread
    Then that works
    And <network> <told> told to unread my conversation with Ann Example
    And my conversation with Ann Example on <network> is unread
    And the <network> account says unread is <where>

    Examples:
      | network    | told    | where                 |
      | whatsapp   | was     | made on the network   |
      | telegram   | was     | made on the network   |
      | linkedin   | was     | made on the network   |
      | messenger  | was not | kept in Middlebird only    |
      | imessage   | was not | kept in Middlebird only    |
      | gmail:work | was     | made on the network   |

  Scenario Outline: Archiving a conversation on <network>
    Given Ann Example wrote on <network> 1 hour ago: "Hi!"
    When I archive my conversation with Ann Example on <network>
    Then that works
    And <network> <told> told to archive my conversation with Ann Example
    And my conversation with Ann Example on <network> is archived
    And the <network> account says archive is <where>

    Examples:
      | network    | told    | where                 |
      | whatsapp   | was     | made on the network   |
      | telegram   | was     | made on the network   |
      | linkedin   | was not | kept in Middlebird only    |
      | messenger  | was not | kept in Middlebird only    |
      | imessage   | was not | kept in Middlebird only    |
      | gmail:work | was     | made on the network   |

  Scenario Outline: Moving a conversation on <network> back to the inbox
    Given Ann Example wrote on <network> 1 hour ago: "Hi!"
    When I archive my conversation with Ann Example on <network>
    And I unarchive my conversation with Ann Example on <network>
    Then that works
    And <network> <told> told to unarchive my conversation with Ann Example
    And my conversation with Ann Example on <network> is in the inbox
    And the <network> account says unarchive is <where>

    Examples:
      | network    | told    | where                 |
      | whatsapp   | was     | made on the network   |
      | telegram   | was     | made on the network   |
      | linkedin   | was not | kept in Middlebird only    |
      | messenger  | was not | kept in Middlebird only    |
      | imessage   | was not | kept in Middlebird only    |
      | gmail:work | was     | made on the network   |

  Scenario Outline: A conversation archived in <network> itself stays there
    Given Ann Example wrote on <network> 1 hour ago: "Hi!"
    And I archived my conversation with Ann Example on <network>
    When I unarchive my conversation with Ann Example on <network>
    Then <outcome>
    And my conversation with Ann Example on <network> is <state>

    Examples:
      | network    | outcome                                   | state        |
      | whatsapp   | that works                                | in the inbox |
      | telegram   | that works                                | in the inbox |
      | linkedin   | that fails with "in its own archive"      | archived     |
      | messenger  | that fails with "in its own archive"      | archived     |
      | imessage   | that fails with "in its own archive"      | archived     |
      | gmail:work | that works                                | in the inbox |
