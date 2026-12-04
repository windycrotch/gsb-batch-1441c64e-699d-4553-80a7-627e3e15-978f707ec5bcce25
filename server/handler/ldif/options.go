/*
 * SPDX-License-Identifier: Apache-2.0
 * Copyright 2021 The LibreGraph Authors.
 */

package ldif

import "sync"

type Options struct {
	BaseDN                  string
	AdminDN                 string
	AllowLocalAnonymousBind bool

	DefaultCompany    string
	DefaultMailDomain string

	TemplateExtraVars      map[string]interface{}
	TemplateEngineDisabled bool
	TemplateDebug          bool

	templateBasePath string

	// Gates, when set, is shared between the main LDIF handler and the LDIF
	// configuration middleware. Reloads build both new snapshots and swap them
	// together while holding the write side, so a bind and a search never see
	// a mix of old and new data.
	Gates *ReloadGates
}

// ReloadGates coordinates snapshot reloads between the main LDIF handler and
// the optional LDIF configuration middleware. Mu serializes whole reload
// operations across both handlers; RW guards publishing a new snapshot pair
// and reading one, so readers never observe a half swapped pair.
type ReloadGates struct {
	Mu sync.Mutex
	RW sync.RWMutex
}

func NewReloadGates() *ReloadGates {
	return &ReloadGates{}
}

func newReloadGates() *ReloadGates {
	return NewReloadGates()
}
