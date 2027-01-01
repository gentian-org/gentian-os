/*
Copyright 2026 The Gentian OS Authors

SPDX-License-Identifier: AGPL-3.0-or-later
*/

package bouncer

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A replica says which table it decides by: the hash of the bytes it read,
// which is what the operator takes of the bytes it wrote.
func TestTableHandlerNamesTheLoadedTable(t *testing.T) {
	first := []byte("routes:\n  - host: a.k.example\n    relation: can_use\n    object: app:t/a\n    authMode: oidc\n")
	second := []byte("routes:\n  - host: b.k.example\n    relation: can_use\n    object: app:t/b\n    authMode: oidc\n")
	table, err := ParseTable(first)
	if err != nil {
		t.Fatal(err)
	}
	if table.Hash != TableHash(first) || table.Hash == TableHash(second) {
		t.Fatalf("a parsed table carries the hash of its bytes: %q", table.Hash)
	}
	d := New(Options{Table: &Table{}})
	ask := func() string {
		rec := httptest.NewRecorder()
		d.TableHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/table", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d", rec.Code)
		}
		return rec.Body.String()
	}
	if got := ask(); got != "" {
		t.Fatalf("a table no file was read for has no hash: %q", got)
	}
	d.SetTable(table)
	if got := ask(); got != TableHash(first) {
		t.Fatalf("after a reload: %q", got)
	}
}
