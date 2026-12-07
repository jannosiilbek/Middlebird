package messenger

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/prompt"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"go.mau.fi/mautrix-meta/pkg/messagix/cookies"
	"maunium.net/go/mautrix/bridgev2"
)

// fakeLogin replays Facebook's login steps: pick a method, then enter the
// code sent that way. It records every submission.
type fakeLogin struct {
	state     string // "method", "whatsapp", "sms"
	submitted []map[string]string
	cancels   int
	alwaysAsk bool // never accept a code
}

func methodStep() *bridgev2.LoginStep {
	return &bridgev2.LoginStep{Type: bridgev2.LoginStepTypeUserInput, StepID: "fb.method", Instructions: "Choose how to finish signing in",
		UserInputParams: &bridgev2.LoginUserInputParams{Fields: []bridgev2.LoginInputDataField{{
			ID: "method", Name: "Login method", Type: bridgev2.LoginInputFieldTypeSelect, Options: []string{"WhatsApp", "Email", "Re-enter password", "Text message"},
		}}}}
}

func codeStep(id, field string) *bridgev2.LoginStep {
	return &bridgev2.LoginStep{Type: bridgev2.LoginStepTypeUserInput, StepID: "fb." + id, Instructions: "We sent a code via " + id + ".",
		UserInputParams: &bridgev2.LoginUserInputParams{CanCancel: true, Fields: []bridgev2.LoginInputDataField{{
			ID: field, Name: "One-time code sent to you", Type: bridgev2.LoginInputFieldType2FACode,
		}}}}
}

func (f *fakeLogin) DoLoginSteps(_ context.Context, in map[string]string) (*bridgev2.LoginStep, *cookies.Cookies, error) {
	if in != nil {
		cp := map[string]string{}
		for k, v := range in {
			cp[k] = v
		}
		f.submitted = append(f.submitted, cp)
	}
	switch f.state {
	case "":
		f.state = "method"
		return methodStep(), nil, nil
	case "method":
		switch in["method"] {
		case "WhatsApp":
			f.state = "whatsapp"
			return codeStep("whatsapp", "whatsapp_code"), nil, nil
		case "Text message":
			f.state = "sms"
			return codeStep("sms", "sms_code"), nil, nil
		}
		return methodStep(), nil, nil
	case "whatsapp", "sms":
		if !f.alwaysAsk && (in["sms_code"] == "123456" || in["whatsapp_code"] == "123456") {
			return nil, &cookies.Cookies{}, nil
		}
		return codeStep(f.state, f.state+"_code"), nil, nil
	}
	return nil, nil, errors.New("bad state")
}

func (f *fakeLogin) CancelLoginStep(context.Context) error {
	f.cancels++
	f.state = "method"
	return nil
}

func TestLoginStepsGoBackToAnotherMethod(t *testing.T) {
	var out, dbg bytes.Buffer
	// Casey's case: pick WhatsApp, no code arrives, press Enter twice, then
	// type back, pick Text message and enter the code (with a space).
	p := &prompt.Prompter{In: strings.NewReader("1\n\n\nback\n4\n123 456\n"), Out: &out, Debug: &dbg}
	f := &fakeLogin{}
	if _, err := runLoginSteps(context.Background(), p, t.TempDir(), f); err != nil {
		t.Fatalf("login failed: %v\noutput:\n%s", err, out.String())
	}
	for _, s := range f.submitted {
		for k, v := range s {
			if strings.HasSuffix(k, "_code") && v == "" {
				t.Errorf("empty code submitted: %v", s)
			}
		}
	}
	if f.cancels != 1 {
		t.Errorf("CancelLoginStep called %d times, want 1", f.cancels)
	}
	last := f.submitted[len(f.submitted)-1]
	if last["sms_code"] != "123456" {
		t.Errorf("last submission = %v", last)
	}
	if !strings.Contains(out.String(), "No code entered") || !strings.Contains(out.String(), "Going back") {
		t.Errorf("output lacks guidance:\n%s", out.String())
	}
	if !strings.Contains(dbg.String(), `step id="fb.whatsapp"`) || strings.Contains(dbg.String(), "123") {
		t.Errorf("debug output = %q", dbg.String())
	}
}

func TestLoginStepsGiveUpOnRepeats(t *testing.T) {
	var out bytes.Buffer
	p := &prompt.Prompter{In: strings.NewReader("1\n111\n222\n333\n444\n555\n"), Out: &out}
	f := &fakeLogin{alwaysAsk: true}
	_, err := runLoginSteps(context.Background(), p, t.TempDir(), f)
	if err == nil || !strings.Contains(err.Error(), "Text message") {
		t.Fatalf("err = %v", err)
	}
	// Method choice + 3 codes; the 4th presentation gives up without asking.
	if len(f.submitted) != 4 {
		t.Errorf("%d submissions, want 4", len(f.submitted))
	}
	if !strings.Contains(out.String(), "not accepted") {
		t.Errorf("repeat not explained:\n%s", out.String())
	}
}

func TestAwaitNewLoginAfterSessionEnded(t *testing.T) {
	old := newLoginPoll
	newLoginPoll = 20 * time.Millisecond
	defer func() { newLoginPoll = old }()

	c := newTestConnector(t)
	mk := func(xs string) *session {
		ck := &cookies.Cookies{Platform: platform}
		ck.UpdateValues(map[cookies.MetaCookieName]string{"c_user": "100001", "xs": xs})
		return &session{Platform: platform, Cookies: ck, UserID: me, Name: "Casey"}
	}
	dead := mk("dead")
	if err := c.sessions.store(dead); err != nil {
		t.Fatal(err)
	}
	c.setSession(dead)

	done := make(chan bool, 1)
	go func() { done <- c.awaitNewLogin(context.Background()) }()

	// While waiting, the lock is free for `middlebird messenger login`.
	time.Sleep(50 * time.Millisecond)
	login := New()
	login.secrets = c.secrets
	if err := login.open(context.Background(), c.dir); err != nil {
		t.Fatalf("login could not take the lock: %v", err)
	}
	if err := login.sessions.store(mk("fresh")); err != nil {
		t.Fatal(err)
	}
	login.release()

	select {
	case ok := <-done:
		if !ok || sessionKey(c.sess) == sessionKey(dead) || c.lock == nil {
			t.Errorf("did not pick up the new session (ok=%v)", ok)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("new login not detected")
	}
	if st, _ := c.Snapshot(); st.Conn().State == sources.AccountError {
		t.Errorf("status after new login = %+v", st.Conn())
	}
}
