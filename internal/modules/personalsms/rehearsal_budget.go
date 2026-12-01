package personalsms

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/google/uuid"
)

// RehearsalBudget is an operator spending authorization for one local run.
// It applies across every browser tab and recipient, before the shared billing
// counter or provider is touched. The normal SMS service leaves it unset.
type RehearsalBudget struct {
	directory string
	run       uuid.UUID
	one       bool
}

func NewRehearsalBudget(home string, run uuid.UUID, one bool) (*RehearsalBudget, error) {
	directory := filepath.Join(home, "qualification", run.String())
	if run == uuid.Nil || !filepath.IsAbs(home) {
		return nil, ErrInvalid
	}
	real, err := filepath.EvalSymlinks(directory)
	if err != nil || real != directory {
		return nil, ErrInvalid
	}
	st, err := os.Stat(directory)
	if err != nil || !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return nil, ErrInvalid
	}
	owner, ok := st.Sys().(*syscall.Stat_t)
	if !ok || int(owner.Uid) != os.Geteuid() {
		return nil, ErrInvalid
	}
	return &RehearsalBudget{directory: directory, run: run, one: one}, nil
}

func (b *RehearsalBudget) reserve(intent uuid.UUID) error {
	if !b.one {
		return ErrBudget
	}
	// A committed intent is replayed by Send before this point. Once the
	// operator's unit is reserved, even an ambiguous result or restart cannot
	// redispatch. A failed subsequent DB transaction conservatively spends it.
	f, err := os.OpenFile(filepath.Join(b.directory, "ledger-sms-reservation.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return ErrBudget
	}
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(map[string]uuid.UUID{"run": b.run, "intent": intent})
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	dir, err := os.Open(b.directory)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
