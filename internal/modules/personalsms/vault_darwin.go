//go:build darwin && cgo

package personalsms

/*
#cgo LDFLAGS: -framework AppKit -framework Security -framework Foundation -framework LocalAuthentication
#include <stdlib.h>
int yj178_interaction(int allow);
int yj178_read(unsigned char **out, size_t *n);
int yj178_save(void *p, size_t n);
int yj178_probe(void);
int yj178_form(const char *routing, int openRegistration, unsigned char **out, size_t *n);
void yj178_release(void *p, size_t n);
*/
import "C"
import (
	"encoding/json"
	"fmt"
	"unsafe"

	"github.com/google/uuid"
)

func SetKeychainInteraction(attended bool) error {
	var allow C.int
	if attended {
		allow = 1
	}
	return keychainStatus(C.yj178_interaction(allow))
}

func keychainStatus(status C.int) error {
	if status == 0 {
		return nil
	}
	return fmt.Errorf("%w (OSStatus %d)", ErrSecureStore, int(status))
}

func Probe() error {
	return keychainStatus(C.yj178_probe())
}
func keychainRead() ([]byte, error) {
	var p *C.uchar
	var n C.size_t
	status := C.yj178_read(&p, &n)
	if status == -25300 {
		return nil, ErrUnconfigured
	}
	if err := keychainStatus(status); err != nil {
		return nil, err
	}
	defer C.yj178_release(unsafe.Pointer(p), n)
	return C.GoBytes(unsafe.Pointer(p), C.int(n)), nil
}
func keychainSave(value []byte) error {
	if len(value) == 0 {
		return ErrSecureStore
	}
	return keychainStatus(C.yj178_save(unsafe.Pointer(&value[0]), C.size_t(len(value))))
}
func showForm(previous Config, openRegistration bool) ([]byte, error) {
	var defaults *C.char
	if previous.Campaign != uuid.Nil {
		// The native form receives only editable routing metadata.
		values, err := json.Marshal(map[string]any{"Scheme": previous.Scheme, "Sign": previous.Sign, "Template": previous.Template, "Limit": previous.Limit})
		if err != nil {
			return nil, err
		}
		defaults = C.CString(string(values))
		defer C.free(unsafe.Pointer(defaults))
	}
	var p *C.uchar
	var n C.size_t
	var open C.int
	if openRegistration {
		open = 1
	}
	status := C.yj178_form(defaults, open, &p, &n)
	if status == 1 {
		return nil, ErrCancelled
	}
	if status != 0 {
		return nil, ErrSecureStore
	}
	defer C.yj178_release(unsafe.Pointer(p), n)
	return C.GoBytes(unsafe.Pointer(p), C.int(n)), nil
}
