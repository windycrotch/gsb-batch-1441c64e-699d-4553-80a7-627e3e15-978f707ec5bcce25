/*
 * SPDX-License-Identifier: Apache-2.0
 * Copyright 2021 The LibreGraph Authors.
 */

package handler

import (
	"context"

	"github.com/libregraph/idm/pkg/ldapserver"
)

// Interface for handlers.
type Handler interface {
	ldapserver.Adder
	ldapserver.Binder
	ldapserver.Deleter
	ldapserver.Modifier
	ldapserver.PasswordUpdater
	ldapserver.Renamer
	ldapserver.Searcher
	ldapserver.Closer

	WithContext(context.Context) Handler
	Reload(context.Context) error
}

// Interface for middlewares.
type Middleware interface {
	WithHandler(next Handler) Handler
}

// ReloadPreparer is an optional interface for handlers which support a two
// phase reload. Prepare must build a new complete snapshot without publishing
// it; the returned commit publishes that snapshot. This lets a middleware
// chain apply a reload atomically: nothing is published unless all handlers
// prepared successfully.
type ReloadPreparer interface {
	PrepareReload(context.Context) (commit func(), err error)
}
