package prompt

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLineAndSecret(t *testing.T) {
	var out, dbg bytes.Buffer
	p := &Prompter{In: strings.NewReader(" a b \nsecret\nlast"), Out: &out, Debug: &dbg}
	if s, err := p.Line("Q: "); err != nil || s != "a b" {
		t.Errorf("Line = %q, %v", s, err)
	}
	if s, err := p.Secret("S: "); err != nil || s != "secret" {
		t.Errorf("Secret = %q, %v", s, err)
	}
	if s, err := p.Line("L: "); err != nil || s != "last" {
		t.Errorf("Line at EOF = %q, %v", s, err)
	}
	if _, err := p.Line("E: "); err == nil {
		t.Error("Line after EOF: no error")
	}
	if out.String() != "Q: S: L: E: " {
		t.Errorf("out = %q", out.String())
	}
	p.Debugf("step %d", 1)
	if dbg.String() != "[debug] step 1\n" {
		t.Errorf("debug = %q", dbg.String())
	}
}

func TestCancelledByCtrlC(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	p := &Prompter{In: r, Out: &bytes.Buffer{}}
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
	}()
	if _, err := p.Line("Code: "); !errors.Is(err, ErrCancelled) {
		t.Fatalf("Line after SIGINT = %v, want ErrCancelled", err)
	}
}
