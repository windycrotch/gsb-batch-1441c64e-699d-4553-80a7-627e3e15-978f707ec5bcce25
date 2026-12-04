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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/go-ldap/ldap/v3"
	"github.com/go-ldap/ldif"
	"github.com/sirupsen/logrus"

	"github.com/libregraph/idm/pkg/ldapdn"
	"github.com/libregraph/idm/pkg/ldapserver"
	"github.com/libregraph/idm/server/handler"
)

// ldifState is shared between all handler copies created by WithContext so a
// reload publishes a new snapshot to every copy at once.
type ldifState struct {
	// reloadMu serializes reloads of this handler.
	reloadMu sync.Mutex

	// gates coordinates snapshot publication with the LDIF config middleware
	// when present.
	gates *ReloadGates

	// current holds the active snapshot. It is replaced atomically on a
	// successful reload so readers always observe one complete snapshot.
	current atomic.Value

	// pagings owns all simple paged search cursors.
	pagings *pagingRegistry
}

type ldifHandler struct {
	logger  logrus.FieldLogger
	fn      string
	options *Options

	baseDN                  string
	adminDN                 string
	allowLocalAnonymousBind bool

	ctx context.Context

	state *ldifState
}

var _ handler.Handler = (*ldifHandler)(nil)        // Verify that *ldifHandler implements handler.Handler.
var _ handler.ReloadPreparer = (*ldifHandler)(nil) // Verify that *ldifHandler supports two phase reloads.

func NewLDIFHandler(logger logrus.FieldLogger, fn string, options *Options) (handler.Handler, error) {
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

	h := &ldifHandler{
		logger:  logger,
		fn:      fn,
		options: options,

		allowLocalAnonymousBind: options.AllowLocalAnonymousBind,

		ctx: context.Background(),

		state: &ldifState{
			gates:   reloadGatesFor(options),
			pagings: newPagingRegistry(),
		},
	}
	if h.baseDN, err = ldapdn.ParseNormalize(options.BaseDN); err != nil {
		return nil, err
	}
	if h.adminDN, err = ldapdn.ParseNormalize(options.AdminDN); err != nil {
		return nil, err
	}

	err = h.open()
	if err != nil {
		return nil, err
	}

	return h, nil
}

// buildValue parses the configured LDIF source into a complete, immutable
// snapshot. It does not publish the snapshot; this lets reloads fail without
// disturbing the currently active data.
func (h *ldifHandler) buildValue() (*ldifMemoryValue, error) {
	if !strings.EqualFold(h.options.BaseDN, h.baseDN) {
		return nil, fmt.Errorf("mismatched BaseDN")
	}

	info, err := os.Stat(h.fn)
	if err != nil {
		return nil, fmt.Errorf("failed to open LDIF: %w", err)
	}

	var l *ldif.LDIF
	index := newIndexMapRegister()

	// Work on a local copy of the options so a reload never mutates the
	// options shared with other requests.
	options := *h.options

	if info.IsDir() {
		h.logger.Debugln("loading LDIF files from folder")
		options.templateBasePath = h.fn
		var parseErrors []error
		l, parseErrors, err = parseLDIFDirectory(h.fn, &options)
		if err != nil {
			return nil, err
		}
		if len(parseErrors) > 0 {
			for _, parseErr := range parseErrors {
				h.logger.WithError(parseErr).Errorln("LDIF error")
			}
			return nil, fmt.Errorf("error in LDIF files")
		}
	} else {
		h.logger.Debugln("loading LDIF")
		options.templateBasePath = filepath.Dir(h.fn)
		l, err = parseLDIFFile(h.fn, &options)
		if err != nil {
			return nil, err
		}
	}

	t, err := treeFromLDIF(l, index, &options)
	if err != nil {
		return nil, err
	}

	// Build the memory value off to the side; it is only published once fully
	// constructed.
	return &ldifMemoryValue{
		l: l,
		t: t,

		index:      index,
		indexCount: len(index),
	}, nil
}

// open builds and publishes a new snapshot. Nothing is replaced before the
// build has fully succeeded, so a failed load or reload keeps the previous
// complete snapshot active.
func (h *ldifHandler) open() error {
	return h.Reload(h.ctx)
}

