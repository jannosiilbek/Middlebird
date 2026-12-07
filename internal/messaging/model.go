// Package messaging is the shared domain for chat connectors (WhatsApp now,
// Telegram and others later): a common model, a local SQLite index with
// full-text search, and a reusable set of read-only MCP tools that each
// messaging connector registers under its own prefix.
//
// All IDs are namespaced by network so they stay unique across connectors:
//
//	conversation  whatsapp:12025550161@s.whatsapp.net
//	person        whatsapp:12025550161@s.whatsapp.net
//	message       whatsapp:12025550161@s.whatsapp.net/3EB0C0FFEE
package messaging

import (
	"strings"
	"time"
)

// ConversationType distinguishes one-to-one chats, groups and broadcast
// channels.
type ConversationType string

// Conversation types.
const (
	Direct  ConversationType = "direct"
	Group   ConversationType = "group"
	Channel ConversationType = "channel" // one-to-many broadcast, e.g. a Telegram channel
	Email   ConversationType = "email"   // an email thread
)

// ConversationTypes lists every ConversationType, for validation and schema
// enums.
var ConversationTypes = []ConversationType{Direct, Group, Channel, Email}

// Kind is the kind of content a message carries.
type Kind string

// Message kinds.
const (
	KindText     Kind = "text"
	KindImage    Kind = "image"
	KindVideo    Kind = "video"
	KindAudio    Kind = "audio"
	KindVoice    Kind = "voice"
	KindDocument Kind = "document"
	KindSticker  Kind = "sticker"
	KindLocation Kind = "location"
	KindContact  Kind = "contact"
	KindPoll     Kind = "poll"
	KindOther    Kind = "other"
)

// Kinds lists every Kind, for schema enums.
var Kinds = []Kind{KindText, KindImage, KindVideo, KindAudio, KindVoice, KindDocument, KindSticker, KindLocation, KindContact, KindPoll, KindOther}

// Name confidence, lowest to highest. A name is only replaced by one of equal
// or higher rank, so an address-book name is never overwritten by a push name.
const (
	RankAddress  = 0 // derived from the phone number or ID
	RankPushName = 1 // name the person chose for themselves
	RankChat     = 2 // conversation or group name from the network
	RankContact  = 3 // name from the user's own address book
)

// Account is the user's own identity on a network.
type Account struct {
	ID          string
	Network     string
	DisplayName string
}

// Conversation is a chat with one person or a group.
type Conversation struct {
	ID            string
	Network       string
	Type          ConversationType
	Name          string
	UnreadCount   int
	Archived      bool
	LastMessageAt time.Time
}

// Participant is a member of a conversation.
type Participant struct {
	PersonID string
	Name     string
	IsAdmin  bool
}

// Media describes an attachment. Middlebird stores metadata only, never the
// file, plus Ref where the network needs it to fetch the file again.
type Media struct {
	MIMEType        string
	FileName        string
	SizeBytes       int64
	DurationSeconds int
	// Ref is what the connector needs to download the file later (e.g.
	// WhatsApp's media keys), opaque to everything else. Optional.
	Ref []byte
}

// Message is a single message.
type Message struct {
	ID             string
	ConversationID string
	SenderID       string
	SenderName     string
	FromMe         bool
	Timestamp      time.Time
	Kind           Kind
	// Text is the message body or the media caption. Empty for deleted messages.
	Text      string
	ReplyToID string
	Media     *Media
	Edited    bool
	Deleted   bool
	// Reactions are the reactions to the message, one per person, as read;
	// connectors set them with Batch.React or Batch.SetReactions.
	Reactions []Reaction

	// ChangeSeq orders inserts, edits, deletes and reactions; see Store.Updates.
	ChangeSeq int64
}

// Reaction is one person's reaction to a message: an emoji (a tapback on
// iMessage, a "like" on LinkedIn).
type Reaction struct {
	SenderID string
	// SenderName is the sender's best-known name, filled in when read.
	SenderName string
	FromMe     bool
	Emoji      string
}

// NetworkOf returns the network prefix of a namespaced ID.
func NetworkOf(id string) string {
	n, _, _ := strings.Cut(id, ":")
	return n
}

// MessageID builds a namespaced message ID.
func MessageID(conversationID, nativeID string) string {
	return conversationID + "/" + nativeID
}

// JoinNonEmpty joins the parts that are not blank, trimmed, with sep. It
// builds the text of messages whose content is a preview (a shared post,
// link or location) out of its title, subtitle and similar parts.
func JoinNonEmpty(sep string, parts ...string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}
