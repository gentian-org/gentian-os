/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package secrets

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"sync"
)

// Writer is the narrow slice of KVClient that the Seeder needs. It exists so
// reconciler tests can substitute an in-memory fake.
type Writer interface {
	PutOnce(ctx context.Context, logicalPath string, data map[string]string) error
	Put(ctx context.Context, logicalPath string, data map[string]string) error
	Get(ctx context.Context, logicalPath string) (map[string]string, error)
}

// Mode is how the Seeder makes a value that nothing has stored yet. It is the
// cluster's secretMode, a field of the Cluster claim.
type Mode string

const (
	// ModeDerived computes the value from the master password, so a cluster
	// rebuilt from the same master password and salt arrives at it again.
	ModeDerived Mode = "derived"
	// ModeRandom draws the value from crypto/rand. Nothing reproduces it: the
	// stored copy is the only one.
	ModeRandom Mode = "random"
)

// ModeFunc reports the cluster's mode. It is asked each time a value is made,
// so a Seeder built before the claim could be read does not keep a guess. An
// error means the mode is not known, and then no value is made.
type ModeFunc func(ctx context.Context) (Mode, error)

// Seeder generates per-tenant-per-app credentials and persists them
// write-once to OpenBao. Reconcilers hold a *Seeder, call the
// category-specific method before creating their provisioning Job, and pass
// the returned credential struct to the Job via an env var.
//
// Generation strategy, in ModeDerived: HKDF-SHA256(master, salt=KV path,
// info=field) — fully deterministic, so an app uninstalled and reinstalled
// gets identical credentials back without external state. Tenant-app salts
// include the tenant component (CategoryPath/InternalPath); kernel-shared
// salts do not (KernelPath). The master password and salt are read from the
// vault when a value is first derived (see deriver); while they cannot be
// read no value is made, and the error wraps ErrNoMasterPassword, so the
// reconcile that asked fails and is retried.
//
// In ModeRandom every value is drawn from crypto/rand and the master password
// is not used, whether or not the Seeder holds it.
//
// In both modes the first value stored at a path stays the path's value: a
// later pass reads it back and never replaces it. That is what keeps a random
// credential the same over reconciles and restarts, and what makes a change
// of mode leave every credential that exists as it is — only a credential
// made afterwards follows the new mode.
type Seeder struct {
	w    Writer
	mode ModeFunc

	mu sync.Mutex
	d  *Deriver
}

// NewSeeder constructs a Seeder backed by w (typically a *KVClient) and
// derivation backed by d. d may be nil, and the operator passes nil: the
// Seeder then reads the master password and salt from w at
// MasterPasswordPath when it first derives a value. The Seeder is in
// ModeDerived until WithMode says where the mode is read from.
func NewSeeder(w Writer, d *Deriver) *Seeder {
	return &Seeder{w: w, d: d}
}

// WithMode makes the Seeder ask mode before it makes a value, and returns it.
func (s *Seeder) WithMode(mode ModeFunc) *Seeder {
	s.mode = mode
	return s
}

// KV returns the KV client backing this Seeder, or nil when the Writer is
// something else (a fake, in tests). Per-tenant auth mounts reuse this
// session rather than opening a second one and holding a second identity.
func (s *Seeder) KV() *KVClient {
	kv, _ := s.w.(*KVClient)
	return kv
}

// derivation returns the Deriver a value made now is computed with: one in
// ModeDerived, nil in ModeRandom, where values are drawn from crypto/rand.
func (s *Seeder) derivation(ctx context.Context) (*Deriver, error) {
	mode := ModeDerived
	if s.mode != nil {
		m, err := s.mode(ctx)
		if err != nil {
			return nil, fmt.Errorf("secret mode: %w", err)
		}
		mode = m
	}
	switch mode {
	case ModeDerived:
		return s.deriver(ctx)
	case ModeRandom:
		return nil, nil
	default:
		return nil, fmt.Errorf("secret mode: %q is neither %q nor %q", mode, ModeDerived, ModeRandom)
	}
}

// CheckDerivation reports whether a value made now could be made: in
// ModeDerived, whether the master password and salt can be read. It changes
// nothing; the operator asks it once at start so a missing master password
// shows in the log before the first reconcile needs it.
func (s *Seeder) CheckDerivation(ctx context.Context) error {
	_, err := s.derivation(ctx)
	return err
}

// deriver returns the Seeder's Deriver: the one it was built with, or else
// one from the master password and salt at MasterPasswordPath, read when first
// needed and kept once read. Until a master password and a salt can be read
// the error wraps ErrNoMasterPassword and says why; the next call reads again.
func (s *Seeder) deriver(ctx context.Context) (*Deriver, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.d != nil && s.d.HasMaster() {
		return s.d, nil
	}
	rec, err := s.w.Get(ctx, MasterPasswordPath)
	if err == nil {
		var d *Deriver
		if d, err = DeriverFromRecord(rec); err == nil {
			s.d = d
			return d, nil
		}
	}
	return nil, fmt.Errorf("%w: read %s: %w", ErrNoMasterPassword, MasterPasswordPath, err)
}

