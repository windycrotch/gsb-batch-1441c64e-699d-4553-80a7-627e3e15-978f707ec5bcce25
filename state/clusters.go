// Copyright (c) 2017 Uber Technologies, Inc.
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.

package state

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/uber/storagetapper/db"
	"github.com/uber/storagetapper/log"
	"github.com/uber/storagetapper/util"
)

// clusterTypeAPI is the connection type assigned to cluster records created
// through the /cluster HTTP API. The clusters table primary key is
// (name, type); the API has always registered the default 'slave' type.
const clusterTypeAPI = "slave"

// Lifecycle errors returned by the cluster registration state layer. The HTTP
// handler maps them to readable status codes instead of collapsing every
// failure into 500.
var (
	// ErrClusterConflict means a cluster name is already registered with
	// coordinates (host/port/user) that differ from the requested ones.
	// The existing record is never overwritten.
	ErrClusterConflict = errors.New("cluster registration conflict: name already registered with different host, port or user")

	// ErrClusterInUse means a cluster cannot be deleted while active table
	// registrations still reference it.
	ErrClusterInUse = errors.New("cluster is in use and still referenced by registered tables")
)

// clusterCoords is the identity-relevant subset of a clusters record used by
// the idempotent registration rule: same name is the same cluster, and
// host/port/user must match for a repeated registration to be a no-op success.
type clusterCoords struct {
	Host string
	Port int
	User string
}

func getClusterCoordsTx(tx *sql.Tx, name string) (clusterCoords, error) {
	var c clusterCoords
	err := tx.QueryRow("SELECT host, port, user FROM clusters WHERE name=? AND type=? FOR UPDATE",
		name, clusterTypeAPI).Scan(&c.Host, &c.Port, &c.User)
	return c, err
}

func coordsEqual(existing clusterCoords, ci *db.Addr) bool {
	return existing.Host == ci.Host &&
		existing.User == ci.User &&
		existing.Port == int(ci.Port)
}

func clusterConflictError(ci *db.Addr, existing clusterCoords) error {
	return fmt.Errorf("%w: name=%q existing {host=%q port=%d user=%q} requested {host=%q port=%d user=%q}",
		ErrClusterConflict, ci.Name,
		existing.Host, existing.Port, existing.User,
		ci.Host, int(ci.Port), ci.User)
}

// InsertClusterInfo adds connection information for the cluster "name" to state.
//
// Repeated registration of the same cluster name is idempotent when host,
// port and user are exactly equal to the stored record: the call returns nil
// and no row is added or modified. When any of host/port/user differs the call
// returns ErrClusterConflict without touching the existing record.
//
// The check and the insert run in a single transaction, so concurrent
// registrations of the same name converge to the same rule instead of
// producing duplicate or half-written records.
func InsertClusterInfo(ci *db.Addr) error {
	tx, err := mgr.conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := getClusterCoordsTx(tx, ci.Name)
	switch {
	case err == nil:
		if coordsEqual(existing, ci) {
			log.Debugf("Cluster already registered with identical coordinates, idempotent no-op: name:%v Host:%v Port:%v User:%v",
				ci.Name, ci.Host, ci.Port, ci.User)
			return tx.Commit()
		}
		return clusterConflictError(ci, existing)
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}

	if _, err = tx.Exec("INSERT INTO clusters(name,host,port,user,password,type) VALUES(?, ?, ?, ?, ?, ?)",
		ci.Name, ci.Host, ci.Port, ci.User, ci.Pwd, clusterTypeAPI); err != nil {
		if !isDuplicateKeyErr(err) {
			log.E(err)
			return err
		}

		// A concurrent registration won the unique-key race. Re-read the
		// committed row with a locking read and apply the same idempotency /
		// conflict rule against it.
		existing, rerr := getClusterCoordsTx(tx, ci.Name)
		if rerr != nil {
			return rerr
		}
		if coordsEqual(existing, ci) {
			log.Debugf("Cluster registered concurrently with identical coordinates, idempotent no-op: name:%v", ci.Name)
			return tx.Commit()
		}
		return clusterConflictError(ci, existing)
	}

	log.Debugf("Cluster added: name:%v Host:%v Port:%v User:%v", ci.Name, ci.Host, ci.Port, ci.User)
	return tx.Commit()
}

// clusterReferencesTx returns the number of active (not deregistered) table
// registrations referencing the cluster and a short human-readable list of
// them, used to explain why deletion is refused.
func clusterReferencesTx(tx *sql.Tx, name string) (int, string, error) {
	var cnt int
	if err := tx.QueryRow(
		"SELECT COUNT(*) FROM registrations WHERE cluster=? AND deleted_at IS NULL", name).Scan(&cnt); err != nil {
		return 0, "", err
	}
	if cnt == 0 {
		return 0, "", nil
	}

	rows, err := tx.Query("SELECT service, db, table_name FROM registrations "+
		"WHERE cluster=? AND deleted_at IS NULL ORDER BY id LIMIT 5", name)
	if err != nil {
		return cnt, "", err
	}
	defer func() { log.E(rows.Close()) }()

	refs := make([]string, 0, 5)
	for rows.Next() {
		var service, dbName, table string
		if err := rows.Scan(&service, &dbName, &table); err != nil {
			return cnt, "", err
		}
		refs = append(refs, fmt.Sprintf("service=%s db=%s table=%s", service, dbName, table))
	}
	if err := rows.Err(); err != nil {
		return cnt, "", err
	}
	return cnt, strings.Join(refs, "; "), nil
}

