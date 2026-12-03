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

package db

import (
	"database/sql"
	"errors"
	"log"
	"os"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/pagefaultgames/rogueserver/api/savedata"
	"github.com/pagefaultgames/rogueserver/defs"
)

func useS3SystemSave() bool {
	return os.Getenv("S3_SYSTEM_BUCKET_NAME") != ""
}

// saveTransaction implements savedata.SaveDataTx on top of a database
// transaction. Statements share the transaction's row locks, which is what
// makes the active-session check and the subsequent writes atomic with respect
// to a concurrent takeover.
type saveTransaction struct {
	tx   *sql.Tx
	uuid []byte

	accountLocked bool
	trainerId     int
	secretId      int

	// S3 cannot participate in the SQL transaction, so a previous system save is
	// remembered and restored if the transaction is rolled back.
	priorSystem     *defs.SystemSaveData
	wroteSystemToS3 bool
}

var _ savedata.SaveDataTx = (*saveTransaction)(nil)

func (s *store) RunSaveTransaction(fn func(tx savedata.SaveDataTx) error) error {
	tx, err := handle.Begin()
	if err != nil {
		return err
	}

	stx := &saveTransaction{tx: tx}

	err = fn(stx)
	if err != nil {
		_ = tx.Rollback()
		stx.restoreSystemSave()
		return err
	}

	err = tx.Commit()
	if err != nil {
		_ = tx.Rollback()
		stx.restoreSystemSave()
		return err
	}

	return nil
}

// restoreSystemSave undoes a system-save write that happened outside the SQL
// transaction (the S3 backend) after the transaction itself failed.
func (s *saveTransaction) restoreSystemSave() {
	if !s.wroteSystemToS3 {
		return
	}

	var err error
	if s.priorSystem != nil {
		err = Store.StoreSystemSaveDataS3(s.uuid, *s.priorSystem)
	} else {
		err = Store.DeleteSystemSaveFromS3(s.uuid)
	}

	if err != nil {
		// Losing the rollback means the two stores diverged; surface it loudly.
		log.Printf("failed to roll back S3 system save: %s\n", err)
	}
}

func (s *saveTransaction) ensureAccountLocked(uuid []byte) error {
	if s.accountLocked {
		return nil
	}

	// The accounts row always exists (an account is registered before it can
	// hold any save), so the lock is never on a row that a concurrent INSERT is
	// creating. That ordering matters on InnoDB: locking a missing
	// activeClientSessions row while populating its unique index deadlocks
	// against the insert that is also waiting for the accounts row lock.
	err := s.tx.QueryRow("SELECT trainerId, secretId FROM accounts WHERE uuid = ? FOR UPDATE", uuid).Scan(&s.trainerId, &s.secretId)
	if err != nil {
		return err
	}

	s.accountLocked = true

	return nil
}

func (s *saveTransaction) LockActiveSession(uuid []byte, clientSessionId string) error {
	s.uuid = uuid

	if err := s.ensureAccountLocked(uuid); err != nil {
		return err
	}

	var id string
	err := s.tx.QueryRow("SELECT clientSessionId FROM activeClientSessions WHERE uuid = ?", uuid).Scan(&id)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		_, err = s.tx.Exec("INSERT INTO activeClientSessions (uuid, clientSessionId) VALUES (?, ?)", uuid, clientSessionId)
		return err
	}

	// An empty stored ID never blocks a client, matching IsActiveSession; in
	// that case the caller adopts ownership.
	if id == "" {
		_, err = s.tx.Exec("UPDATE activeClientSessions SET clientSessionId = ? WHERE uuid = ?", clientSessionId, uuid)
		return err
	}

	if id != clientSessionId {
		return savedata.ErrSessionNotActive
	}

	return nil
}

func (s *saveTransaction) FetchTrainerIds(uuid []byte) (trainerId, secretId int, err error) {
	if err := s.ensureAccountLocked(uuid); err != nil {
		return 0, 0, err
	}

	return s.trainerId, s.secretId, nil
}