// generated is a value the Seeder made, and whether making it again would
// give the same one.
type generated struct {
	value        string
	reproducible bool
}

// gen returns n hex characters: HKDF-derived from (salt, info) in ModeDerived,
// crypto/rand in ModeRandom.
func (s *Seeder) gen(ctx context.Context, salt, info string, n int) (generated, error) {
	if n <= 0 {
		n = 40
	}
	d, err := s.derivation(ctx)
	if err != nil {
		return generated{}, err
	}
	if d != nil {
		return generated{value: d.Derive(salt, info, n), reproducible: true}, nil
	}
	return generated{value: randomHex(n)}, nil
}

// genKey returns an EC P-256 private key, PKCS #8 in PEM: in ModeDerived the
// key whose secret number is HKDF-derived from the salt, in ModeRandom one
// from crypto/rand.
//
// 32 derived bytes are a P-256 secret number unless they are zero or not
// below the curve's order, which one draw in four billion is; the next
// draw, under the next info, is taken then.
func (s *Seeder) genKey(ctx context.Context, salt string) (generated, error) {
	d, err := s.derivation(ctx)
	if err != nil {
		return generated{}, err
	}
	var key *ecdsa.PrivateKey
	if d == nil {
		if key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
			return generated{}, err
		}
	}
	for draw := 0; key == nil; draw++ {
		number, err := hex.DecodeString(d.Derive(salt, fmt.Sprintf("ec-p256/%d", draw), 64))
		if err != nil {
			return generated{}, err
		}
		key, _ = ecdsa.ParseRawPrivateKey(elliptic.P256(), number)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return generated{}, err
	}
	value := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	return generated{value: value, reproducible: d != nil}, nil
}

