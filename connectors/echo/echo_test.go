package echo

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestServerTime(t *testing.T) {
	c := New()
	c.now = func() time.Time { return time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC) }

	out, _, err := c.serverTime(context.Background(), ServerTimeInput{Timezone: "Europe/Tallinn"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Time != "2026-10-24T15:00:00+03:00" || out.Timezone != "Europe/Tallinn" || out.Unix != 1792843200 {
		t.Errorf("out = %+v", out)
	}
	if _, _, err := c.serverTime(context.Background(), ServerTimeInput{Timezone: "Nowhere/Land"}); err == nil {
		t.Error("unknown zone accepted")
	}
}

func TestEchoLimit(t *testing.T) {
	c := New()
	if _, _, err := c.echo(context.Background(), TextInput{Text: strings.Repeat("ä", maxEchoChars)}); err != nil {
		t.Errorf("text at the limit rejected: %v", err)
	}
	if _, _, err := c.echo(context.Background(), TextInput{Text: strings.Repeat("a", maxEchoChars+1)}); err == nil {
		t.Error("text over the limit accepted")
	}
}
