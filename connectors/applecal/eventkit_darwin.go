//go:build darwin

package applecal

/*
#cgo CFLAGS: -x objective-c -fobjc-arc -Wno-deprecated-declarations -I${SRCDIR}/../../internal/ekit
#cgo LDFLAGS: -framework EventKit -framework Foundation -framework CoreGraphics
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
	err := k.call(func(*C.char) *C.char { return C.middlebird_cal_status() }, nil, &r)
	return r.Status, err
}

func (k *eventKit) Authorize() (string, error) {
	var r struct{ Status string }
	err := k.call(func(*C.char) *C.char { return C.middlebird_cal_authorize() }, nil, &r)
	return r.Status, err
}

func (k *eventKit) Snapshot(w window) (snapshot, error) {
	var s snapshot
	err := k.call(func(in *C.char) *C.char { return C.middlebird_cal_snapshot(in) }, w, &s)
	return s, err
}

func (k *eventKit) Save(req saveRequest) (ekEvent, error) {
	var e ekEvent
	err := k.call(func(in *C.char) *C.char { return C.middlebird_cal_save(in) }, req, &e)
	return e, err
}

func (k *eventKit) Get(req eventRef) (ekEvent, error) {
	var e ekEvent
	err := k.call(func(in *C.char) *C.char { return C.middlebird_cal_get(in) }, req, &e)
	return e, err
}

func (k *eventKit) Delete(req eventRef) error {
	return k.call(func(in *C.char) *C.char { return C.middlebird_cal_delete(in) }, req, nil)
}

//export middlebirdCalendarChanged
func middlebirdCalendarChanged() { notifyChanged() }
