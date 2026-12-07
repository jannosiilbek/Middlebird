// Package connectors lists the connectors built into Middlebird.
package connectors

import (
	"github.com/jannosiilbek/Middlebird/connectors/agents"
	"github.com/jannosiilbek/Middlebird/connectors/applecal"
	"github.com/jannosiilbek/Middlebird/connectors/applecontacts"
	"github.com/jannosiilbek/Middlebird/connectors/attention"
	"github.com/jannosiilbek/Middlebird/connectors/calendar"
	"github.com/jannosiilbek/Middlebird/connectors/contacts"
	"github.com/jannosiilbek/Middlebird/connectors/echo"
	"github.com/jannosiilbek/Middlebird/connectors/email"
	"github.com/jannosiilbek/Middlebird/connectors/gcal"
	"github.com/jannosiilbek/Middlebird/connectors/gcontacts"
	"github.com/jannosiilbek/Middlebird/connectors/gmail"
	"github.com/jannosiilbek/Middlebird/connectors/gtasks"
	"github.com/jannosiilbek/Middlebird/connectors/imessage"
	"github.com/jannosiilbek/Middlebird/connectors/inbox"
	"github.com/jannosiilbek/Middlebird/connectors/linkedin"
	"github.com/jannosiilbek/Middlebird/connectors/messenger"
	"github.com/jannosiilbek/Middlebird/connectors/outlook"
	"github.com/jannosiilbek/Middlebird/connectors/reminders"
	"github.com/jannosiilbek/Middlebird/connectors/slack"
	"github.com/jannosiilbek/Middlebird/connectors/system"
	"github.com/jannosiilbek/Middlebird/connectors/telegram"
	"github.com/jannosiilbek/Middlebird/connectors/todo"
	"github.com/jannosiilbek/Middlebird/connectors/whatsapp"
	"github.com/jannosiilbek/Middlebird/internal/assistant"
	attentionagent "github.com/jannosiilbek/Middlebird/internal/attention"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	maildomain "github.com/jannosiilbek/Middlebird/internal/email"
)

// Wire adapts a connector before it is registered: it may plug it into
// other ports (a simulated network, a scripted model) or replace it with
// another connector of the same ID. Middlebird's simulator (package sim) is the
// one Wire; nil leaves every connector live.
type Wire func(connector.Connector) connector.Connector

// Builtin returns a fresh instance of every built-in connector, each passed
// through wire (nil: live) in order, so a connector that another one is
// built on is wired first.
func Builtin(wire Wire) []connector.Connector { return builtin(wire, nil) }

func builtin(wire Wire, enabled func(string) bool) []connector.Connector {
	if wire == nil {
		wire = func(c connector.Connector) connector.Connector { return c }
	}
	gm := wire(gmail.New())
	ms := wire(outlook.New())
	var writers []maildomain.MailWriter
	if w, ok := ms.(maildomain.MailWriter); ok && (enabled == nil || enabled(w.MailNetwork())) {
		writers = append(writers, w)
	}
	out := []connector.Connector{
		echo.New(),
		whatsapp.New(),
		slack.New(),
		telegram.New(),
		linkedin.New(),
		imessage.New(),
		messenger.New(),
		gm,
		ms,
		inbox.New(),
		email.New(gm.(email.Provider), writers...),
		reminders.New(),
		gtasks.New(),
		todo.New(),
		applecal.New(),
		gcal.New(),
		calendar.New(),
		applecontacts.New(),
		gcontacts.New(),
		contacts.New(),
		attention.New(),
		agents.New(attentionagent.New(), assistant.New()),
	}
	for i, c := range out {
		// The sources used to construct the email connector were wired above.
		// A replacement connector can contain slices and cannot be compared.
		switch c.Manifest().ID {
		case gmail.ID, outlook.ID:
		default:
			out[i] = wire(c)
		}
	}
	return out
}

// Registry registers the built-in connectors (wired by wire, see Builtin)
// that enabled allows (nil allows all), plus the system connector, which
// reports on the others and is always on.
func Registry(enabled func(id string) bool, wire Wire) (*connector.Registry, error) {
	reg := connector.NewRegistry()
	for _, c := range builtin(wire, enabled) {
		if enabled != nil && !enabled(c.Manifest().ID) {
			continue
		}
		if err := reg.Register(c); err != nil {
			return nil, err
		}
	}
	if err := reg.Register(system.New(reg)); err != nil {
		return nil, err
	}
	return reg, nil
}
