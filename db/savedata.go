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
	"bytes"
	"encoding/gob"

	"github.com/klauspost/compress/zstd"
	"github.com/pagefaultgames/rogueserver/defs"
)

func (s *store) TryAddSeedCompletion(uuid []byte, seed string, mode int) (bool, error) {
	var count int
	err := handle.QueryRow("SELECT COUNT(*) FROM dailyRunCompletions WHERE uuid = ? AND seed = ?", uuid, seed).Scan(&count)
	if err != nil {
		return false, err
	} else if count > 0 {
		return false, nil
	}

	_, err = handle.Exec("INSERT INTO dailyRunCompletions (uuid, seed, mode, timestamp) VALUES (?, ?, ?, UTC_TIMESTAMP())", uuid, seed, mode)
	if err != nil {
		return false, err
	}

	return true, nil
}

func (s *store) ReadSeedCompleted(uuid []byte, seed string) (bool, error) {
	var count int
	err := handle.QueryRow("SELECT COUNT(*) FROM dailyRunCompletions WHERE uuid = ? AND seed = ?", uuid, seed).Scan(&count)
	if err != nil {
		return false, err
	}

	return count > 0, nil
}

func readSystemSaveData(ex rowExecutor, uuid []byte) (defs.SystemSaveData, error) {
	var system defs.SystemSaveData

	var data []byte
	err := ex.QueryRow("SELECT data FROM systemSaveData WHERE uuid = ?", uuid).Scan(&data)
	if err != nil {
		return system, err
	}

	return decodeSystemSaveData(data)
}

func decodeSystemSaveData(data []byte) (defs.SystemSaveData, error) {
	var system defs.SystemSaveData

	zr, err := zstd.NewReader(bytes.NewReader(data))
	if err != nil {
		return system, err
	}

	defer zr.Close()

	err = gob.NewDecoder(zr).Decode(&system)
	if err != nil {
		return system, err
	}

	return system, nil
}

func encodeSystemSaveData(data defs.SystemSaveData) ([]byte, error) {
	buf := new(bytes.Buffer)

	zw, err := zstd.NewWriter(buf)
	if err != nil {
		return nil, err
	}

	err = gob.NewEncoder(zw).Encode(data)
	if err != nil {
		return nil, err
	}

	err = zw.Close()
	if err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

func storeSystemSaveData(ex rowExecutor, uuid []byte, data defs.SystemSaveData) error {
	buf, err := encodeSystemSaveData(data)
	if err != nil {
		return err
	}

	_, err = ex.Exec("REPLACE INTO systemSaveData (uuid, data, timestamp) VALUES (?, ?, UTC_TIMESTAMP())", uuid, buf)
	if err != nil {
		return err
	}

	return nil
}

func (s *store) ReadSystemSaveData(uuid []byte) (defs.SystemSaveData, error) {
	return readSystemSaveData(handle, uuid)
}

func (s *store) StoreSystemSaveData(uuid []byte, data defs.SystemSaveData) error {
	return storeSystemSaveData(handle, uuid, data)
}

func (s *store) DeleteSystemSaveData(uuid []byte) error {
	_, err := handle.Exec("DELETE FROM systemSaveData WHERE uuid = ?", uuid)
	if err != nil {
		return err
	}

	return nil
}

func readSessionSaveData(ex rowExecutor, uuid []byte, slot int) (defs.SessionSaveData, error) {
	var session defs.SessionSaveData

	var data []byte
	err := ex.QueryRow("SELECT data FROM sessionSaveData WHERE uuid = ? AND slot = ?", uuid, slot).Scan(&data)
	if err != nil {
		return session, err
	}

	zr, err := zstd.NewReader(bytes.NewReader(data))
	if err != nil {
		return session, err
	}

	defer zr.Close()

	err = gob.NewDecoder(zr).Decode(&session)
	if err != nil {
		return session, err
	}

	return session, nil
}

func (s *store) ReadSessionSaveData(uuid []byte, slot int) (defs.SessionSaveData, error) {
	return readSessionSaveData(handle, uuid, slot)
}

func (s *store) GetLatestSessionSaveDataSlot(uuid []byte) (int, error) {
	var slot int
	err := handle.QueryRow("SELECT slot FROM sessionSaveData WHERE uuid = ? ORDER BY timestamp DESC, slot ASC LIMIT 1", uuid).Scan(&slot)
	if err != nil {
		return -1, err
	}

	return slot, nil
}

func storeSessionSaveData(ex rowExecutor, uuid []byte, data defs.SessionSaveData, slot int) error {
	buf := new(bytes.Buffer)

	zw, err := zstd.NewWriter(buf)
	if err != nil {
		return err
	}

	err = gob.NewEncoder(zw).Encode(data)
	if err != nil {
		return err
	}

	err = zw.Close()
	if err != nil {
		return err
	}

	_, err = ex.Exec("REPLACE INTO sessionSaveData (uuid, slot, data, timestamp) VALUES (?, ?, ?, UTC_TIMESTAMP())", uuid, slot, buf.Bytes())
	if err != nil {
		return err
	}

	return nil
}

func (s *store) StoreSessionSaveData(uuid []byte, data defs.SessionSaveData, slot int) error {
	return storeSessionSaveData(handle, uuid, data, slot)
}

func (s *store) DeleteSessionSaveData(uuid []byte, slot int) error {
	_, err := handle.Exec("DELETE FROM sessionSaveData WHERE uuid = ? AND slot = ?", uuid, slot)
	if err != nil {
		return err
	}

	return nil
}
