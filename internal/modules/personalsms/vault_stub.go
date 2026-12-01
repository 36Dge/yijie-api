//go:build !darwin || !cgo

package personalsms

func SetKeychainInteraction(bool) error     { return ErrSecureStore }
func Probe() error                          { return ErrSecureStore }
func keychainRead() ([]byte, error)         { return nil, ErrSecureStore }
func keychainSave([]byte) error             { return ErrSecureStore }
func showForm(Config, bool) ([]byte, error) { return nil, ErrSecureStore }
