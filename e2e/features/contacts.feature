@contacts
Feature: One contact per person across the address book and the networks
  Middlebird reads the user's Google Contacts and links each card to the
  person's handles on the networks by phone number and email address,
  whatever name the network shows.

  Scenario: A Google contact is linked to their WhatsApp chat by phone
    Given Ann Example has the phone number +12025550160
    And Ann Example works at Acme OÜ
    And Ann Example is in my Google contacts
    And Annie has the phone number +12025550160
    And Annie wrote on whatsapp 1 hour ago: "Hi!"
    Then my contact Ann Example has a Google Contacts card
    And my contact Ann Example has a whatsapp handle
    And my contact Ann Example is at Acme OÜ

  Scenario: A Google contact is linked to their email by address
    Given Bob Demo has the email address bob@demo.example
    And Bob Demo is in my Google contacts
    And Robert has the email address bob@demo.example
    And Robert wrote on gmail:work about "Invoice" 2 days ago: "Here it is."
    Then my contact Bob Demo has a Google Contacts card
    And my contact Bob Demo has a gmail handle

  Scenario: One person on several networks is one contact
    Given Ann Example has the phone number +12025550160
    And Ann Example has the email address ann@example.example
    And Ann Example is in my Google contacts
    And Ann Example wrote on whatsapp 1 hour ago: "Hi!"
    And Ann Example wrote on imessage 1 hour ago: "Hi again!"
    And Ann Example wrote on gmail:work about "Hello" 1 hour ago: "And by email."
    Then my contact Ann Example has a Google Contacts card
    And my contact Ann Example has a whatsapp handle
    And my contact Ann Example has an imessage handle
    And my contact Ann Example has a gmail handle

  Scenario: Two people with similar names and no shared handle stay apart
    Given Ann Example has the phone number +12025550160
    And Ann Example is in my Google contacts
    And Ann Example wrote on whatsapp 1 hour ago: "Hi!"
    And Ann Example Jr has the phone number +12025550164
    And Ann Example Jr wrote on telegram 1 hour ago: "Hello!"
    Then Ann Example and Ann Example Jr are different contacts
