/*
 * SPDX-License-Identifier: Apache-2.0
 * Copyright 2021 The LibreGraph Authors.
 */

package ldif

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/go-ldap/ldap/v3"
	"github.com/sirupsen/logrus"

	"github.com/libregraph/idm/pkg/ldapserver"
	"github.com/libregraph/idm/server/handler"
)

type ldifMiddleware struct {
	logger  logrus.FieldLogger
	fn      string
	options *Options

	baseDN string

	gates   *ReloadGates
	current atomic.Value

	next handler.Handler
}

var _ handler.Handler = (*ldifMiddleware)(nil) // Verify that *configHandler implements handler.Handler.
var _ handler.ReloadPreparer = (*ldifMiddleware)(nil)

func NewLDIFMiddleware(logger logrus.FieldLogger, fn string, options *Options) (handler.Middleware, error) {
	if fn == "" {
		return nil, fmt.Errorf("file name is empty")
	}
	if options.BaseDN == "" {
		return nil, fmt.Errorf("base dn is empty")
	}

	fn, err := filepath.Abs(fn)
	if err != nil {
		return nil, err
	}
	logger = logger.WithField("fn", fn)

	h := &ldifMiddleware{
		logger:  logger,
		fn:      fn,
		options: options,

		baseDN: strings.ToLower(options.BaseDN),

		gates: reloadGatesFor(options),
	}

	err = h.open()
	if err != nil {
		return nil, err
	}

	return h, nil
}

// buildValue parses the configured LDIF source into a complete snapshot
// without publishing it.
func (h *ldifMiddleware) buildValue() (*ldifMemoryValue, error) {
	if !strings.EqualFold(h.options.BaseDN, h.baseDN) {
		return nil, fmt.Errorf("mismatched BaseDN")
	}

	options := *h.options
	options.templateBasePath = filepath.Dir(h.fn)

	h.logger.Debugln("loading LDIF")
	l, err := parseLDIFFile(h.fn, &options)
	if err != nil {
		return nil, err
	}

	t, err := treeFromLDIF(l, nil, &options)
	if err != nil {
		return nil, err
	}

	// Store parsed data as memory value.
	return &ldifMemoryValue{
		l: l,
		t: t,
	}, nil
}

func (h *ldifMiddleware) open() error {
	return h.Reload(context.Background())
}

// PrepareReload builds a new complete snapshot without publishing it.
func (h *ldifMiddleware) PrepareReload(ctx context.Context) (func(), error) {
	value, err := h.buildValue()
	if err != nil {
		return nil, err
	}

	return func() {
		h.current.Store(value)

		h.logger.WithFields(logrus.Fields{
			"version":       value.l.Version,
			"entries_count": len(value.l.Entries),
			"tree_length":   value.t.Len(),
			"base_dn":       h.options.BaseDN,
		}).Debugln("loaded LDIF")
	}, nil
}

func (h *ldifMiddleware) load() *ldifMemoryValue {
	h.gates.RW.RLock()
	defer h.gates.RW.RUnlock()

	value := h.current.Load()
	return value.(*ldifMemoryValue)
}

func (h *ldifMiddleware) WithHandler(next handler.Handler) handler.Handler {
	h.next = next

	return h
}

func (h *ldifMiddleware) WithContext(ctx context.Context) handler.Handler {
	if ctx == nil {
		panic("nil context")
	}

	// Build a new value instead of copying the struct: an atomic.Value must
	// not be copied after first use. Carry over the current snapshot so this
	// copy can serve binds immediately.
	h2 := &ldifMiddleware{
		logger:  h.logger,
		fn:      h.fn,
		options: h.options,

		baseDN: h.baseDN,

		gates: h.gates,

		next: h.next.WithContext(ctx),
	}
	h2.current.Store(h.load())
	return h2
}

