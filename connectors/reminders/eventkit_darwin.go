//go:build darwin

package reminders

/*
#cgo CFLAGS: -x objective-c -fobjc-arc -Wno-deprecated-declarations -I${SRCDIR}/../../internal/ekit
#cgo LDFLAGS: -framework EventKit -framework Foundation
#include <stdlib.h>
#include "eventkit_darwin.h"
*/
import "C"

import (
	"encoding/json"
	"sync"
	"unsafe"

	"github.com/jannosiilbek/Middlebird/internal/ekit"
)

// eventKit is the real kit: EventKit through the Objective-C bridge. Calls
// are serialised; EKEventStore is not meant for concurrent use.
type eventKit struct{ mu sync.Mutex }

func newKit() kit { return &eventKit{} }

// call sends a JSON request (nil for none) to a bridge function and decodes
// its result into v, or its error.
func (k *eventKit) call(f func(*C.char) *C.char, req, v any) error {
	var in *C.char
	if req != nil {
		b, err := json.Marshal(req)
		if err != nil {
			return err
		}
		in = C.CString(string(b))
		defer C.free(unsafe.Pointer(in))
	}
	k.mu.Lock()
	p := f(in)
	k.mu.Unlock()
	defer C.free(unsafe.Pointer(p))
	return ekit.DecodeResult([]byte(C.GoString(p)), v)
}

func (k *eventKit) Status() (string, error) {
	var r struct{ Status string }
	err := k.call(func(*C.char) *C.char { return C.middlebird_rem_status() }, nil, &r)
	return r.Status, err
}

func (k *eventKit) Authorize() (string, error) {
	var r struct{ Status string }
	err := k.call(func(*C.char) *C.char { return C.middlebird_rem_authorize() }, nil, &r)
	return r.Status, err
}

func (k *eventKit) Snapshot() (snapshot, error) {
	var s snapshot
	err := k.call(func(*C.char) *C.char { return C.middlebird_rem_snapshot() }, nil, &s)
	return s, err
}

func (k *eventKit) Save(req saveRequest) (reminder, error) {
	var r reminder
	err := k.call(func(in *C.char) *C.char { return C.middlebird_rem_save(in) }, req, &r)
	return r, err
}

func (k *eventKit) Delete(id string) error {
	req := struct {
		ID string `json:"id"`
	}{id}
	return k.call(func(in *C.char) *C.char { return C.middlebird_rem_delete(in) }, req, nil)
}

//export middlebirdRemindersChanged
func middlebirdRemindersChanged() { notifyChanged() }
