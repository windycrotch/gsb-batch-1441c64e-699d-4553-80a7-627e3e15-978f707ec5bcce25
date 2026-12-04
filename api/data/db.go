package data

import (
	"fmt"
	"sync"

	"github.com/alfg/openencoder/api/config"
	"github.com/alfg/openencoder/api/logging"
	"github.com/jmoiron/sqlx"

	_ "github.com/lib/pq" // Postgres driver.
)

const (
	driverName = "postgres"
)

var (
	connectionString string
	connectOnce      sync.Once
	log              = logging.Log
	connectionFormat = "host=%s port=%d user=%s password=%s dbname=%s sslmode=disable"
)

// ConnectDB opens a new database handle for the caller.
//
// Each call returns an independent pool that the caller owns and closes. This
// matters for concurrent job control: cancel, restart and worker transitions
// run in parallel goroutines, and sharing a single global handle would let one
// request close the connection another is still using.
func ConnectDB() (*sqlx.DB, error) {
	connectOnce.Do(func() {
		connectionString = fmt.Sprintf(
			connectionFormat,
			config.Get().DatabaseHost,
			config.Get().DatabasePort,
			config.Get().DatabaseUser,
			config.Get().DatabasePassword,
			config.Get().DatabaseName,
		)
	})

	db, err := sqlx.Connect(driverName, connectionString)
	if err != nil {
		log.Errorf("connect database: %v", err)
		return nil, err
	}
	return db, nil
}