// PrepareReload builds a new complete snapshot without publishing it. The
// returned commit publishes the snapshot atomically. It is used by the LDIF
// config middleware to publish a reload together with this handler.
func (h *ldifHandler) PrepareReload(ctx context.Context) (func(), error) {
	h.state.reloadMu.Lock()
	defer h.state.reloadMu.Unlock()

	return h.prepareReload()
}

// prepareReload builds a new snapshot without publishing it. The caller must
// hold reloadMu.
func (h *ldifHandler) prepareReload() (func(), error) {
	value, err := h.buildValue()
	if err != nil {
		return nil, err
	}

	return func() {
		h.state.current.Store(value)

		h.logger.WithFields(logrus.Fields{
			"version":       value.l.Version,
			"entries_count": len(value.l.Entries),
			"tree_length":   value.t.Len(),
			"base_dn":       h.options.BaseDN,
			"indexes":       value.indexCount,
		}).Debugln("loaded LDIF")
	}, nil
}

func (h *ldifHandler) load() *ldifMemoryValue {
	h.state.gates.RW.RLock()
	defer h.state.gates.RW.RUnlock()

	value := h.state.current.Load()
	return value.(*ldifMemoryValue)
}

func (h *ldifHandler) WithContext(ctx context.Context) handler.Handler {
	if ctx == nil {
		panic("nil context")
	}

	h2 := &ldifHandler{
		logger:  h.logger,
		fn:      h.fn,
		options: h.options,

		baseDN:                  h.baseDN,
		adminDN:                 h.adminDN,
		allowLocalAnonymousBind: h.allowLocalAnonymousBind,

		ctx: ctx,

		state: h.state,
	}
	// Cancel all paging cursors as soon as the server context ends, so
	// shutdown never waits for paging timeouts.
	h2.state.pagings.watch(ctx)
	return h2
}

func (h *ldifHandler) Reload(ctx context.Context) error {
	// Serialize reloads. The build happens without the reader gate, so
	// readers are not blocked while parsing; only the snapshot swap takes the
	// write gate.
	h.state.reloadMu.Lock()
	defer h.state.reloadMu.Unlock()

	commit, err := h.prepareReload()
	if err != nil {
		h.logger.WithError(err).Errorln("LDIF reload failed, keeping previous snapshot")
		return err
	}

	h.state.gates.RW.Lock()
	commit()
	h.state.gates.RW.Unlock()
	return nil
}

// reloadGatesFor returns the reload gates from the options, or fresh ones when
// the options do not provide any (for example in unit tests).
func reloadGatesFor(options *Options) *ReloadGates {
	if options.Gates != nil {
		return options.Gates
	}
	return newReloadGates()
}

func (h *ldifHandler) Add(_ string, _ *ldap.AddRequest, _ net.Conn) (ldapserver.LDAPResultCode, error) {
	return ldap.LDAPResultUnwillingToPerform, errors.New("unsupported operation")
}

func (h *ldifHandler) Bind(bindDN, bindSimplePw string, conn net.Conn) (ldapserver.LDAPResultCode, error) {
	bindDN = strings.ToLower(bindDN)

	logger := h.logger.WithFields(logrus.Fields{
		"bind_dn":     bindDN,
		"remote_addr": conn.RemoteAddr().String(),
	})

	if err := h.validateBindDN(bindDN, conn); err != nil {
		logger.WithError(err).Debugln("ldap bind request BindDN validation failed")
		return ldap.LDAPResultInsufficientAccessRights, nil
	}

	if bindSimplePw == "" {
		logger.Debugf("ldap anonymous bind request")
		if bindDN == "" {
			return ldap.LDAPResultSuccess, nil
		} else {
			return ldap.LDAPResultUnwillingToPerform, nil
		}
	} else {
		logger.Debugf("ldap bind request")
	}

	current := h.load()

	entryRecord, found := current.t.Get([]byte(bindDN))
	if !found {
		err := fmt.Errorf("user not found")
		logger.WithError(err).Debugf("ldap bind error")
		return ldap.LDAPResultInvalidCredentials, nil
	}
	entry := entryRecord.(*ldifEntry)

	if err := entry.validatePassword(bindSimplePw); err != nil {
		logger.WithError(err).Debugf("ldap bind credentials error")
		return ldap.LDAPResultInvalidCredentials, nil
	}
	return ldap.LDAPResultSuccess, nil
}

