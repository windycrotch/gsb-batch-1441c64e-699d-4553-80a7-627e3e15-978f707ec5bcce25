// Copyright (c) 2014-2019 Ludovic Fauvet
// Licensed under the MIT license

//go:build integration

package testing

import (
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/gomodule/redigo/redis"
)

// RedisPool is a minimal redis pool exposing Get()/UnblockedGet()/Close(),
// matching the interfaces.Redis contract used by the application.
type RedisPool struct {
	*redis.Pool
}

// UnblockedGet returns a connection without any readiness check. It is
// equivalent to Get() here since the pool has no upgrade step.
func (p *RedisPool) UnblockedGet() redis.Conn {
	return p.Pool.Get()
}

// IntegrationRedis returns a Redis pool connected to a real server, or skips
// the test when no server is configured.
//
// The address is read from MIRRORBITS_TEST_REDIS (default: 127.0.0.1:6379) and
// the database index from MIRRORBITS_TEST_REDIS_DB (default: 15). The database
// is flushed at the beginning of each test so tests do not interfere with each
// other.
func IntegrationRedis(t *testing.T) *RedisPool {
	t.Helper()

	addr := os.Getenv("MIRRORBITS_TEST_REDIS")
	if addr == "" {
		addr = "127.0.0.1:6379"
	}
	db := 15
	if v := os.Getenv("MIRRORBITS_TEST_REDIS_DB"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			db = n
		}
	}

	pool := &redis.Pool{
		MaxIdle:     4,
		IdleTimeout: 30 * time.Second,
		Dial: func() (redis.Conn, error) {
			c, err := redis.Dial("tcp", addr,
				redis.DialConnectTimeout(2*time.Second),
				redis.DialReadTimeout(2*time.Second),
				redis.DialWriteTimeout(2*time.Second))
			if err != nil {
				return nil, err
			}
			if _, err := c.Do("SELECT", db); err != nil {
				c.Close()
				return nil, err
			}
			return c, nil
		},
	}
	t.Cleanup(func() { pool.Close() })

	// Probe the server: skip when it is unreachable or still loading.
	conn := pool.Get()
	if err := conn.Err(); err != nil {
		conn.Close()
		t.Skipf("skipping integration test: cannot connect to Redis at %s: %s", addr, err)
	}
	if _, err := conn.Do("PING"); err != nil {
		conn.Close()
		t.Skipf("skipping integration test: Redis is not ready: %s", err)
	}
	if _, err := conn.Do("FLUSHDB"); err != nil {
		conn.Close()
		t.Skipf("skipping integration test: cannot flush Redis: %s", err)
	}
	conn.Close()

	return &RedisPool{Pool: pool}
}
