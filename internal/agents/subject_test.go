package agents

import (
	"encoding/json"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// TestTranscript pins the JSON the model sees of a conversation's messages,
// which every agent shares.
func TestTranscript(t *testing.T) {
	ms := []messaging.MessageInfo{
		{SenderName: "", FromMe: false, Time: "2026-01-03T00:00:00Z", Kind: "document", Text: "", Media: &messaging.MediaInfo{FileName: "deck.pdf"}},
		{SenderName: "Avery", FromMe: true, Time: "2026-01-02T00:00:00Z", Kind: "text", Text: "Sure"},
		{SenderName: "Avery", Time: "2026-01-01T00:00:00Z", Kind: "text", Text: "Lunch tomorrow?", Email: &messaging.EmailInfo{Subject: "Lunch"}},
	}
	b, err := json.Marshal(Transcript(ms, 4))
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"who":"Avery","me":false,"at":"2026-01-01T00:00:00Z","subject":"Lunch","text":"Lunc…"},` +
		`{"who":"me","me":true,"at":"2026-01-02T00:00:00Z","text":"Sure"},` +
		`{"who":"?","me":false,"at":"2026-01-03T00:00:00Z","kind":"document","text":"","files":["deck.pdf"]}]`
	if string(b) != want {
		t.Errorf("transcript =\n%s\nwant\n%s", b, want)
	}
	if b, _ := json.Marshal(Transcript(nil, 4)); string(b) != "[]" {
		t.Errorf("empty transcript = %s", b)
	}
}
