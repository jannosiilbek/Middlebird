// Package prompt asks the user for input in their own terminal, for the
// interactive CLI commands (logins and setup). Secrets are read without
// echo, and Ctrl-C (or SIGTERM) cancels any prompt and restores the
// terminal.
package prompt

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"golang.org/x/term"
)

// ErrCancelled is returned when the user presses Ctrl-C at a prompt.
var ErrCancelled = errors.New("cancelled")

// Prompter reads answers from In, writing prompts to Out.
type Prompter struct {
	In  io.Reader
	Out io.Writer
	// Debug, if set, receives Debugf output.
	Debug io.Writer
	r     *bufio.Reader
}

// Line shows prompt and reads one line, trimmed.
func (p *Prompter) Line(prompt string) (string, error) {
	if p.r == nil {
		p.r = bufio.NewReader(p.In)
	}
	_, _ = fmt.Fprint(p.Out, prompt)
	return await(func() (string, error) {
		s, err := p.r.ReadString('\n')
		if err != nil && (s == "" || !errors.Is(err, io.EOF)) {
			return "", err
		}
		return strings.TrimSpace(s), nil
	}, func() { _, _ = fmt.Fprintln(p.Out) })
}

// Secret is Line without echo when In is a terminal.
func (p *Prompter) Secret(prompt string) (string, error) {
	f, ok := p.In.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) { // #nosec G115 -- fds fit int
		return p.Line(prompt)
	}
	fd := int(f.Fd()) // #nosec G115
	saved, err := term.GetState(fd)
	if err != nil {
		return "", err
	}
	_, _ = fmt.Fprint(p.Out, prompt)
	s, err := await(func() (string, error) {
		b, err := term.ReadPassword(fd)
		return strings.TrimSpace(string(b)), err
	}, func() { _ = term.Restore(fd, saved) })
	_, _ = fmt.Fprintln(p.Out)
	return s, err
}

// Debugf writes a "[debug] " line to Debug, if set.
func (p *Prompter) Debugf(format string, args ...any) {
	if p.Debug != nil {
		_, _ = fmt.Fprintf(p.Debug, "[debug] "+format+"\n", args...)
	}
}

type readResult struct {
	s   string
	err error
}

// await waits for read to finish or for Ctrl-C/SIGTERM. A blocked read
// cannot be interrupted, so on a signal it is abandoned; the caller exits.
func await(read func() (string, error), onCancel func()) (string, error) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	done := make(chan readResult, 1)
	go func() {
		s, err := read()
		done <- readResult{s, err}
	}()
	select {
	case r := <-done:
		return r.s, r.err
	case <-sig:
		if onCancel != nil {
			onCancel()
		}
		return "", ErrCancelled
	}
}
