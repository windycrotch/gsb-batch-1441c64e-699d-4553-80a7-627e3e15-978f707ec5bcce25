//go:build dbtest
// +build dbtest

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

// The dbtest build tag provides the hooks that the integration tests need to
// drive the real storage path without widening the production API.
package db

import (
	"database/sql"
	"encoding/gob"
	"os"

	"github.com/pagefaultgames/rogueserver/defs"
)

func init() {
	// The save blobs are gob-encoded and GameStats is an interface field, so
	// gob needs the concrete map type registered before it can encode it.
	gob.Register(map[string]any{})
}

// OpenForTests binds the package's global handle to the test DSN.
func OpenForTests(dsn string) error {
	var err error

	handle, err = sql.Open("mysql", dsn)
	if err != nil {
		return err
	}

	// S3-backed system saves must not leak into the SQL tests.
	os.Unsetenv("S3_SYSTEM_BUCKET_NAME")

	return nil
}

// CreateTestSchema installs the tables this test package needs, mirroring the
// devsetup DDL but without any S3 conditional.
func CreateTestSchema() error {
	return runTestDDL(`CREATE TABLE IF NOT EXISTS accounts (
		       uuid BINARY(16) NOT NULL PRIMARY KEY,
		       username VARCHAR(16) UNIQUE NOT NULL,
		       hash BINARY(32) NOT NULL,
		       salt BINARY(16) NOT NULL,
		       registered TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		       lastLoggedIn TIMESTAMP NULL DEFAULT NULL,
		       lastActivity TIMESTAMP NULL DEFAULT NULL,
		       banned TINYINT(1) NOT NULL DEFAULT 0,
		       trainerId SMALLINT(5) UNSIGNED DEFAULT 0,
		       secretId SMALLINT(5) UNSIGNED DEFAULT 0,
		       discordId VARCHAR(32) UNIQUE DEFAULT NULL,
		       googleId VARCHAR(32) UNIQUE DEFAULT NULL
	       )`,
		`CREATE TABLE IF NOT EXISTS accountStats (
		       uuid BINARY(16) NOT NULL PRIMARY KEY,
		       playTime INT(11) NOT NULL DEFAULT 0,
		       battles INT(11) NOT NULL DEFAULT 0,
		       classicSessionsPlayed INT(11) NOT NULL DEFAULT 0,
		       sessionsWon INT(11) NOT NULL DEFAULT 0,
		       highestEndlessWave INT(11) NOT NULL DEFAULT 0,
		       highestLevel INT(11) NOT NULL DEFAULT 0,
		       pokemonSeen INT(11) NOT NULL DEFAULT 0,
		       pokemonDefeated INT(11) NOT NULL DEFAULT 0,
		       pokemonCaught INT(11) NOT NULL DEFAULT 0,
		       pokemonHatched INT(11) NOT NULL DEFAULT 0,
		       eggsPulled INT(11) NOT NULL DEFAULT 0,
		       regularVouchers INT(11) NOT NULL DEFAULT 0,
		       plusVouchers INT(11) NOT NULL DEFAULT 0,
		       premiumVouchers INT(11) NOT NULL DEFAULT 0,
		       goldenVouchers INT(11) NOT NULL DEFAULT 0,
		       CONSTRAINT accountStatsTest_ibfk_1 FOREIGN KEY (uuid) REFERENCES accounts (uuid) ON DELETE CASCADE ON UPDATE CASCADE
	       )`,
		`CREATE TABLE IF NOT EXISTS sessionSaveData (
		       uuid BINARY(16),
		       slot TINYINT,
		       data LONGBLOB,
		       timestamp TIMESTAMP NULL DEFAULT NULL,
		       PRIMARY KEY (uuid, slot),
		       CONSTRAINT sessionSaveDataTest_ibfk_1 FOREIGN KEY (uuid) REFERENCES accounts (uuid) ON DELETE CASCADE ON UPDATE CASCADE
	       )`,
		`CREATE TABLE IF NOT EXISTS systemSaveData (
		       uuid BINARY(16) PRIMARY KEY,
		       data LONGBLOB,
		       timestamp TIMESTAMP NULL DEFAULT NULL,
		       CONSTRAINT systemSaveDataTest_ibfk_1 FOREIGN KEY (uuid) REFERENCES accounts (uuid) ON DELETE CASCADE ON UPDATE CASCADE
	       )`,
		`CREATE TABLE IF NOT EXISTS activeClientSessions (
		       uuid BINARY(16) NOT NULL PRIMARY KEY,
		       clientSessionId VARCHAR(32) NOT NULL,
		       CONSTRAINT activeClientSessionsTest_ibfk_1 FOREIGN KEY (uuid) REFERENCES accounts (uuid) ON DELETE CASCADE ON UPDATE CASCADE
	       )`,
	)
}