// TakeOverActiveSession is used by the session-acquisition path. It takes the
// same account lock as a save transaction, so a submission can never write
// with ownership that was simultaneously handed to another device.
func (s *saveTransaction) TakeOverActiveSession(uuid []byte, clientSessionId string) error {
	if err := s.ensureAccountLocked(uuid); err != nil {
		return err
	}

	_, err := s.tx.Exec("INSERT INTO activeClientSessions (uuid, clientSessionId) VALUES (?, ?) ON DUPLICATE KEY UPDATE clientSessionId = ?", uuid, clientSessionId, clientSessionId)

	return err
}

// ActiveSession reports whether the client owns the account, without granting
// ownership. Used when a session is read but not re-acquired.
func (s *saveTransaction) ActiveSession(uuid []byte, clientSessionId string) (bool, error) {
	var id string
	err := s.tx.QueryRow("SELECT clientSessionId FROM activeClientSessions WHERE uuid = ?", uuid).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}

		return false, err
	}

	return id == "" || id == clientSessionId, nil
}

// AcquireActiveSession implements savedata.ActiveSessionStore. Interesting
// ownership changes therefore wait for any in-flight save transaction, and a
// save transaction that follows sees the new owner.
func (s *store) AcquireActiveSession(uuid []byte, clientSessionId string) error {
	return s.runSaveTx(func(tx *saveTransaction) error {
		return tx.TakeOverActiveSession(uuid, clientSessionId)
	})
}

func (s *store) runSaveTx(fn func(tx *saveTransaction) error) error {
	return s.RunSaveTransaction(func(tx savedata.SaveDataTx) error {
		stx, ok := tx.(*saveTransaction)
		if !ok {
			return errors.New("unexpected transaction implementation")
		}

		return fn(stx)
	})
}

func (s *saveTransaction) UpdateTrainerIds(trainerId, secretId int, uuid []byte) error {
	_, err := s.tx.Exec("UPDATE accounts SET trainerId = ?, secretId = ? WHERE uuid = ?", trainerId, secretId, uuid)
	if err != nil {
		return err
	}

	s.trainerId = trainerId
	s.secretId = secretId

	return nil
}

func (s *saveTransaction) GetSystemSave(uuid []byte) (defs.SystemSaveData, error) {
	if useS3SystemSave() {
		system, err := Store.GetSystemSaveFromS3(uuid)
		var nokey *types.NoSuchKey
		if errors.As(err, &nokey) {
			return system, savedata.ErrSaveNotExist
		}
		if err != nil {
			return system, err
		}

		prior := system
		s.priorSystem = &prior

		return system, nil
	}

	system, err := readSystemSaveData(s.tx, uuid)
	if errors.Is(err, sql.ErrNoRows) {
		return system, savedata.ErrSaveNotExist
	}

	return system, err
}

func (s *saveTransaction) GetSessionSave(uuid []byte, slot int) (defs.SessionSaveData, error) {
	session, err := readSessionSaveData(s.tx, uuid, slot)
	if errors.Is(err, sql.ErrNoRows) {
		return session, savedata.ErrSaveNotExist
	}

	return session, err
}

func (s *saveTransaction) UpdateAccountStats(uuid []byte, stats defs.GameStats, voucherCounts map[string]int) error {
	return updateAccountStats(s.tx, uuid, stats, voucherCounts)
}

func (s *saveTransaction) StoreSessionSave(uuid []byte, slot int, data defs.SessionSaveData) error {
	return storeSessionSaveData(s.tx, uuid, data, slot)
}

func (s *saveTransaction) StoreSystemSave(uuid []byte, data defs.SystemSaveData) error {
	if useS3SystemSave() {
		err := Store.StoreSystemSaveDataS3(uuid, data)
		if err == nil {
			s.wroteSystemToS3 = true
		}

		return err
	}

	return storeSystemSaveData(s.tx, uuid, data)
}

func (s *saveTransaction) UpdateAccountLastActivity(uuid []byte) error {
	_, err := s.tx.Exec("UPDATE accounts SET lastActivity = UTC_TIMESTAMP() WHERE uuid = ?", uuid)
	return err
}