// randomHex returns n hex characters from crypto/rand.
func randomHex(n int) string {
	buf := make([]byte, (n+1)/2)
	if _, err := rand.Read(buf); err != nil {
		panic("secrets.Seeder: crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(buf)[:n]
}

// seedAndRead writes data with PutOnce, then re-reads to honor any value
// already present (manual overrides or values from a prior reconcile).
//
// reproducible says the values in data would come out the same if made again;
// only then may they stand in for a read that failed. A random value that was
// not read back may not be the stored one — PutOnce leaves an existing path
// alone — and handing it on would set a database role or a bucket user to a
// password nothing holds.
// stored is the record at path, or nil where the path holds nothing. A read
// that fails is an error and not "nothing": taken for nothing, the round would
// write with PutOnce, which leaves the stored record as it is, and the values
// it refreshes -- an address, a port -- would not reach the vault.
func (s *Seeder) stored(ctx context.Context, path string) (map[string]string, error) {
	got, err := s.w.Get(ctx, path)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return got, err
}

func (s *Seeder) seedAndRead(ctx context.Context, path string, data map[string]string, reproducible bool) (map[string]string, error) {
	if err := s.w.PutOnce(ctx, path, data); err != nil {
		return nil, err
	}
	out, err := s.w.Get(ctx, path)
	if err != nil {
		if !reproducible {
			return nil, fmt.Errorf("read back %s: %w", path, err)
		}
		return data, nil //nolint:nilerr // value was written; tolerate read failure
	}
	return out, nil
}

// --- OIDC --------------------------------------------------------------------

// OIDCCreds is the set of values written to …/oidc.
type OIDCCreds struct {
	Issuer       string
	ClientID     string
	ClientSecret string
}

// SeedOIDC derives the OIDC client secret for (tenant, app) from the master,
// persists the full record, and returns the effective credentials. Issuer and
// client-id are refreshed on reconcile; client-secret is write-once.
func (s *Seeder) SeedOIDC(ctx context.Context, tenant, app, issuer, clientID string) (OIDCCreds, error) {
	salt := CategoryPath(tenant, app, "oidc")
	existing, err := s.stored(ctx, salt)
	if err != nil {
		return OIDCCreds{}, fmt.Errorf("seed oidc(%s/%s): read: %w", tenant, app, err)
	}
	// The stored secret stands; one is made only where none is stored.
	secret, certain := "", true
	if existing != nil {
		secret = existing["client-secret"]
	}
	if secret == "" {
		g, err := s.gen(ctx, salt, "client-secret", 40)
		if err != nil {
			return OIDCCreds{}, fmt.Errorf("seed oidc(%s/%s): %w", tenant, app, err)
		}
		secret, certain = g.value, g.reproducible || existing != nil
	}
	want := map[string]string{
		"issuer":        issuer,
		"client-id":     clientID,
		"client-secret": secret,
	}
	if existing == nil {
		err = s.w.PutOnce(ctx, salt, want)
	} else {
		err = s.w.Put(ctx, salt, want)
	}
	if err != nil {
		return OIDCCreds{}, fmt.Errorf("seed oidc(%s/%s): %w", tenant, app, err)
	}
	got, err := s.w.Get(ctx, salt)
	if err != nil {
		// A random secret offered to a path that may already have held one
		// is not known to be the stored one until it has been read back.
		if !certain {
			return OIDCCreds{}, fmt.Errorf("seed oidc(%s/%s): read back: %w", tenant, app, err)
		}
		got = want
	}
	return OIDCCreds{
		Issuer:       got["issuer"],
		ClientID:     got["client-id"],
		ClientSecret: got["client-secret"],
	}, nil
}

// --- Database (PostgreSQL flavor) -------------------------------------------

// DatabaseCreds is the set of values written to …/database.
type DatabaseCreds struct {
	Host     string
	Port     string
	Name     string
	User     string
	Password string
}

// SeedKernelDatabase derives a kernel-scoped database password and writes the
// connection record under gentian-os/kernel/database/{category}.
func (s *Seeder) SeedKernelDatabase(ctx context.Context, category string, conn DatabaseCreds) (DatabaseCreds, error) {
	salt := KernelPath("database", category)
	reproducible := true
	if conn.Password == "" {
		g, err := s.gen(ctx, salt, "password", 40)
		if err != nil {
			return DatabaseCreds{}, fmt.Errorf("seed kernel database(%s): %w", category, err)
		}
		conn.Password, reproducible = g.value, g.reproducible
	}
	got, err := s.seedAndRead(ctx, salt, map[string]string{
		"host":     conn.Host,
		"port":     conn.Port,
		"name":     conn.Name,
		"user":     conn.User,
		"password": conn.Password,
	}, reproducible)
	if err != nil {
		return DatabaseCreds{}, fmt.Errorf("seed kernel database(%s): %w", category, err)
	}
	return DatabaseCreds{
		Host: got["host"], Port: got["port"], Name: got["name"],
		User: got["user"], Password: got["password"],
	}, nil
}

// SeedKernelKey derives a kernel-scoped key and writes it under
// gentian-os/kernel/{category}/{name}, as the property key: made once, and
// the stored value read back and returned ever after. It is the operator's
// counterpart of what the installer seeds for the kernel's own services (the
// kernel OpenFGA's preshared_key), for a kernel credential that exists only
// once something on the cluster needs it.
func (s *Seeder) SeedKernelKey(ctx context.Context, category, name, key string) (string, error) {
	path := KernelPath(category, name)
	g, err := s.gen(ctx, path, key, 48)
	if err != nil {
		return "", fmt.Errorf("seed kernel key(%s): %w", path, err)
	}
	got, err := s.seedAndRead(ctx, path, map[string]string{key: g.value}, g.reproducible)
	if err != nil {
		return "", fmt.Errorf("seed kernel key(%s): %w", path, err)
	}
	if got[key] == "" {
		return "", fmt.Errorf("seed kernel key(%s): the stored record holds no %s", path, key)
	}
	return got[key], nil
}

// SeedDatabase derives the role password and writes the connection record.
// host/port/name/user are supplied by the caller.
func (s *Seeder) SeedDatabase(ctx context.Context, tenant, app string, conn DatabaseCreds) (DatabaseCreds, error) {
	salt := CategoryPath(tenant, app, "database")
	reproducible := true
	if conn.Password == "" {
		g, err := s.gen(ctx, salt, "password", 40)
		if err != nil {
			return DatabaseCreds{}, fmt.Errorf("seed database(%s/%s): %w", tenant, app, err)
		}
		conn.Password, reproducible = g.value, g.reproducible
	}
	got, err := s.seedAndRead(ctx, salt, map[string]string{
		"host":     conn.Host,
		"port":     conn.Port,
		"name":     conn.Name,
		"user":     conn.User,
		"password": conn.Password,
	}, reproducible)
	if err != nil {
		return DatabaseCreds{}, fmt.Errorf("seed database(%s/%s): %w", tenant, app, err)
	}
	return DatabaseCreds{
		Host: got["host"], Port: got["port"], Name: got["name"],
		User: got["user"], Password: got["password"],
	}, nil
}

// SchemaRoleCategory is where the record of an app's schema role is: beside
// the database's own, one for each role.
func SchemaRoleCategory(name string) string { return "database-roles/" + name }

// SchemaRoleCreds is a schema role's account: its name, its password and the
// schema it owns. Host, port and database are the app's database's own.
type SchemaRoleCreds struct {
	User, Password, Schema string
}

// SeedDatabaseSchemaRole derives the password of the schema role name of an
// app's database and writes its record.
func (s *Seeder) SeedDatabaseSchemaRole(ctx context.Context, tenant, app, name, user string) (SchemaRoleCreds, error) {
	salt := CategoryPath(tenant, app, SchemaRoleCategory(name))
	g, err := s.gen(ctx, salt, "password", 40)
	if err != nil {
		return SchemaRoleCreds{}, fmt.Errorf("seed schema role(%s/%s/%s): %w", tenant, app, name, err)
	}
	got, err := s.seedAndRead(ctx, salt, map[string]string{
		"user":     user,
		"password": g.value,
		"schema":   name,
	}, g.reproducible)
	if err != nil {
		return SchemaRoleCreds{}, fmt.Errorf("seed schema role(%s/%s/%s): %w", tenant, app, name, err)
	}
	return SchemaRoleCreds{User: got["user"], Password: got["password"], Schema: got["schema"]}, nil
}

// SeedMariaDB writes the MariaDB connection record under the same "database"
// category — apps with kernelRequirements.database pick the engine and the
// reconciler reads by category name.
func (s *Seeder) SeedMariaDB(ctx context.Context, tenant, app string, conn DatabaseCreds) (DatabaseCreds, error) {
	return s.SeedDatabase(ctx, tenant, app, conn)
}

// --- S3 --------------------------------------------------------------------

// S3Creds is the set of values written to …/s3.
type S3Creds struct {
	Endpoint  string
	Bucket    string
	Region    string
	AccessKey string
	SecretKey string
}

// SeedS3 writes the S3 record at path -- an app's
// (CategoryPath(tenant, app, "s3")) or one of the kernel's own
// (KernelPath(category, name)), with the same fields, so one ExternalSecret
// shape reads either -- and returns the stored one. The key pair is derived
// from the master where the cluster derives, with the path as the salt, and
// made once: the stored pair is returned ever after.
func (s *Seeder) SeedS3(ctx context.Context, path string, base S3Creds) (S3Creds, error) {
	reproducible := true
	if base.AccessKey == "" {
		g, err := s.gen(ctx, path, "access-key", 20)
		if err != nil {
			return S3Creds{}, fmt.Errorf("seed s3(%s): %w", path, err)
		}
		base.AccessKey, reproducible = g.value, g.reproducible
	}
	if base.SecretKey == "" {
		g, err := s.gen(ctx, path, "secret-key", 40)
		if err != nil {
			return S3Creds{}, fmt.Errorf("seed s3(%s): %w", path, err)
		}
		base.SecretKey, reproducible = g.value, reproducible && g.reproducible
	}
	got, err := s.seedAndRead(ctx, path, map[string]string{
		"endpoint":   base.Endpoint,
		"bucket":     base.Bucket,
		"region":     base.Region,
		"access-key": base.AccessKey,
		"secret-key": base.SecretKey,
	}, reproducible)
	if err != nil {
		return S3Creds{}, fmt.Errorf("seed s3(%s): %w", path, err)
	}
	return S3Creds{
		Endpoint: got["endpoint"], Bucket: got["bucket"], Region: got["region"],
		AccessKey: got["access-key"], SecretKey: got["secret-key"],
	}, nil
}

// --- Cache -------------------------------------------------------------------

// CacheCreds is the set of values written to …/cache.
type CacheCreds struct {
	Host     string
	Port     string
	User     string
	Password string
}

// SeedCache derives the cache password from the master. Host and port are refreshed
// on reconcile so a move of the shared cache propagates.
//
// User is the per-app ACL user the cache reconciler provisions. It is derived from
// the tenant and app names rather than generated, but it is recorded here so apps can
// consume it through valueMapping.cache.userKey instead of reconstructing the naming
// rule in every profile. Engines without per-app users (memcached) leave it empty.
func (s *Seeder) SeedCache(ctx context.Context, tenant, app string, base CacheCreds) (CacheCreds, error) {
	salt := CategoryPath(tenant, app, "cache")
	existing, err := s.stored(ctx, salt)
	if err != nil {
		return CacheCreds{}, fmt.Errorf("seed cache(%s/%s): read: %w", tenant, app, err)
	}
	password, certain := base.Password, true
	if password == "" {
		if existing != nil && existing["password"] != "" {
			password = existing["password"]
		} else {
			g, err := s.gen(ctx, salt, "password", 40)
			if err != nil {
				return CacheCreds{}, fmt.Errorf("seed cache(%s/%s): %w", tenant, app, err)
			}
			password, certain = g.value, g.reproducible || existing != nil
		}
	}
	want := map[string]string{
		"host":     base.Host,
		"port":     base.Port,
		"password": password,
	}
	// Only record a user for engines that have one; never clobber a stored value
	// with an empty string when the caller does not supply it.
	if base.User != "" {
		want["user"] = base.User
	} else if existing != nil && existing["user"] != "" {
		want["user"] = existing["user"]
	}
	if existing == nil {
		err = s.w.PutOnce(ctx, salt, want)
	} else {
		if existing["password"] != "" {
			want["password"] = existing["password"]
		}
		err = s.w.Put(ctx, salt, want)
	}
	if err != nil {
		return CacheCreds{}, fmt.Errorf("seed cache(%s/%s): %w", tenant, app, err)
	}
	got, err := s.w.Get(ctx, salt)
	if err != nil {
		// As for the OIDC secret: a random password is only the app's once it
		// has been read back from the path.
		if !certain {
			return CacheCreds{}, fmt.Errorf("seed cache(%s/%s): read back: %w", tenant, app, err)
		}
		return CacheCreds{
			Host: want["host"], Port: want["port"], User: want["user"], Password: want["password"],
		}, nil //nolint:nilerr
	}
	return CacheCreds{
		Host: got["host"], Port: got["port"], User: got["user"], Password: got["password"],
	}, nil
}

// --- Model gateway -----------------------------------------------------------

// ModelAccessCategory is the category an app's model gateway record is kept
// under, beside its database and its cache.
const ModelAccessCategory = "llm"

// ModelAccessCreds is the set of values written to …/llm.
type ModelAccessCreds struct {
	// BaseURL is the gateway's OpenAI-compatible address.
	BaseURL string
	// APIKey is the key the app presents.
	APIKey string
}

// SeedModelAccess makes the key an app presents to the model gateway and
// records it with the gateway's address. The key is generated as a database
// password is: derived from the master for this tenant and app in derived
// mode, random in random mode, and write-once either way -- so an app
// uninstalled and installed again holds the key it held, and nothing about
// the key follows from the tenant's and the app's names. prefix is what the
// gateway requires a key to begin with. The address is refreshed on every
// pass, so a gateway that moves is followed.
func (s *Seeder) SeedModelAccess(ctx context.Context, tenant, app, prefix, baseURL string) (ModelAccessCreds, error) {
	salt := CategoryPath(tenant, app, ModelAccessCategory)
	existing, err := s.stored(ctx, salt)
	if err != nil {
		return ModelAccessCreds{}, fmt.Errorf("seed model access(%s/%s): read: %w", tenant, app, err)
	}
	key := ""
	if existing != nil {
		key = existing["api-key"]
	}
	if key == "" {
		g, err := s.gen(ctx, salt, "api-key", 48)
		if err != nil {
			return ModelAccessCreds{}, fmt.Errorf("seed model access(%s/%s): %w", tenant, app, err)
		}
		key = prefix + g.value
	}
	want := map[string]string{"base-url": baseURL, "api-key": key}
	if existing == nil {
		err = s.w.PutOnce(ctx, salt, want)
	} else if existing["base-url"] != baseURL || existing["api-key"] != key {
		err = s.w.Put(ctx, salt, want)
	}
	if err != nil {
		return ModelAccessCreds{}, fmt.Errorf("seed model access(%s/%s): %w", tenant, app, err)
	}
	// Read back: what the vault holds is what the app's ExternalSecret
	// delivers, and so what has to be registered at the gateway. A key seeded
	// by another pass in the meantime wins over the one made here.
	got, err := s.w.Get(ctx, salt)
	if err != nil || got["api-key"] == "" {
		return ModelAccessCreds{}, fmt.Errorf("seed model access(%s/%s): the vault does not give the record back: %v", tenant, app, err)
	}
	return ModelAccessCreds{BaseURL: got["base-url"], APIKey: got["api-key"]}, nil
}

// --- SMTP --------------------------------------------------------------------

// SMTPCreds is the set of values written to …/smtp.
type SMTPCreds struct {
	Host     string
	Port     string
	User     string
	Password string
}

// SeedSMTP writes the SMTP record. The password is *copied* from a
// kernel-level relay secret rather than derived (the relay is shared
// across tenants); callers pass the already-retrieved value in.
//
// A record that exists with every value empty is the one SeedEmptySMTP
// leaves while the tenant has no mail, and these values replace it.
func (s *Seeder) SeedSMTP(ctx context.Context, tenant, app string, base SMTPCreds) (SMTPCreds, error) {
	path := CategoryPath(tenant, app, "smtp")
	data := map[string]string{
		"host":     base.Host,
		"port":     base.Port,
		"user":     base.User,
		"password": base.Password,
	}
	if err := s.replaceEmptyMailRecord(ctx, path, data); err != nil {
		return SMTPCreds{}, fmt.Errorf("seed smtp(%s/%s): %w", tenant, app, err)
	}
	got, err := s.seedAndRead(ctx, path, data, true)
	if err != nil {
		return SMTPCreds{}, fmt.Errorf("seed smtp(%s/%s): %w", tenant, app, err)
	}
	return SMTPCreds{Host: got["host"], Port: got["port"], User: got["user"], Password: got["password"]}, nil
}

// SyncSMTP writes the SMTP record and keeps it equal to base: written when
// it is absent or differs, left alone when it already holds base. For values
// the record follows rather than keeps, such as the cluster's external relay,
// whose login may be changed after the app was installed. An empty base is
// never written, so a record with values is not emptied.
func (s *Seeder) SyncSMTP(ctx context.Context, tenant, app string, base SMTPCreds) error {
	path := CategoryPath(tenant, app, "smtp")
	want := map[string]string{
		"host":     base.Host,
		"port":     base.Port,
		"user":     base.User,
		"password": base.Password,
	}
	if err := s.syncMailRecord(ctx, path, want); err != nil {
		return fmt.Errorf("sync smtp(%s/%s): %w", tenant, app, err)
	}
	return nil
}

// syncMailRecord keeps the record at path equal to want: written when it is
// absent or differs, left alone when it already holds want. An empty want is
// never written, so a record with values is not emptied.
func (s *Seeder) syncMailRecord(ctx context.Context, path string, want map[string]string) error {
	if emptyRecord(want) {
		return nil
	}
	have, err := s.w.Get(ctx, path)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("read: %w", err)
	}
	if have != nil && len(have) == len(want) {
		same := true
		for k, v := range want {
			if have[k] != v {
				same = false
				break
			}
		}
		if same {
			return nil
		}
	}
	return s.w.Put(ctx, path, want)
}

// --- IMAP --------------------------------------------------------------------

// IMAPCreds is the set of values written to …/imap.
type IMAPCreds struct {
	Host string
	Port string
}

// SeedIMAP writes host/port only; per-user IMAP credentials come from Keycloak at runtime.
// Like SeedSMTP, it replaces the empty record SeedEmptyIMAP leaves.
func (s *Seeder) SeedIMAP(ctx context.Context, tenant, app string, base IMAPCreds) error {
	path := CategoryPath(tenant, app, "imap")
	data := map[string]string{
		"host": base.Host,
		"port": base.Port,
	}
	if err := s.replaceEmptyMailRecord(ctx, path, data); err != nil {
		return fmt.Errorf("seed imap(%s/%s): %w", tenant, app, err)
	}
	return s.w.PutOnce(ctx, path, data)
}

// SyncIMAP is SyncSMTP for the IMAP record: for an address the record
// follows rather than keeps, the mail server outside the cluster that the
// Cluster claim names and may name anew.
func (s *Seeder) SyncIMAP(ctx context.Context, tenant, app string, base IMAPCreds) error {
	want := map[string]string{"host": base.Host, "port": base.Port}
	if err := s.syncMailRecord(ctx, CategoryPath(tenant, app, "imap"), want); err != nil {
		return fmt.Errorf("sync imap(%s/%s): %w", tenant, app, err)
	}
	return nil
}

// --- Mail without a mail function --------------------------------------------

// SeedEmptySMTP writes an app's SMTP record with every value empty, unless
// the path already holds one.
//
// An app that declares mail reads its record through an ExternalSecret, and
// a path nothing wrote fails that ExternalSecret and with it every value the
// app is installed with. A tenant without mail -- a cluster that composes no
// mail function, a relay whose credentials never arrived -- has no record to
// write, so the app is given an empty one and installs without sending mail.
// SeedSMTP replaces it once mail is there; a record with values is never
// touched here.
func (s *Seeder) SeedEmptySMTP(ctx context.Context, tenant, app string) error {
	return s.w.PutOnce(ctx, CategoryPath(tenant, app, "smtp"), map[string]string{
		"host": "", "port": "", "user": "", "password": "",
	})
}

// SeedEmptyIMAP is SeedEmptySMTP for the IMAP record.
func (s *Seeder) SeedEmptyIMAP(ctx context.Context, tenant, app string) error {
	return s.w.PutOnce(ctx, CategoryPath(tenant, app, "imap"), map[string]string{
		"host": "", "port": "",
	})
}

// replaceEmptyMailRecord writes data over the record at path when that record
// exists with every value empty and data carries a value. Anything else is
// left to the write-once seed that follows.
func (s *Seeder) replaceEmptyMailRecord(ctx context.Context, path string, data map[string]string) error {
	if emptyRecord(data) {
		return nil
	}
	have, err := s.w.Get(ctx, path)
	if errors.Is(err, ErrNotFound) || (err == nil && have == nil) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if !emptyRecord(have) {
		return nil
	}
	return s.w.Put(ctx, path, data)
}

// emptyRecord reports whether every value of rec is empty.
func emptyRecord(rec map[string]string) bool {
	for _, v := range rec {
		if v != "" {
			return false
		}
	}
	return true
}

// --- IMAP --------------------------------------------------------------------

// --- Per-app internal secrets ------------------------------------------------

// SeedAppSecret makes a single AppSecret by name and writes it as
// {"value": "<value>"} under …/internal/{name}: derived or random as the
// mode says, and the first value stored stays the path's.
//
// An app encrypts and signs its own data with these, so the data is readable
// only with the value it was written with. A bundle carries the values with
// the data (bundle.ArtefactSecrets) and a restore sets them
// (ReplaceAppSecret): that, and not making the value again, is what brings
// an app's data back readable after a purge, in another tenant or on another
// cluster, in both modes.
func (s *Seeder) SeedAppSecret(ctx context.Context, tenant, app, name string) (string, error) {
	return s.SeedAppSecretAs(ctx, tenant, app, name, "")
}

// FormatECP256 is the format of an app secret that is a private key: EC
// P-256, PKCS #8 in PEM. Any other format is the random string.
const FormatECP256 = "ec-p256"

// SeedAppSecretAs is SeedAppSecret for a secret whose profile says what the
// value is. A key is made, stored and kept as the string is: derived or
// random as the mode says, and the first one stored stays the path's.
func (s *Seeder) SeedAppSecretAs(ctx context.Context, tenant, app, name, format string) (string, error) {
	salt := InternalPath(tenant, app, name)
	var g generated
	var err error
	if format == FormatECP256 {
		g, err = s.genKey(ctx, salt)
	} else {
		g, err = s.gen(ctx, salt, "value", 40)
	}
	if err != nil {
		return "", fmt.Errorf("seed app-secret(%s/%s/%s): %w", tenant, app, name, err)
	}
	got, err := s.seedAndRead(ctx, salt, map[string]string{
		"value": g.value,
	}, g.reproducible)
	if err != nil {
		return "", fmt.Errorf("seed app-secret(%s/%s/%s): %w", tenant, app, name, err)
	}
	return got["value"], nil
}

// ReadAppSecret reads the stored value of one of an app's own secrets. found
// is false where the path holds nothing; an error is a path that could not
// be read, which is not the same.
func (s *Seeder) ReadAppSecret(ctx context.Context, tenant, app, name string) (value string, found bool, err error) {
	return s.readValue(ctx, InternalPath(tenant, app, name), fmt.Sprintf("app-secret(%s/%s/%s)", tenant, app, name))
}

// readValue reads the "value" a path holds. what names it in an error.
func (s *Seeder) readValue(ctx context.Context, path, what string) (value string, found bool, err error) {
	got, err := s.w.Get(ctx, path)
	if errors.Is(err, ErrNotFound) || (err == nil && got == nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", what, err)
	}
	return got["value"], got["value"] != "", nil
}

// replaceValue sets the "value" a path holds, whatever it held, reads it
// back, and reports whether that changed it. Unexported: the two callers
// build the path themselves, from a tenant, an app and a name.
func (s *Seeder) replaceValue(ctx context.Context, path, what, value string) (changed bool, err error) {
	if value == "" {
		return false, fmt.Errorf("replace %s: no value", what)
	}
	have, found, err := s.readValue(ctx, path, what)
	if err != nil {
		return false, err
	}
	if found && have == value {
		return false, nil
	}
	if err := s.w.Put(ctx, path, map[string]string{"value": value}); err != nil {
		return false, fmt.Errorf("replace %s: %w", what, err)
	}
	got, err := s.w.Get(ctx, path)
	if err != nil || got["value"] != value {
		return false, fmt.Errorf("replace %s: the vault does not give the value back: %v", what, err)
	}
	return true, nil
}

// ReplaceAppSecret sets one of an app's own secrets to value, whatever the
// path held, and reports whether that changed it. It reads the path back
// and fails unless it then holds value.
//
// This is the one place a stored value the platform generated is replaced,
// and it is a restore's: the data a bundle brings back was written with the
// bundle's value, and the value the path holds -- made new when the app was
// installed again, or for another tenant -- cannot read it. The path is
// built here from the tenant, the app and the name; a caller hands over no
// path.
func (s *Seeder) ReplaceAppSecret(ctx context.Context, tenant, app, name, value string) (changed bool, err error) {
	return s.replaceValue(ctx, InternalPath(tenant, app, name), fmt.Sprintf("app-secret(%s/%s/%s)", tenant, app, name), value)
}

// ReadDerivedKey reads the stored value of one key a profile declares under
// spec.secrets.derived, as ReadAppSecret reads a generated secret.
func (s *Seeder) ReadDerivedKey(ctx context.Context, tenant, app, key string) (value string, found bool, err error) {
	return s.readValue(ctx, DerivedKeyPath(tenant, app, key), fmt.Sprintf("derived key(%s/%s/%s)", tenant, app, key))
}

// ReplaceDerivedKey sets one declared key to value, whatever the path held:
// ReplaceAppSecret for a key under spec.secrets.derived, a restore's for
// the same reason, at the path built here from the tenant, the app and the
// key.
func (s *Seeder) ReplaceDerivedKey(ctx context.Context, tenant, app, key, value string) (changed bool, err error) {
	return s.replaceValue(ctx, DerivedKeyPath(tenant, app, key), fmt.Sprintf("derived key(%s/%s/%s)", tenant, app, key), value)
}

// --- Contracts ---------------------------------------------------------------

// ContractCreds represents the credentials shared between an integration provider and consumer.
type ContractCreds struct {
	Password string
}

// ContractUser is the account the two sides of a contract share the password
// of. It follows from the contract's name alone and names no address.
func ContractUser(contract string) string {
	return "gentian-contract-" + contract
}

// SeedContract writes a unique password into OpenBao for an integration
// contract, and the contract's user with it.
//
// The endpoint is written empty, and the client a program signs people in
// through with it, and both are the binding's to fill
// (IntegrationBindingReconciler): a component that maps it is installed
// whether or not the other side of the contract is, and the ExternalSecret
// that reads it fails on a property the path does not hold.
//
// The user is not the binding's: a provider that makes the account its
// consumers sign in with is installed before any of them is bound, and a
// release that maps an empty user is never installed. A path seeded before
// the user was is given it here.
func (s *Seeder) SeedContract(ctx context.Context, tenant, contract string) (ContractCreds, error) {
	salt := ContractPath(tenant, contract)
	g, err := s.gen(ctx, salt, "password", 40)
	if err != nil {
		return ContractCreds{}, fmt.Errorf("seed contract(%s/%s): %w", tenant, contract, err)
	}
	user := ContractUser(contract)
	got, err := s.seedAndRead(ctx, salt, map[string]string{
		"password": g.value,
		"endpoint": "",
		"client":   "",
		"user":     user,
	}, g.reproducible)
	if err != nil {
		return ContractCreds{}, fmt.Errorf("seed contract(%s/%s): %w", tenant, contract, err)
	}
	// The client is the binding's to fill, like the endpoint, and a path
	// seeded before there was one is given it empty for the same reason.
	if _, hasClient := got["client"]; got["user"] != user || !hasClient {
		with := maps.Clone(got)
		if with == nil {
			with = map[string]string{}
		}
		with["user"] = user
		if !hasClient {
			with["client"] = ""
		}
		if err := s.w.Put(ctx, salt, with); err != nil {
			return ContractCreds{}, fmt.Errorf("seed contract(%s/%s): write the user: %w", tenant, contract, err)
		}
	}
	return ContractCreds{Password: got["password"]}, nil
}

// ClearContractEndpoint empties the endpoint of a contract no granted
// provider answers any more, as SeedContract writes it for a consumer with
// none: the consumer is told there is no provider, not an address nothing
// answers at. The password stays; the user does too, it names no address.
func (s *Seeder) ClearContractEndpoint(ctx context.Context, tenant, contract string) error {
	path := ContractPath(tenant, contract)
	data, err := s.w.Get(ctx, path)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return fmt.Errorf("read contract(%s/%s): %w", tenant, contract, err)
	}
	if data["endpoint"] == "" && data["client"] == "" {
		return nil
	}
	cleared := make(map[string]string, len(data))
	for k, v := range data {
		cleared[k] = v
	}
	cleared["endpoint"] = ""
	if _, ok := data["client"]; ok {
		cleared["client"] = ""
	}
	if err := s.w.Put(ctx, path, cleared); err != nil {
		return fmt.Errorf("clear contract endpoint(%s/%s): %w", tenant, contract, err)
	}
	return nil
}

func (s *Seeder) Read(ctx context.Context, logicalPath string) (map[string]string, error) {
	return s.w.Get(ctx, logicalPath)
}

func (s *Seeder) Write(ctx context.Context, logicalPath string, data map[string]string) error {
	return s.w.Put(ctx, logicalPath, data)
}

// MetadataReader is a Writer that can also say when a record was made and
// which version it is at; *KVClient is one.
type MetadataReader interface {
	Metadata(ctx context.Context, logicalPath string) (RecordMetadata, error)
}

// Metadata reads the record's KV v2 metadata, never its values. An error
// where the Seeder's Writer cannot say.
func (s *Seeder) Metadata(ctx context.Context, logicalPath string) (RecordMetadata, error) {
	m, ok := s.w.(MetadataReader)
	if !ok {
		return RecordMetadata{}, fmt.Errorf("metadata of %s: the vault client cannot read record metadata", logicalPath)
	}
	return m.Metadata(ctx, logicalPath)
}
