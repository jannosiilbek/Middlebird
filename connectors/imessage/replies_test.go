package imessage

import (
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

func TestReadsReplies(t *testing.T) {
	for h, want := range map[string]bool{
		"imessage:+12025550154": true, "imessage:ann@cloud.example": true, "imessage:DEMO_BANK": false, "imessage:Mon Repos": false, "imessage:13002": false,
	} {
		if got := messaging.ReadsReplies(h); got != want {
			t.Errorf("ReadsReplies(%s) = %v", h, got)
		}
	}
}
