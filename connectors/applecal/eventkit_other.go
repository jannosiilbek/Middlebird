//go:build !darwin

package applecal

import (
	"errors"

	"github.com/jannosiilbek/Middlebird/internal/ekit"
)

// otherKit stands in for EventKit on systems without it.
type otherKit struct{ ekit.Unavailable }

func newKit() kit {
	return otherKit{ekit.Unavailable{Err: errors.New("this system has no Apple Calendar, which needs macOS")}}
}

func (k otherKit) Snapshot(window) (snapshot, error) { return snapshot{}, k.Err }
func (k otherKit) Save(saveRequest) (ekEvent, error) { return ekEvent{}, k.Err }
func (k otherKit) Get(eventRef) (ekEvent, error)     { return ekEvent{}, k.Err }
func (k otherKit) Delete(eventRef) error             { return k.Err }
