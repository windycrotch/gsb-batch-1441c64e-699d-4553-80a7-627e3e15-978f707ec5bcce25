/*
	Copyright (C) 2024 - 2025  Pagefault Games

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU Affero General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU Affero General Public License for more details.

	You should have received a copy of the GNU Affero General Public License
	along with this program.  If not, see <http://www.gnu.org/licenses/>.
*/

package savedata

import (
	"errors"
	"fmt"
	"log"

	"github.com/pagefaultgames/rogueserver/defs"
)

var (
	// ErrSessionNotActive is returned when the requesting client is no longer the
	// active client for the account, i.e. another device has taken over.
	ErrSessionNotActive = errors.New("session out of date: not active")

	// ErrInvalidSystemData is returned when the submitted system save has no
	// trainer or secret ID.
	ErrInvalidSystemData = errors.New("invalid system data")

	ErrMissingClientSession = errors.New("missing clientSessionId")

	// ErrExistingWaveIndexGreater is issued when the submitted session wave is
	// behind the stored one for the same seed.
	ErrExistingWaveIndexGreater = errors.New("session out of date: existing wave index is greater")
)

// RequestError carries the HTTP status code that should be returned to the
// client for a rejected submission. The wrapped error keeps the message that
// clients and operators already rely on.
type RequestError struct {
	Status int
	Err    error
}

func (e *RequestError) Error() string {
	return e.Err.Error()
}

func (e *RequestError) Unwrap() error {
	return e.Err
}

// NewRequestError is a convenience constructor for RequestError.
func NewRequestError(status int, err error) *RequestError {
	return &RequestError{Status: status, Err: err}
}

// SaveDataTx is the storage surface available while applying a combined
// system/session save inside a single atomic unit of work.
//
// Implementations must guarantee that LockActiveSession is a locking read: the
// active client for an account cannot change between the check and the writes
// performed through the same transaction.
type SaveDataTx interface {
	// LockActiveSession locks the account's active client session and returns
	// ErrSessionNotActive if a different client currently owns the account.
	// If no client is active yet, the requesting client becomes active as part
	// of the transaction.
	LockActiveSession(uuid []byte, clientSessionId string) error

	// FetchTrainerIds returns the trainer and secret IDs stored for the account.
	// Both are zero when they have not been set yet.
	FetchTrainerIds(uuid []byte) (trainerId, secretId int, err error)
	UpdateTrainerIds(trainerId, secretId int, uuid []byte) error

	// GetSystemSave returns ErrSaveNotExist when no system save exists.
	GetSystemSave(uuid []byte) (defs.SystemSaveData, error)
	// GetSessionSave returns ErrSaveNotExist when the slot is empty.
	GetSessionSave(uuid []byte, slot int) (defs.SessionSaveData, error)

	UpdateAccountStats(uuid []byte, stats defs.GameStats, voucherCounts map[string]int) error
	StoreSessionSave(uuid []byte, slot int, data defs.SessionSaveData) error
	StoreSystemSave(uuid []byte, data defs.SystemSaveData) error

	UpdateAccountLastActivity(uuid []byte) error
}

// UpdateAllStore starts an atomic unit of work. Implementations must roll back
// every write performed through the transaction when fn returns an error (or
// when the transaction cannot be committed).
type UpdateAllStore interface {
	RunSaveTransaction(fn func(tx SaveDataTx) error) error
}

// ActiveSessionStore performs ownership changes outside of save submissions.
type ActiveSessionStore interface {
	// AcquireActiveSession makes the client the account's active client, even
	// if another client currently owns it (a device claiming the account after
	// logging in again). It is serialized against save transactions.
	AcquireActiveSession(uuid []byte, clientSessionId string) error
	// IsActiveSession reports whether the client owns the account. It must not
	// grant ownership.
	IsActiveSession(uuid []byte, clientSessionId string) (bool, error)
}