// Reload applies a two phase reload: it prepares its own binding snapshot and
// asks the next handler to prepare its snapshot. Only when both preparations
// succeed are the new snapshots published together (while holding the gates
// write lock), so a bind and a search which start after the reload see the
// same new data. If any preparation fails, nothing is published and the
// previous complete snapshots stay active.
func (h *ldifMiddleware) Reload(ctx context.Context) error {
	// Serialize the whole chain: prepare both snapshots first, then publish.
	h.gates.Mu.Lock()
	defer h.gates.Mu.Unlock()

	commit, err := h.PrepareReload(ctx)
	if err != nil {
		h.logger.WithError(err).Errorln("LDIF config reload failed, keeping previous snapshot")
		return err
	}

	if h.next == nil {
		// Used before a next handler has been attached (for example during
		// construction). Only this middleware's snapshot exists.
		h.gates.RW.Lock()
		commit()
		h.gates.RW.Unlock()
		return nil
	}

	if preparer, ok := h.next.(handler.ReloadPreparer); ok {
		nextCommit, nextErr := preparer.PrepareReload(ctx)
		if nextErr != nil {
			h.logger.WithError(nextErr).Errorln("LDIF reload failed, keeping previous snapshot")
			return nextErr
		}

		// Publish both new snapshots under the write gate, so concurrent
		// readers see either the old pair or the new pair, never a mix.
		h.gates.RW.Lock()
		commit()
		nextCommit()
		h.gates.RW.Unlock()
		return nil
	}

	if err := h.next.Reload(ctx); err != nil {
		h.logger.WithError(err).Errorln("LDIF reload failed, keeping previous snapshot")
		return err
	}

	h.gates.RW.Lock()
	commit()
	h.gates.RW.Unlock()
	return nil
}

func (h *ldifMiddleware) Add(_ string, _ *ldap.AddRequest, _ net.Conn) (ldapserver.LDAPResultCode, error) {
	return ldap.LDAPResultUnwillingToPerform, errors.New("unsupported operation")
}

func (h *ldifMiddleware) Bind(bindDN, bindSimplePw string, conn net.Conn) (resultCode ldapserver.LDAPResultCode, err error) {
	bindDN = strings.ToLower(bindDN)

	if bindSimplePw == "" { // Empty password means anonymous bind.
		return h.next.Bind(bindDN, bindSimplePw, conn)
	}

	current := h.load()

	entryRecord, found := current.t.Get([]byte(bindDN))
	if found {
		logger := h.logger.WithFields(logrus.Fields{
			"bind_dn":     bindDN,
			"remote_addr": conn.RemoteAddr().String(),
		})

		if !strings.HasSuffix(bindDN, h.baseDN) {
			err := fmt.Errorf("the BindDN is not in our BaseDN %s", h.baseDN)
			logger.WithError(err).Infoln("ldap bind error")
			return ldap.LDAPResultInvalidCredentials, nil
		}

		if err := entryRecord.(*ldifEntry).validatePassword(bindSimplePw); err != nil {
			logger.WithError(err).Infoln("bind error")
			return ldap.LDAPResultInvalidCredentials, nil
		}

		return ldap.LDAPResultSuccess, nil
	}

	return h.next.Bind(bindDN, bindSimplePw, conn)
}

func (h *ldifMiddleware) Delete(_ string, _ *ldap.DelRequest, _ net.Conn) (ldapserver.LDAPResultCode, error) {
	return ldap.LDAPResultUnwillingToPerform, errors.New("unsupported operation")
}

func (h *ldifMiddleware) Modify(_ string, _ *ldap.ModifyRequest, _ net.Conn) (ldapserver.LDAPResultCode, error) {
	return ldap.LDAPResultUnwillingToPerform, errors.New("unsupported operation")
}

func (h *ldifMiddleware) ModifyDN(_ string, _ *ldap.ModifyDNRequest, _ net.Conn) (ldapserver.LDAPResultCode, error) {
	return ldap.LDAPResultUnwillingToPerform, errors.New("unsupported operation")
}

func (h *ldifMiddleware) ModifyPasswordExop(_ string, _ *ldap.PasswordModifyRequest, _ net.Conn) (ldapserver.LDAPResultCode, error) {
	return ldap.LDAPResultUnwillingToPerform, errors.New("unsupported operation")
}

func (h *ldifMiddleware) Search(bindDN string, searchReq *ldap.SearchRequest, conn net.Conn) (result ldapserver.ServerSearchResult, err error) {
	return h.next.Search(bindDN, searchReq, conn)
}

func (h *ldifMiddleware) Close(bindDN string, conn net.Conn) error {
	return h.next.Close(bindDN, conn)
}