func runTestDDL(queries ...string) error {
	for _, query := range queries {
		_, err := handle.Exec(query)
		if err != nil {
			return err
		}
	}

	return nil
}

// ResetTestAccount clears the account and installs the supplied initial state.
func ResetTestAccount(uuid []byte, username string, system *defs.SystemSaveData, session *defs.SessionSaveData, active string) error {
	statements := []string{
		`DELETE FROM sessionSaveData WHERE uuid = ?`,
		`DELETE FROM systemSaveData WHERE uuid = ?`,
		`DELETE FROM activeClientSessions WHERE uuid = ?`,
		`DELETE FROM accountStats WHERE uuid = ?`,
		`DELETE FROM accounts WHERE uuid = ?`,
	}

	for _, statement := range statements {
		_, err := handle.Exec(statement, uuid)
		if err != nil {
			return err
		}
	}

	_, err := handle.Exec(`INSERT INTO accounts (uuid, username, hash, salt, registered) VALUES (?, ?, ?, ?, UTC_TIMESTAMP())`, uuid, username, make([]byte, 32), make([]byte, 16))
	if err != nil {
		return err
	}

	if system != nil {
		_, err = handle.Exec(`UPDATE accounts SET trainerId = ?, secretId = ? WHERE uuid = ?`, system.TrainerId, system.SecretId, uuid)
		if err != nil {
			return err
		}

		err = storeSystemSaveData(handle, uuid, *system)
		if err != nil {
			return err
		}
	}

	if session != nil {
		err = storeSessionSaveData(handle, uuid, *session, 0)
		if err != nil {
			return err
		}
	}

	if active != "" {
		_, err = handle.Exec(`INSERT INTO activeClientSessions (uuid, clientSessionId) VALUES (?, ?)`, uuid, active)
		if err != nil {
			return err
		}
	}

	return nil
}

// ReadTestSessionSave exposes a stored session save to the tests.
func ReadTestSessionSave(uuid []byte, slot int) (defs.SessionSaveData, error) {
	return readSessionSaveData(handle, uuid, slot)
}

// ReadTestSystemSave exposes a stored system save to the tests.
func ReadTestSystemSave(uuid []byte) (defs.SystemSaveData, error) {
	return readSystemSaveData(handle, uuid)
}

// DropTestTable removes a table so a later write to it fails inside a
// transaction, exercising the rollback path.
func DropTestTable(table string) error {
	_, err := handle.Exec(`DROP TABLE ` + table)

	return err
}

// RestoreTestTable recreates the schema after DropTestTable.
func RestoreTestTable() error {
	return CreateTestSchema()
}

// BreakSystemSaveWrites makes every write to the system save fail without
// destroying the existing row, simulating a transient storage error.
func BreakSystemSaveWrites() error {
	_, err := handle.Exec("CREATE TRIGGER systemSaveData_failBeforeInsert BEFORE INSERT ON systemSaveData FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'injected write failure'")

	return err
}

// AllowSystemSaveWrites removes the failure trigger installed by
// BreakSystemSaveWrites.
func AllowSystemSaveWrites() error {
	_, err := handle.Exec("DROP TRIGGER IF EXISTS systemSaveData_failBeforeInsert")

	return err
}