func (h *ldifHandler) Delete(_ string, _ *ldap.DelRequest, _ net.Conn) (ldapserver.LDAPResultCode, error) {
	return ldap.LDAPResultUnwillingToPerform, errors.New("unsupported operation")
}

func (h *ldifHandler) Modify(_ string, _ *ldap.ModifyRequest, _ net.Conn) (ldapserver.LDAPResultCode, error) {
	return ldap.LDAPResultUnwillingToPerform, errors.New("unsupported operation")
}

func (h *ldifHandler) ModifyDN(_ string, _ *ldap.ModifyDNRequest, _ net.Conn) (ldapserver.LDAPResultCode, error) {
	return ldap.LDAPResultUnwillingToPerform, errors.New("unsupported operation")
}

func (h *ldifHandler) ModifyPasswordExop(_ string, _ *ldap.PasswordModifyRequest, _ net.Conn) (ldapserver.LDAPResultCode, error) {
	return ldap.LDAPResultUnwillingToPerform, errors.New("unsupported operation")
}

func (h *ldifHandler) Search(bindDN string, searchReq *ldap.SearchRequest, conn net.Conn) (ldapserver.ServerSearchResult, error) {
	bindDN = strings.ToLower(bindDN)
	searchBaseDN := strings.ToLower(searchReq.BaseDN)
	logger := h.logger.WithFields(logrus.Fields{
		"bind_dn":        bindDN,
		"search_base_dn": searchBaseDN,
		"remote_addr":    conn.RemoteAddr().String(),
		"controls":       searchReq.Controls,
		"size_limit":     searchReq.SizeLimit,
	})

	logger.Debugf("ldap search request for %s", searchReq.Filter)

	if err := h.validateBindDN(bindDN, conn); err != nil {
		logger.WithError(err).Debugln("ldap search request BindDN validation failed")
		return ldapserver.ServerSearchResult{
			ResultCode: ldap.LDAPResultInsufficientAccessRights,
		}, err
	}

	if !strings.HasSuffix(searchBaseDN, h.baseDN) {
		err := fmt.Errorf("ldap search BaseDN is not in our BaseDN %s", h.baseDN)
		return ldapserver.ServerSearchResult{
			ResultCode: ldap.LDAPResultInsufficientAccessRights,
		}, err
	}

	filterPacket, err := ldapserver.CompileFilter(searchReq.Filter)
	if err != nil {
		return ldapserver.ServerSearchResult{
			ResultCode: ldap.LDAPResultOperationsError,
		}, err
	}

	var pagingControl *ldap.ControlPaging
	var pagingCookie []byte
	if paging := ldap.FindControl(searchReq.Controls, ldap.ControlTypePaging); paging != nil {
		pagingControl = paging.(*ldap.ControlPaging)
		switch {
		case searchReq.SizeLimit > 0 && pagingControl.PagingSize >= uint32(searchReq.SizeLimit):
			// The page size would return everything anyway; treat this as a
			// plain search.
			pagingControl = nil
		case pagingControl.PagingSize == 0 && len(pagingControl.Cookie) == 0:
			// A zero page size without a cookie does not start a cursor.
			// Starting one would create a cursor that can never advance.
			pagingControl = nil
		default:
			pagingCookie = pagingControl.Cookie
		}
	}

	// scan returns the next batch of entries starting at *pos, applying the
	// search filter, scope and attribute selection. max is the maximum number
	// of entries to return; a negative value means unlimited. exhausted
	// reports whether all candidates have been visited.
	scan := func(candidates []*ldifEntry, pos *int, max int) (entries []*ldap.Entry, exhausted bool, resultCode ldapserver.LDAPResultCode, err error) {
		for *pos < len(candidates) {
			if max >= 0 && len(entries) >= max {
				break
			}
			if ctxErr := h.ctx.Err(); ctxErr != nil {
				return nil, false, ldap.LDAPResultUnavailable, fmt.Errorf("ldap search cancelled: %w", ctxErr)
			}

			entryRecord := candidates[*pos]
			*pos = *pos + 1
			entry := entryRecord.Entry

			// Apply filter.
			keep, code := ldapserver.ServerApplyFilter(filterPacket, entry)
			if code != ldap.LDAPResultSuccess {
				return nil, false, code, errors.New("search filter apply error")
			}
			if !keep {
				continue
			}

			// Filter scope.
			keep, code = ldapserver.ServerFilterScope(searchReq.BaseDN, searchReq.Scope, entry)
			if code != ldap.LDAPResultSuccess {
				return nil, false, code, errors.New("search scope apply error")
			}
			if !keep {
				continue
			}

			// Make a copy, before filtering attributes.
			e := &ldap.Entry{
				DN:         entry.DN,
				Attributes: make([]*ldap.EntryAttribute, len(entry.Attributes)),
			}
			copy(e.Attributes, entry.Attributes)

			// Filter attributes from entry.
			code, codeErr := ldapserver.ServerFilterAttributes(searchReq.Attributes, e)
			if codeErr != nil {
				return nil, false, code, codeErr
			}

			entries = append(entries, e)
		}
		return entries, *pos >= len(candidates), ldap.LDAPResultSuccess, nil
	}

	if pagingControl == nil {
		// Plain search: take the current snapshot and return all matching
		// entries. A reload never changes entries mid-search because only one
		// snapshot is read.
		candidates, cancelled := h.collectEntries(h.ctx, h.load(), searchBaseDN, searchReq.Filter)
		if cancelled {
			return ldapserver.ServerSearchResult{
				ResultCode: ldap.LDAPResultUnavailable,
			}, fmt.Errorf("ldap search cancelled")
		}

		max := -1
		if searchReq.SizeLimit > 0 {
			max = searchReq.SizeLimit
		}
		pos := 0
		entries, _, resultCode, err := scan(candidates, &pos, max)
		if resultCode != ldap.LDAPResultSuccess {
			return ldapserver.ServerSearchResult{
				ResultCode: resultCode,
			}, err
		}

		return ldapserver.ServerSearchResult{
			Entries:    entries,
			Referrals:  []string{},
			Controls:   []ldap.Control{},
			ResultCode: ldap.LDAPResultSuccess,
		}, nil
	}

	if len(pagingCookie) == 0 {
		// First search of a paged session. Candidate entries are taken from
		// the snapshot active at this point and kept for the whole cursor, so
		// a later reload can never mix two snapshots in one paging stream.
		candidates, cancelled := h.collectEntries(h.ctx, h.load(), searchBaseDN, searchReq.Filter)
		if cancelled {
			return ldapserver.ServerSearchResult{
				ResultCode: ldap.LDAPResultUnavailable,
			}, fmt.Errorf("ldap search cancelled")
		}

		session := h.state.pagings.newSession(conn, candidates)
		cookie := []byte(session.cookie)
		logger.WithField("paging_cookie", session.cookie).Debugln("ldap search paging start")

		entries, exhausted, resultCode, err := scan(candidates, &session.pos, int(pagingControl.PagingSize))
		if resultCode != ldap.LDAPResultSuccess {
			h.state.pagings.release(session, true)
			return ldapserver.ServerSearchResult{
				ResultCode: resultCode,
			}, err
		}
		if exhausted {
			h.state.pagings.release(session, true)
			cookie = []byte{}
		} else {
			h.state.pagings.release(session, false)
		}
		logger.WithField("paging_cookie", string(cookie)).Debugln("ldap search paging page served")

		return ldapserver.ServerSearchResult{
			Entries:    entries,
			Referrals:  []string{},
			Controls:   []ldap.Control{pagingResponseControl(cookie)},
			ResultCode: ldap.LDAPResultSuccess,
		}, nil
	}

	// Continuation with an existing cookie. An empty paging size means the
	// client abandons the cursor.
	if pagingControl.PagingSize == 0 {
		if resultCode := h.state.pagings.abandon(string(pagingCookie), conn); resultCode != ldap.LDAPResultSuccess {
			logger.WithField("paging_cookie", string(pagingCookie)).Debugln("ldap search paging abandon rejected")
			return ldapserver.ServerSearchResult{
				ResultCode: resultCode,
			}, fmt.Errorf("search unable to perform: %d", resultCode)
		}
		logger.WithField("paging_cookie", string(pagingCookie)).Debugln("ldap search paging abandoned")
		return ldapserver.ServerSearchResult{
			Entries:    []*ldap.Entry{},
			Referrals:  []string{},
			Controls:   []ldap.Control{pagingResponseControl([]byte{})},
			ResultCode: ldap.LDAPResultSuccess,
		}, nil
	}

	// Continuation. The registry guarantees exactly one reader advances the
	// cursor; a conflicting request gets a non-success result and never sees
	// a partial page.
	session, resultCode := h.state.pagings.acquire(string(pagingCookie), conn)
	if resultCode != ldap.LDAPResultSuccess {
		logger.WithField("paging_cookie", string(pagingCookie)).Debugln("ldap search paging continue rejected")
		return ldapserver.ServerSearchResult{
			ResultCode: resultCode,
		}, fmt.Errorf("search unable to perform: %d", resultCode)
	}

	logger.WithField("paging_cookie", string(pagingCookie)).Debugln("ldap search paging continue")
	entries, exhausted, scanResultCode, err := scan(session.entries, &session.pos, int(pagingControl.PagingSize))
	if scanResultCode != ldap.LDAPResultSuccess {
		h.state.pagings.release(session, true)
		return ldapserver.ServerSearchResult{
			ResultCode: scanResultCode,
		}, err
	}
	if exhausted {
		h.state.pagings.release(session, true)
		pagingCookie = []byte{}
	} else {
		h.state.pagings.release(session, false)
	}

	return ldapserver.ServerSearchResult{
		Entries:    entries,
		Referrals:  []string{},
		Controls:   []ldap.Control{pagingResponseControl(pagingCookie)},
		ResultCode: ldap.LDAPResultSuccess,
	}, nil
}