// DeleteClusterInfo deletes cluster connection info and its replication
// position from the state database in a single transaction.
//
// Deletion is refused with ErrClusterInUse while active table registrations
// reference the cluster. When there are no references the clusters rows and
// the cluster_state row are removed together, so a concurrent position
// query can only observe the complete pre-delete position or a not-found
// result, never a half-deleted or stale view. Deleting an unknown cluster name
// is a successful no-op (idempotent).
func DeleteClusterInfo(name string) error {
	tx, err := mgr.conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Lock the cluster rows (if any) to serialize lifecycle operations on
	// the same name with concurrent registrations/deletions.
	var locked string
	if err := tx.QueryRow("SELECT name FROM clusters WHERE name=? FOR UPDATE", name).Scan(&locked); err != nil &&
		!errors.Is(err, sql.ErrNoRows) {
		return err
	}

	refCount, refs, err := clusterReferencesTx(tx, name)
	if err != nil {
		return err
	}
	if refCount > 0 {
		return fmt.Errorf("%w: cluster %q is referenced by %d registered table(s) [%s]; "+
			"deregister the tables through /table before deleting the cluster",
			ErrClusterInUse, name, refCount, refs)
	}

	if _, err := tx.Exec("DELETE FROM clusters WHERE name=?", name); err != nil {
		log.E(err)
		return err
	}
	// Remove the saved GTID/seqno together with the registration so that pos
	// after the commit reports 404 instead of returning the old position.
	if _, err := tx.Exec("DELETE FROM cluster_state WHERE cluster=?", name); err != nil {
		log.E(err)
		return err
	}

	if err := tx.Commit(); err != nil {
		log.E(err)
		return err
	}

	log.Debugf("Cluster deleted: %+v", name)
	return nil
}

//GetClusterInfo lists cluster connection info from state database
func GetClusterInfo(cond string, args ...interface{}) ([]db.Addr, error) {
	log.Debugf("List clusters %v", cond)
	rows, err := util.QuerySQL(mgr.conn, "SELECT name,host,port,user,password FROM clusters "+cond, args...)
	if err != nil {
		return nil, err
	}
	defer func() { log.E(rows.Close()) }()
	res := make([]db.Addr, 0)
	var r db.Addr
	for rows.Next() {
		if err := rows.Scan(&r.Name, &r.Host, &r.Port, &r.User, &r.Pwd); err != nil {
			return nil, err
		}
		res = append(res, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return res, nil
}

func selectCluster(a *db.Addr, connType db.ConnectionType) error {
	query := "SELECT name,host,port,user,password FROM clusters WHERE name=? AND type=?"
	return util.QueryRowSQL(mgr.conn, query, a.Name, connType.String()).Scan(&a.Name, &a.Host, &a.Port, &a.User, &a.Pwd)
}

//ConnectInfoGet resolves database address using state clusters table
//If no Slaves we need to fall back to master
func ConnectInfoGet(l *db.Loc, connType db.ConnectionType) (*db.Addr, error) {
	var a db.Addr

	//FIXME: Add connection type to info in state

	if mgr.conn == nil {
		log.Debugf("State hasn't been initialized yet")
		return nil, nil
	}

	a.Name = l.Cluster
	if l.Cluster == "" {
		err := util.QueryRowSQL(mgr.conn, "SELECT cluster FROM state WHERE service=? AND db=?", l.Service,
			l.Name).Scan(&a.Name)
		if err != nil && err != sql.ErrNoRows {
			log.E(err)
			return nil, err
		}
		if a.Name != "" {
			log.Debugf("Cluster name resolved from state: %v by service=%v, db=%v, connType=%v", a.Name, l.Service,
				l.Name, connType)
		}
	}

	err := selectCluster(&a, connType)
	//If the connection type is not available then check if the other type is
	if err == sql.ErrNoRows && connType == db.Slave {
		err = selectCluster(&a, db.Master)
	} else if err == sql.ErrNoRows && connType == db.Master {
		err = selectCluster(&a, db.Slave)
	}

	if err == sql.ErrNoRows {
		return nil, nil
	}

	if log.E(err) {
		return nil, err
	}

	if l.Cluster != "" && a.Name != l.Cluster {
		log.Errorf("Cluster name mismatch, given: %v, in state %v", l.Cluster, a.Name)
		return nil, nil
	}

	a.DB = l.Name

	return &a, nil
}
