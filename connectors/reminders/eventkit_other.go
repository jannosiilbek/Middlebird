//go:build !darwin

package reminders

import (
	"errors"

	"github.com/jannosiilbek/Middlebird/internal/ekit"
)

// otherKit stands in for EventKit on systems without it.
type otherKit struct{ ekit.Unavailable }

func newKit() kit {
	return otherKit{ekit.Unavailable{Err: errors.New("this system has no Apple Reminders, which needs macOS")}}
}

func (k otherKit) Snapshot() (snapshot, error)        { return snapshot{}, k.Err }
func (k otherKit) Save(saveRequest) (reminder, error) { return reminder{}, k.Err }
func (k otherKit) Delete(string) error                { return k.Err }
