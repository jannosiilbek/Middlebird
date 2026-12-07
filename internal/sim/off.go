package sim

import (
	"context"

	"github.com/jannosiilbek/Middlebird/internal/connector"
)

// off is a connector switched off in the simulation: it has the live
// connector's manifest, offers nothing and reports itself down.
type off struct {
	connector.SourceOnly
	m connector.Manifest
}

// Off returns a switched-off stand-in for the connector of manifest m.
func Off(m connector.Manifest) connector.Connector { return off{m: m} }

func (o off) Manifest() connector.Manifest             { return o.m }
func (off) Start(context.Context, connector.Env) error { return nil }
func (off) Stop(context.Context) error                 { return nil }
func (off) Health(context.Context) connector.Health {
	return connector.Health{Status: connector.StatusDown, Detail: "not simulated"}
}
