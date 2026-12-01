/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package registrar

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/gentian-org/gentian-os/internal/director/authn"
	"github.com/gentian-org/gentian-os/internal/director/authz"
	"github.com/gentian-org/gentian-os/internal/envvar"
	"github.com/gentian-org/gentian-os/internal/layout"
	"github.com/gentian-org/gentian-os/internal/registrar/identity"
	"github.com/gentian-org/gentian-os/internal/registrar/record"
)

// NewFromEnv wires the server from the registrar's environment.
//
// reader reads the Tenants and the Cluster claim. graph is the authorization
// store: required, because the registrar asks it before every route and one
// with no store to ask would have to refuse everybody or let something else
// decide.
//
// The returned closer releases the record's database connection.
func NewFromEnv(ctx context.Context, reader client.Reader, graph authz.Checker, log *slog.Logger) (*Server, func(), error) {
	return NewFromEnvWithMailboxes(ctx, reader, nil, graph, log)
}

// NewFromEnvWithMailboxes is NewFromEnv for a registrar that can write down
// what is to become of a removed person's mailbox: mailboxes is where.
func NewFromEnvWithMailboxes(ctx context.Context, reader client.Reader, mailboxes Mailboxes, graph authz.Checker, log *slog.Logger) (*Server, func(), error) {
	if graph == nil {
		return nil, nil, fmt.Errorf("the registrar needs the authorization store (OPENFGA_API_URL): it decides who may manage people")
	}
	cluster := os.Getenv("GENTIAN_DEPLOYMENTS_CLUSTER_ID")
	if cluster == "" {
		return nil, nil, fmt.Errorf("the registrar needs GENTIAN_DEPLOYMENTS_CLUSTER_ID: the cluster is what cluster verbs are asked about")
	}
	issuer := os.Getenv("REGISTRAR_ISSUER_BASE_URL")
	if issuer == "" {
		return nil, nil, fmt.Errorf("the registrar needs REGISTRAR_ISSUER_BASE_URL to verify a caller's token")
	}
	verifier, err := authn.NewVerifier(authn.Config{
		IssuerBase: issuer,
		JWKSBase:   os.Getenv("REGISTRAR_JWKS_BASE_URL"),
		// The zone's token, minted for the director and relayed here by a
		// console as it is relayed to the director.
		Audience: envvar.Or("REGISTRAR_AUDIENCE", "gentian-director"),
	})
	if err != nil {
		return nil, nil, err
	}

	// How the registrar speaks for Keycloak: one credential per realm, handed
	// over by the operator as a mounted Secret with a key per realm. The
	// source re-reads, because on a first install the operator writes the
	// Secret minutes after this process starts and a tenant's realm arrives
	// later still; a realm with no credential yet is a 503 naming it, from
	// the route.
	realmDir := envvar.Or("REGISTRAR_REALM_CREDENTIALS_PATH", "/etc/gentian/realms")
	idClient, err := identity.New(identity.Config{
		// In-cluster. The public issuer refuses /admin by design.
		BaseURL: envvar.Or("REGISTRAR_IDENTITY_BASE_URL", issuer),
		Source:  identity.NewDirectorySource(realmDir, identity.ClientID),
		// The platform tenant's people who hold a cluster role by name,
		// from the Cluster claim on every write. The registrar refuses to
		// change their accounts (identity/guard.go).
		PlatformRoleHolders: ClaimPlatformRoleHolders(reader),
		Logger:              log,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("identity: %w", err)
	}
	if realms := idClient.Realms(); len(realms) == 0 {
		log.Info("no realm credentials yet; the operator writes one per realm", "path", realmDir)
	} else {
		log.Info("speaking for realms", "realms", realms, "path", realmDir)
	}

	// The durable record of who was allowed to ask for a change to a person.
	// Optional on purpose: a cluster whose database has not been provisioned
	// yet keeps the log line and starts anyway, because refusing to serve at
	// all would take the people screens down over an audit trail. The warning
	// says which it is.
	var authorityRecord *record.Store
	var invitations Invitations
	closer := func() {}
	if dsn := os.Getenv("REGISTRAR_DATABASE_URL"); dsn != "" {
		authorityRecord, err = record.Open(ctx, dsn, recordRetention(log))
		if err != nil {
			return nil, nil, fmt.Errorf("registrar database: %w", err)
		}
		closer = authorityRecord.Close
		go pruneRecord(ctx, authorityRecord, log)
		// The same database keeps a request to invite a tenant's
		// administrator until the tenant is ready.
		invitations = authorityRecord
	} else {
		log.Warn("REGISTRAR_DATABASE_URL is not set; identity actions are logged but not recorded, " +
			"and an administrator's invitation cannot be kept for a tenant that is not ready")
	}

	// The components that vouch for people, each with the hash of its own
	// key, as the operator writes them into a ConfigMap that is mounted
	// here. Followed for as long as the process runs: a component is
	// installed long after this starts, and one that stops declaring the
	// requirement must stop being recognized without a restart.
	vouchingKeys := &VouchingKeys{}
	go vouchingKeys.Follow(ctx, envvar.Or("REGISTRAR_VOUCHING_KEYS", "/etc/gentian/vouching/keys.json"), 5*time.Second, log, VouchingKeysList)

	// The components tenants let give some of their positions, each with the
	// hash of its own key, written and followed the same way.
	positionGivers := &PositionGivers{}
	go positionGivers.Follow(ctx, envvar.Or("REGISTRAR_POSITION_GIVERS", "/etc/gentian/position-givers/keys.json"), 5*time.Second, log, PositionGiversList)

	// The components tenants let make accounts in their realm, written and
	// followed the same way.
	accountCommissioners := &AccountCommissioners{}
	go accountCommissioners.Follow(ctx, envvar.Or("REGISTRAR_ACCOUNT_COMMISSIONERS", "/etc/gentian/account-commissioners/keys.json"),
		5*time.Second, log, AccountCommissionersList)

	// The Tenants, and -- for one that is not there -- its Argo CD
	// Application, which says whether its creation failed.
	tenants := &ClusterTenants{
		Client:               reader,
		KernelDomain:         os.Getenv("KERNEL_DOMAIN"),
		Applications:         reader,
		ApplicationNamespace: layout.Namespace(layout.GitOps),
	}
	srv, err := New(Config{
		Authn:             verifier,
		Consent:           verifier,
		Authz:             graph,
		Tenants:           tenants,
		Identity:          idClient,
		Record:            authorityRecord,
		Mailboxes:         mailboxes,
		Log:               log,
		Cluster:           cluster,
		InviteClientID:    os.Getenv("REGISTRAR_INVITE_CLIENT_ID"),
		InviteRedirectURI: os.Getenv("REGISTRAR_INVITE_REDIRECT_URI"),
		// Where a tenant's desktop API answers, %s for the tenant: the
		// settings templates an invitation may apply live there.
		DesktopAPI:           os.Getenv("REGISTRAR_DESKTOP_API_URL"),
		VouchingKeys:         vouchingKeys,
		PositionGivers:       positionGivers,
		AccountCommissioners: accountCommissioners,
		Invitations:          invitations,
		InvitationExpiry:     invitationExpiry(log),
		RoleHolders:          ClaimRoleHolders(reader),
		Rights:               operatorRightsFromEnv(log),
	})
	if err != nil {
		closer()
		return nil, nil, err
	}
	srv.Addr = envvar.Or("REGISTRAR_ADDR", ":9445")
	return srv, closer, nil
}

// recordRetention is how long an authority record is kept, from
// REGISTRAR_RECORD_RETENTION (a Go duration). Personal data needs a horizon
// somebody chose, and an unparseable value is a misconfiguration worth saying
// out loud rather than silently becoming the default.
func recordRetention(log *slog.Logger) time.Duration {
	raw := os.Getenv("REGISTRAR_RECORD_RETENTION")
	if raw == "" {
		return record.DefaultRetention
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Warn("REGISTRAR_RECORD_RETENTION is not a duration; using the default",
			"value", raw, "default", record.DefaultRetention.String())
		return record.DefaultRetention
	}
	return d
}

// invitationExpiry is how long a request to invite a tenant's administrator
// waits for its tenant, from REGISTRAR_INVITATION_EXPIRY (a Go duration). The
// request holds a person's address for that long at most.
func invitationExpiry(log *slog.Logger) time.Duration {
	raw := os.Getenv("REGISTRAR_INVITATION_EXPIRY")
	if raw == "" {
		return DefaultInvitationExpiry
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Warn("REGISTRAR_INVITATION_EXPIRY is not a duration; using the default",
			"value", raw, "default", DefaultInvitationExpiry.String())
		return DefaultInvitationExpiry
	}
	return d
}

// pruneRecord removes what is past the horizon, once at start and daily after.
//
// In the process rather than a CronJob: it is one DELETE against a database
// only this process has a credential for, and a CronJob would need its own
// copy of that credential to run it.
func pruneRecord(ctx context.Context, store *record.Store, log *slog.Logger) {
	for {
		pruneCtx, cancel := context.WithTimeout(ctx, time.Minute)
		n, err := store.Prune(pruneCtx)
		cancel()
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			log.Error("could not prune the authority record", "error", err.Error())
		case n > 0:
			log.Info("pruned authority records past their retention", "rows", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(24 * time.Hour):
		}
	}
}

// operatorRightsFromEnv is the way to the operator's listener, which gives
// and takes what a person holds, or nil where none is configured: a
// registrar that then says so on the routes that need it.
func operatorRightsFromEnv(log *slog.Logger) Rights {
	base := os.Getenv("REGISTRAR_LIFECYCLE_URL")
	if base == "" {
		log.Warn("no way to the operator: positions and roles cannot be given here", "setting", "REGISTRAR_LIFECYCLE_URL")
		return nil
	}
	return NewOperatorRights(base, envvar.Or("REGISTRAR_LIFECYCLE_TOKEN_FILE", "/var/run/secrets/gentian/operator/token"))
}