// UpdateAllValidator supplies the request-specific checks that cannot live in
// this package (version policy and playtime semantics). Each callback is only
// invoked when the corresponding existing save is present.
type UpdateAllValidator struct {
	// Ids is called with the IDs already stored for the account (zero if unset).
	Ids func(storedTrainerId, storedSecretId int) error
	// System is called with the currently stored system save.
	System func(old defs.SystemSaveData) error
	// Session is called with the currently stored session save for the slot.
	Session func(old defs.SessionSaveData) error
}

// RequireActiveClient verifies, inside a transaction that holds the account's
// ownership lock, that the client is still the active client. It fails with
// ErrSessionNotActive otherwise. Used by endpoints whose own write path is not
// transactional, so that the ownership decision cannot race with a takeover.
func RequireActiveClient[T UpdateAllStore](store T, uuid []byte, clientSessionId string) error {
	return store.RunSaveTransaction(func(tx SaveDataTx) error {
		err := tx.LockActiveSession(uuid, clientSessionId)
		if err != nil {
			if errors.Is(err, ErrSessionNotActive) {
				return err
			}

			return NewRequestError(500, err)
		}

		return nil
	})
}

// UpdateSessionForClient writes a single session slot, but only for the
// account's active client. It shares the ownership lock and the wave-replay
// rule with UpdateAll so the single-save endpoint cannot become a bypass.
func UpdateSessionForClient[T UpdateAllStore](store T, uuid []byte, clientSessionId string, slot int, session defs.SessionSaveData) error {
	if slot < 0 || slot >= defs.SessionSlotCount {
		return NewRequestError(400, fmt.Errorf("slot id %d out of range", slot))
	}

	return store.RunSaveTransaction(func(tx SaveDataTx) error {
		err := tx.LockActiveSession(uuid, clientSessionId)
		if err != nil {
			if errors.Is(err, ErrSessionNotActive) {
				return err
			}

			return NewRequestError(500, err)
		}

		existing, err := tx.GetSessionSave(uuid, slot)
		if err != nil && !errors.Is(err, ErrSaveNotExist) {
			return NewRequestError(500, err)
		}

		if err == nil && existing.Seed == session.Seed && existing.WaveIndex > session.WaveIndex {
			return NewRequestError(400, ErrExistingWaveIndexGreater)
		}

		err = tx.StoreSessionSave(uuid, slot, session)
		if err != nil {
			return NewRequestError(500, err)
		}

		err = tx.UpdateAccountLastActivity(uuid)
		if err != nil {
			log.Printf("failed to update account last activity: %s", err)
		}

		return nil
	})
}

// UpdateSystemForClient writes the system save, but only for the account's
// active client. ID initialization, the version/playtime checks and the write
// happen in one transaction, so a rejected system update leaves no partial
// state and a device that lost the account cannot write.
func UpdateSystemForClient[T UpdateAllStore](store T, uuid []byte, clientSessionId string, system defs.SystemSaveData, validate UpdateAllValidator) error {
	if system.TrainerId == 0 && system.SecretId == 0 {
		return NewRequestError(500, ErrInvalidSystemData)
	}

	return store.RunSaveTransaction(func(tx SaveDataTx) error {
		err := tx.LockActiveSession(uuid, clientSessionId)
		if err != nil {
			if errors.Is(err, ErrSessionNotActive) {
				return err
			}

			return NewRequestError(500, err)
		}

		storedTrainerId, storedSecretId, err := tx.FetchTrainerIds(uuid)
		if err != nil {
			return NewRequestError(500, err)
		}

		if validate.Ids != nil {
			if err = validate.Ids(storedTrainerId, storedSecretId); err != nil {
				return err
			}
		}

		oldSystem, err := tx.GetSystemSave(uuid)
		if err != nil && !errors.Is(err, ErrSaveNotExist) {
			return NewRequestError(500, err)
		}
		if err == nil && validate.System != nil {
			if err = validate.System(oldSystem); err != nil {
				return err
			}
		}

		if storedTrainerId == 0 && storedSecretId == 0 {
			if err = tx.UpdateTrainerIds(system.TrainerId, system.SecretId, uuid); err != nil {
				return NewRequestError(500, err)
			}
		}

		if err = tx.UpdateAccountStats(uuid, system.GameStats, system.VoucherCounts); err != nil {
			return NewRequestError(500, fmt.Errorf("failed to update account stats: %s", err))
		}

		if err = tx.StoreSystemSave(uuid, system); err != nil {
			return NewRequestError(500, err)
		}

		if err = tx.UpdateAccountLastActivity(uuid); err != nil {
			log.Printf("failed to update account last activity: %s", err)
		}

		return nil
	})
}

