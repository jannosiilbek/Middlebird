package messenger

import (
	"context"
	"testing"

	"go.mau.fi/mautrix-meta/pkg/messagix/bloks"
)

// TestBloksNumericCompare guards the dependency fix needed for login: the
// OTP code page's on_text_change script compares the code length with
// bk.action.mins.Ge, and Facebook sends one operand as a float. mautrix-meta
// v0.2610.0 type-asserted int64 there and failed with "expected int64 in
// mins.ge, got float64"; upstream commit 2e7f46f accepts both.
func TestBloksNumericCompare(t *testing.T) {
	for script, want := range map[string]bool{
		`(bk.action.mins.Ge 6.0 6)`: true,
		`(bk.action.mins.Ge 5 6.0)`: false,
		`(bk.action.mins.Le 6.0 6)`: true,
		`(bk.action.mins.Ge 7 6)`:   true,
	} {
		var action bloks.BloksScriptNode
		if _, err := action.ParseAny(script, 0); err != nil {
			t.Fatalf("parse %s: %v", script, err)
		}
		res, err := (&bloks.Interpreter{}).Evaluate(context.Background(), &action)
		if err != nil {
			t.Errorf("%s: %v", script, err)
			continue
		}
		if res.Value() != want {
			t.Errorf("%s = %v, want %v", script, res.Value(), want)
		}
	}
}