// collectEntries gathers the candidate entries for a search from the given
// snapshot. cancelled reports whether the server context was cancelled while
// collecting.
func (h *ldifHandler) collectEntries(ctx context.Context, current *ldifMemoryValue, searchBaseDN, filter string) (candidates []*ldifEntry, cancelled bool) {
	if ctx.Err() != nil {
		return nil, true
	}

	indexFilter, _ := parseFilterToIndexFilter(filter)

	load := true
	if len(indexFilter) > 0 {
		// Get entries with help of index.
		load = false
		var results [][]*ldifEntry
		for _, f := range indexFilter {
			indexed, found := current.index.Load(f[0], f[1], f[2:]...)
			if !found {
				load = true
				break
			}
			results = append(results, indexed)
		}
		if !load {
			cache := make(map[*ldifEntry]struct{})
			for _, indexed := range results {
				for _, entryRecord := range indexed {
					if ctx.Err() != nil {
						return nil, true
					}
					if _, cached := cache[entryRecord]; cached {
						// Prevent duplicates.
						continue
					}
					if strings.HasSuffix(entryRecord.DN, searchBaseDN) {
						candidates = append(candidates, entryRecord)
					}
					cache[entryRecord] = struct{}{}
				}
			}
		}
	}
	if load {
		// Walk through all entries (this is slow).
		h.logger.WithField("filter", filter).Warnln("ldap search filter does not match any index, using slow walk")
		current.t.WalkSuffix([]byte(searchBaseDN), func(key []byte, entryRecord interface{}) bool {
			if ctx.Err() != nil {
				cancelled = true
				return true
			}
			candidates = append(candidates, entryRecord.(*ldifEntry))
			return false
		})
		if cancelled {
			return nil, true
		}
	}

	return candidates, false
}

func (h *ldifHandler) validateBindDN(bindDN string, conn net.Conn) error {
	if bindDN == "" {
		if h.allowLocalAnonymousBind {
			host, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
			if net.ParseIP(host).IsLoopback() {
				return nil
			}
			return fmt.Errorf("anonymous BindDN rejected")
		}
		return fmt.Errorf("anonymous BindDN not allowed")
	}

	if strings.HasSuffix(bindDN, h.baseDN) {
		return nil
	}
	return fmt.Errorf("the BindDN is not in our BaseDN: %s", h.baseDN)
}

func (h *ldifHandler) Close(bindDN string, conn net.Conn) error {
	h.logger.WithFields(logrus.Fields{
		"bind_dn":     bindDN,
		"remote_addr": conn.RemoteAddr().String(),
	}).Debugln("ldap close")

	// Invalidate all paging cursors owned by this connection immediately.
	h.state.pagings.closeConn(conn)

	return nil
}