// UpdateAll applies a combined system and session save submission atomically.
//
// The active client session is locked before anything is validated or written,
// so a device that lost ownership can never write, even when its request races
// with the takeover. If any validation or write fails, neither the system save
// nor the session save (nor the derived account statistics) is changed, and a
// retry with the same payload sees the pre-submission state.
func UpdateAll[T UpdateAllStore](store T, uuid []byte, clientSessionId string, slot int, system defs.SystemSaveData, session defs.SessionSaveData, validate UpdateAllValidator) error {
	if clientSessionId == "" {
		return NewRequestError(400, ErrMissingClientSession)
	}

	if slot < 0 || slot >= defs.SessionSlotCount {
		// The endpoint reported an out-of-range slot as a server-side failure
		// before this change; keep that status for compatibility.
		return NewRequestError(500, fmt.Errorf("slot id %d out of range", slot))
	}

	return store.RunSaveTransaction(func(tx SaveDataTx) error {
		err := tx.LockActiveSession(uuid, clientSessionId)
		if err != nil {
			if errors.Is(err, ErrSessionNotActive) {
				return err
			}

			return NewRequestError(500, err)
		}

		storedTrainerId, storedSecretId, err := tx.FetchTrainerIds(uuid)
		if err != nil {
			return NewRequestError(500, err)
		}

		if validate.Ids != nil {
			err = validate.Ids(storedTrainerId, storedSecretId)
			if err != nil {
				return err
			}
		}

		oldSystem, err := tx.GetSystemSave(uuid)
		if err != nil && !errors.Is(err, ErrSaveNotExist) {
			return NewRequestError(500, err)
		}
		if err == nil && validate.System != nil {
			err = validate.System(oldSystem)
			if err != nil {
				return err
			}
		}

		oldSession, err := tx.GetSessionSave(uuid, slot)
		if err != nil && !errors.Is(err, ErrSaveNotExist) {
			return NewRequestError(500, err)
		}
		if err == nil && validate.Session != nil {
			err = validate.Session(oldSession)
			if err != nil {
				return err
			}
		}

		// Every check passed; from here on the transaction only writes.

		if system.TrainerId == 0 && system.SecretId == 0 {
			return NewRequestError(500, ErrInvalidSystemData)
		}

		// IDs are created together with the first accepted save, so a rejected
		// submission never leaves a half-initialized account behind.
		if storedTrainerId == 0 && storedSecretId == 0 {
			err = tx.UpdateTrainerIds(system.TrainerId, system.SecretId, uuid)
			if err != nil {
				return NewRequestError(500, err)
			}
		}

		err = tx.StoreSessionSave(uuid, slot, session)
		if err != nil {
			return NewRequestError(500, fmt.Errorf("failed to put session data: %s", err))
		}

		err = tx.UpdateAccountStats(uuid, system.GameStats, system.VoucherCounts)
		if err != nil {
			return NewRequestError(500, fmt.Errorf("failed to update account stats: %s", err))
		}

		err = tx.StoreSystemSave(uuid, system)
		if err != nil {
			return NewRequestError(500, err)
		}

		// A last-activity failure must not undo an otherwise valid save; the
		// original endpoints logged and continued here.
		err = tx.UpdateAccountLastActivity(uuid)
		if err != nil {
			log.Printf("failed to update account last activity: %s", err)
		}

		return nil
	})
}
