GOPATH ?= $(HOME)/go
LOCALBIN ?= $(GOPATH)/bin
export PATH := $(PATH):/usr/local/go/bin:$(LOCALBIN)

SHELL := /bin/bash

CONTROLLER_GEN ?= controller-gen
KUBECONFORM ?= kubeconform
KUBECONFORM_VERSION ?= v0.6.7

CRD_OPTIONS ?= crd
BOILERPLATE := api/hack/boilerplate.go.txt

IMG ?= ghcr.io/gentian-org/gentian-os:latest

# Crossplane CLI/core version used for install-tools, CI, and schema validation.
# Read from versions.yaml so the pin exists once — it was previously duplicated
# here, in install.sh and in scripts/bootstrap/install-crossplane-cli.sh, in two spellings.
CROSSPLANE_CLI_VERSION ?= $(shell bash scripts/lib/versions.sh crossplane cli)
CROSSPLANE_IMAGE ?= xpkg.crossplane.io/crossplane/crossplane:$(CROSSPLANE_CLI_VERSION)

# Envtest binaries — set KUBEBUILDER_ASSETS to override (e.g. in CI via setup-envtest)
KUBEBUILDER_ASSETS ?= /tmp/envtest-bins/k8s/1.32.0-linux-amd64
export KUBEBUILDER_ASSETS

.PHONY: verify lint-chart-schemas install-kubeconform install-tools all build generate manifests gen-platform-version gen-docs test lint docker-build clean install-plugin uninstall-plugin validate-steps gen-credentials gen-authz-model check-credentials lint-cluster-config-keys lint-rbac-coverage lint-marker-ascii test-bootstrap-token-classification test-stale-bao-token test-derived-key-check test-cert-manager-dns01-args test-lb-annotations test-ways-in test-edge-key-exchange test-gardener-dns-provider test-api-service-host-opt-out test-director-deployments-branch test-step0-sync test-in-cluster-git test-user-tenant-scaffold test-stage-values-scaffold test-catalogue-default test-platform-role-groups test-kubectl-gentian test-bootstrap-switches test-operator-network-policy test-store-network-policies test-llm-models test-kernel-network-policies gen-kernel-network-policies test-wildcard-cache test-dns-credential-check test-internal-ca test-scratch-storage-class test-credential-catalogue-wanted test-abort-report-subshell test-bundle-signing test-dns-credential-single-writer test-dns-provider-infomaniak test-dns-names lint-infra-packages test-kernel-chart-single-writer lint-composed-resource-names lint-qualified-resource-names lint-step-credentials test-step-credentials test-qualified-resource-names lint-sequencer-targets lint-eso-readable-paths lint-template-placeholders lint-portability lint-image-digests check-render-fixtures lint-resolvable lint-unreachable lint-bootstrap-apps lint-step-contracts lint-job-scripts lint-claim-defaults lint-live-identifiers lint-password-schemes test-policy test-policy-openbao test-policy-authz verify-authz-vocabulary test-director-contract run-director-dev lint-namespace-layout lint-retired-namespaces verify-claim-applied verify-argocd-config verify-image-updates gen-provider-rbac lint-provider-rbac lint-provider-activation lint-composed-provider-fields test-provider-activation test-vault-provider-signin refresh-provider-types test-default-profile-digest test-initial-install-approvals test-store-catalogues lint-credential-validators lint-credential-catalogue test-openbao-cli-download test-openbao-storage-switch test-openbao-snapshot verify-openbao-cli-release lint-image-pins lint-listener-tag lint-mail-policy-tag lint-version-pins lint-pvc-sync-wave test-argocd-repo-credentials test-signing-key-lookup test-secret-mode test-dry-run-changes-nothing test-install-settings test-mail-egress test-mail-listeners test-bootstrap-reads-claim test-secrets-at-rest test-log-forwarding test-activation-token test-realm-smtp-settings test-realm-smtp-lab test-mail-edge-lab test-mail-send-lab test-mailbox-exchange-lab test-mail-labs test-admin-api-scope-lab test-service-identity-signin-lab test-object-storage-lab test-build-pin test-bootstrap-app-drift test-bootstrap-root test-one-cluster test-namespace-teardown test-teardown-lock test-release-helpers test-operator-objects test-argo-stale-operation test-interrupted-helm-install test-claims-kinds test-build-images test-cache-auth test-yq-documents test-sizes test-identity-mail-mode test-realm-mail-secret-check test-edge-spread test-edge-annotations test-ui-charts-from-release-index

all: generate build test

## Build the module (operator manager)
build:
	go build -o bin/manager ./cmd/main.go

## Install the kubectl-gentian plugin and gtnctl symlink to ~/.local/bin
install-plugin:
	install -d $(HOME)/.local/bin
	@# The copy says where it came from, so it can tell when it is out of date.
	sed -e 's|^GENTIAN_PLUGIN_SOURCE=.*|GENTIAN_PLUGIN_SOURCE="$(CURDIR)"|' \
	    -e "s|^GENTIAN_PLUGIN_COMMIT=.*|GENTIAN_PLUGIN_COMMIT=\"$$(git -C $(CURDIR) rev-parse HEAD 2>/dev/null)\"|" \
	    scripts/kubectl-gentian > $(HOME)/.local/bin/kubectl-gentian.new
	install -m 0755 $(HOME)/.local/bin/kubectl-gentian.new $(HOME)/.local/bin/kubectl-gentian
	rm -f $(HOME)/.local/bin/kubectl-gentian.new
	ln -sf kubectl-gentian $(HOME)/.local/bin/gtnctl
	@echo "Installed kubectl-gentian and gtnctl (-> kubectl-gentian) to $(HOME)/.local/bin"
	@command -v kubectl-gentian >/dev/null 2>&1 || \
		echo "NOTE: $(HOME)/.local/bin is not on your PATH — add it to use 'kubectl gentian'."

## Remove the kubectl-gentian plugin and gtnctl symlink from ~/.local/bin
##
## The installer no longer removes these on --uninstall: tearing one cluster
## down should not disarm the CLI that manages the others. Removal is a host
## operation, so it is a host command.
uninstall-plugin:
	rm -f $(HOME)/.local/bin/kubectl-gentian $(HOME)/.local/bin/gtnctl
	@echo "Removed kubectl-gentian and gtnctl from $(HOME)/.local/bin"
	@if [ -e /usr/local/bin/kubectl-gentian ] || [ -e /usr/local/bin/gtnctl ]; then \
		echo "An older install left copies in /usr/local/bin. Remove them with:"; \
		echo "  sudo rm -f /usr/local/bin/kubectl-gentian /usr/local/bin/gtnctl"; \
	fi

## Run unit tests
# internal/controller uses envtest whose watch goroutines conflict with -race;
# all other packages are tested with the race detector enabled.
test:
	go test $$(go list ./... ./api/... | grep -v 'internal/controller') -race
	# -timeout, because envtest waits are bounded at 3 minutes each: enough
	# simultaneous failures would exceed Go's 10-minute default and replace
	# readable per-test failures with a whole-package panic dump.
	go test ./internal/controller/... -timeout 20m

## Generate deepcopy methods
generate:
	$(CONTROLLER_GEN) object:headerFile="$(BOILERPLATE)" paths="./api/..."

## Generate CRD manifests and sync them into the Helm chart crds/ directory
manifests:
	$(CONTROLLER_GEN) $(CRD_OPTIONS) paths="./api/..." output:crd:artifacts:config=config/crd
	@# Not a blanket copy: Apps and XTenants are Crossplane XRD-generated, and
	@# Helm claims server-side apply ownership of everything in crds/, so shipping
	@# them there fights Crossplane for the same objects — see crds/README.md.
	@# The blanket copy used to drop both into crds/ on every run, leaving two
	@# untracked files one commit away from breaking the install.
	@for f in config/crd/gentianos.io_*.yaml; do \
		case "$$f" in *_apps.yaml|*_xtenants.yaml) continue ;; esac; \
		cp "$$f" charts/gentian-os/crds/; \
	done
	@# Both binaries carry every definition they were built with -- the chart's
	@# CRDs and the Crossplane XRDs -- to compare with what a cluster serves
	@# (internal/schemacheck). Copied here, and the names the operator may
	@# read written as an rbac marker, so before the rbac run below.
	python3 scripts/gen/gen-definitions.py
	@# RBAC is generated from the +kubebuilder:rbac markers, which live in
	@# ./internal/... — NOT ./api/..., where the CRD run above looks. Scanning
	@# only ./api/... is what let the chart's hand-written ClusterRole drift from
	@# the markers for eleven separate permissions; see scripts/gen/gen-clusterrole.py.
	$(CONTROLLER_GEN) rbac:roleName=gentian-os paths="./internal/..." output:rbac:artifacts:config=config/rbac
	python3 scripts/gen/gen-clusterrole.py

## The director embeds the authorization model it checks against; this copies
## the repository's model.json to where the embed reads it, so the code and the
## model it was tested with cannot be separated.
gen-authz-model:
	cp authz/model/v1/model.json internal/director/authz/model.json

## Render the Keycloak login theme sources into the ConfigMap Argo CD applies
gen-theme:
	python3 scripts/gen/gen-keycloak-theme-configmap.py

## Render credentials.yaml into the packaged CredentialRequirement CRs
gen-credentials:
	python3 scripts/gen/gen-credential-requirements.py

## Regenerate the provider-kubernetes ClusterRole from provider-kubernetes-kinds.yaml
gen-provider-rbac:
	python3 scripts/gen/gen-provider-rbac.py

## Regenerate the director's cluster-setting defaults from the Cluster XRD
gen-cluster-setting-defaults:
	python3 scripts/gen/gen-cluster-setting-defaults.py

## Write the platform's version line from the chart's version
gen-platform-version:
	python3 scripts/gen/gen-platform-version.py

## Write the generated reference pages under docs/ (CRDs, install flags and
## steps, the kubectl gentian synopsis, versions, namespaces) and docs/llms.txt
gen-docs:
	python3 scripts/gen/gen-docs.py

## Both generate and manifests in order
gen-all: generate manifests gen-theme gen-credentials gen-provider-rbac gen-cluster-setting-defaults gen-platform-version gen-authz-model gen-kernel-network-policies gen-docs

## The pages scripts/gen/gen-docs.py writes; verify-gen checks them by status,
## not by diff, so a new page counts as drift until it is committed.
GEN_DOCS := docs/reference/crds.md docs/reference/install-steps.md docs/reference/commands-synopsis.md docs/reference/versions.md docs/reference/namespaces.md docs/llms.txt

## Verify generated files are up to date (CI check)
verify-gen: gen-all
	python3 scripts/gen/gen-credential-requirements.py --check
	@# git diff does not see a file that was never added. A definition copied
	@# for the first time is exactly that, and a build without it would not
	@# check the kind at all.
	@test -z "$$(git status --porcelain --untracked-files=all internal/schemacheck/definitions/ | grep '^??')" || (echo "A newly embedded definition is not committed: git add internal/schemacheck/definitions/" && exit 1)
	git diff --exit-code api/ internal/director/authz/model.json internal/director/gitops/settings_defaults.go internal/platformversion/line.go crossplane/compositions/cluster-default.yaml crossplane/tests/unit/render/ config/crd/ charts/gentian-os/crds/ internal/schemacheck/ charts/gentian-os/templates/clusterrole.yaml kernel/services/keycloak-idp/manifests/ kernel/credentials/ crossplane/providers/provider-rbac.yaml kernel/security/network-policies/ || (echo "Generated files are out of date. Run 'make gen-all'." && exit 1)
	@# The same for the generated docs pages: a page written for the first
	@# time, or rewritten, is a change the diff above would not see while it
	@# is untracked, so any status line at all under these paths fails.
	@test -z "$$(git status --porcelain --untracked-files=all -- $(GEN_DOCS))" || (git status --porcelain --untracked-files=all -- $(GEN_DOCS); echo "Generated docs are out of date or not committed. Run 'make gen-docs' and git add them." && exit 1)

## Tidy module dependencies
tidy:
	go mod tidy

## Run every linter the CI Lint job runs (Go, YAML, shell)
lint: lint-go lint-yaml lint-shell lint-docs lint-spelling lint-chart-schemas

## Everything CI runs, in one target. A local gate set that is a subset of
## CI's reports green on work CI will reject.
verify: verify-gen lint test test-unit
	@bash install.sh --explain >/dev/null
	@printf '\n\033[0;32mThe local gates are green.\033[0m\n'


# The documentation site, built as CI builds it; GENTIAN_APPS_DIR and
# GENTIAN_UI_DIR name local checkouts of the other repositories (optional).
docs-site:
	cd site && npm ci --no-audit --no-fund && python3 prepare.py && npm run build

lint-docs:
	python3 scripts/lint/lint-docs.py
	python3 scripts/lint/lint-metrics.py

# codespell reads .codespellrc; the British spellings are lint-docs' job.
lint-spelling:
	codespell docs README.md GETTING-STARTED.md AGENTS.md CONTRIBUTING.md SECURITY.md LICENSING.md

## Run golangci-lint (install from https://golangci-lint.run/usage/install/)
lint-go: lint-result-with-error
	golangci-lint run ./...
	@# The API module carries its own license header and its own config for it.
	cd api && golangci-lint run ./...

## Run yamllint over the repo, as .github/workflows/ci.yaml does
lint-yaml:
	yamllint -c .yamllint.yml .

## Every chart under charts/infra (and the vendored OpenFGA chart) is what its
## committed package in charts/infra/packages holds. provider-helm upgrades a
## Release only when the chart version changes, so a changed source needs a new
## version and a new package (scripts/tools/publish-infra-charts.sh).
lint-infra-packages:
	@bash scripts/tools/publish-infra-charts.sh --check

## Run shellcheck over every tracked shell script, as .github/workflows/ci.yaml does.
## The file list and flags must match CI exactly: -x follows sourced files, and no
## -S filter means info/style findings fail the build too. Hand-rolling a narrower
## invocation is how an SC2153 reached develop green-looking.
lint-shell: validate-steps lint-result-with-error lint-step-contracts lint-resolvable lint-unreachable lint-bootstrap-apps lint-credential-fields lint-credential-validators lint-credential-catalogue lint-claim-defaults lint-live-identifiers lint-cluster-config-keys lint-template-placeholders lint-provider-rbac lint-provider-activation lint-composed-provider-fields lint-password-schemes lint-rbac-coverage lint-composed-resource-names lint-qualified-resource-names lint-step-credentials test-step-credentials test-qualified-resource-names lint-sequencer-targets lint-eso-readable-paths lint-marker-ascii lint-scaffold-schemas lint-plan-defaults lint-legacy-profile-fields lint-step-order test-bootstrap-token-classification test-stale-bao-token test-derived-key-check test-cert-manager-dns01-args test-lb-annotations test-ways-in test-edge-key-exchange test-gardener-dns-provider test-api-service-host-opt-out test-director-deployments-branch test-step0-sync test-in-cluster-git test-user-tenant-scaffold test-stage-values-scaffold test-catalogue-default test-platform-role-groups test-kubectl-gentian test-bootstrap-switches test-operator-network-policy test-store-network-policies test-llm-models test-kernel-network-policies test-wildcard-cache test-dns-credential-check test-internal-ca test-scratch-storage-class test-credential-catalogue-wanted test-abort-report-subshell test-bundle-signing test-dns-credential-single-writer test-dns-provider-infomaniak test-dns-names lint-infra-packages test-kernel-chart-single-writer test-openbao-cli-download test-openbao-storage-switch test-openbao-snapshot lint-image-pins lint-listener-tag lint-mail-policy-tag lint-version-pins lint-pvc-sync-wave test-argocd-repo-credentials test-signing-key-lookup test-secret-mode test-dry-run-changes-nothing test-one-cluster test-install-settings test-mail-egress test-mail-listeners test-bootstrap-reads-claim test-secrets-at-rest test-log-forwarding test-activation-token test-realm-smtp-settings test-provider-activation test-vault-provider-signin test-default-profile-digest test-initial-install-approvals test-store-catalogues test-build-pin test-bootstrap-app-drift test-bootstrap-root test-namespace-teardown test-teardown-lock test-release-helpers test-operator-objects test-argo-stale-operation test-interrupted-helm-install test-claims-kinds test-build-images test-cache-auth test-yq-documents test-sizes test-identity-mail-mode test-realm-mail-secret-check test-edge-spread test-edge-annotations test-ui-charts-from-release-index
	@git ls-files -z -- '*.sh' | xargs -0 shellcheck -x scripts/kubectl-gentian

## Round-trip the recovery kit: export one, load it back, prove every value
## returns byte-exact. Needs no cluster; skips when age is absent, because the
## openssl fallback reads its passphrase from a terminal.
verify-recovery-kit:
	@bash scripts/tools/verify-recovery-kit.sh
	@bash scripts/tests/test-backup-key-change.sh

## E-03 must tell the bootstrap credential apart from the cluster-admin session
## every run carries after handover. Stubs the bao CLI; needs no cluster.
test-bootstrap-token-classification:
	@bash scripts/tests/test-bootstrap-token-classification.sh

## An expired BAO_TOKEN left in the shell is dropped, not used; B-10 tells a
## key it cannot read from a missing one. Stubs the vault; needs no cluster.
test-stale-bao-token:
	@bash scripts/tests/test-stale-bao-token.sh

## B-07 runs again when a reader of a vault path it derives is not Ready, so a
## key a release adds reaches an installed cluster. Stubs kubectl; no cluster.
test-derived-key-check:
	@bash scripts/tests/test-derived-key-check.sh

test-cert-manager-dns01-args:
	@bash scripts/tests/test-cert-manager-dns01-args.sh

## The claim's lbAnnotations reach the edge Service verbatim (#1365)
test-lb-annotations:
	@bash scripts/tests/test-lb-annotations.sh

## The kernel's own components are given the cluster's public names in their host table; the installer makes a way in's Service only where it is missing (#1894)
test-ways-in:
	@bash scripts/tests/test-ways-in.sh

## The edge and the mail server agree to the hybrid key exchange group; the edge logs the TLS version (#1586, #1587)
test-edge-key-exchange:
	@bash scripts/tests/test-edge-key-exchange.sh

## dnsProvider gardener: edge annotations, no DNS-01, the interview's default (#1366)
test-gardener-dns-provider:
	@bash scripts/tests/test-gardener-dns-provider.sh

test-api-service-host-opt-out:
	@bash scripts/tests/test-api-service-host-opt-out.sh

test-ui-charts-from-release-index:
	@bash scripts/tests/test-ui-charts-from-release-index.sh

test-director-deployments-branch:
	@bash scripts/tests/test-director-deployments-branch.sh

## Step 0 syncs the deployments checkout before reading it, with no path
## configured and under set -u, the way the installer runs. Needs no cluster.
test-step0-sync:
	@bash scripts/tests/test-step0-sync.sh

test-in-cluster-git:
	@bash scripts/tests/test-in-cluster-git.sh

## test-user-tenant-scaffold: what step 0 writes for the user tenant of a
## single-tenancy cluster, and that it writes nothing under multi. The one
## tenant the installer ever creates: held to the Tenant CRD, admitted by
## nothing before the handover, never rewritten, never brought back.
test-user-tenant-scaffold:
	@bash scripts/tests/test-user-tenant-scaffold.sh

## test-initial-install-approvals: what the initial install approves of the
## add-ons it placed, and that no later run approves anything.
test-initial-install-approvals:
	@bash scripts/tests/test-initial-install-approvals.sh

## test-operator-objects: E-05 holds the install to the catalog and every
## declared tenant being synced -- their gentianos.io CRDs arrive after their
## ApplicationSets -- asks Argo CD again for a failed one, and fails naming
## the tenant and Argo CD's message. D-01 asks again first. No cluster.
test-operator-objects:
	@bash scripts/tests/test-operator-objects.sh

## test-argo-stale-operation: an automated sync still retrying sources the
## Application no longer has is stopped, so the current ones are synced; one a
## person asked for, or on the current sources, is left alone. No cluster.
test-argo-stale-operation:
	@bash scripts/tests/test-argo-stale-operation.sh

## test-interrupted-helm-install: a Release whose install a provider-helm
## restart cut off is installed again; one still installing, or with a recorded
## outcome, is left alone. No cluster.
test-interrupted-helm-install:
	@bash scripts/tests/test-interrupted-helm-install.sh

## test-claims-kinds: step 0 commits a claim only of a kind crossplane/xrds/
## or the operator chart's CRDs define, the seeded PlatformSecurityPolicy
## among them. No cluster.
test-claims-kinds:
	@bash scripts/tests/test-claims-kinds.sh

## test-build-images: pre-flight checks every image CI builds from the
## operator's commit, at each tag a run pins, and the list matches what CI
## builds and what the bootstrap pins. No cluster, no registry.
test-build-images:
	@bash scripts/tests/test-build-images.sh

## test-stage-values-scaffold: step 0 writes profiles/_base.yaml and
## profiles/<stage>.yaml when the deployments repository has none, never
## rewrites one, and commits both. No cluster.
test-stage-values-scaffold:
	@bash scripts/tests/test-stage-values-scaffold.sh

## test-catalogue-default: which of gentian-apps's two catalogs a new Cluster
## claim names -- the released one for a release tag or main, the development
## one for any other branch, GENTIAN_CATALOGUE_URL over both -- and that an
## existing claim is left alone. No cluster, no network.
test-catalogue-default:
	@bash scripts/tests/test-catalogue-default.sh

## test-platform-role-groups: a new Cluster claim names a group for admin
## alone, and the kernel realm's bootstrap Job makes no security officers'
## group. A stand-in for kubectl; no cluster.
test-platform-role-groups:
	@bash scripts/tests/test-platform-role-groups.sh

## test-kubectl-gentian: the CLI's commands for a tenant's own domain and for
## what a tenant has on the internet -- the request each sends, that a change
## is confirmed before it is sent, and that a refusal is the director's own
## words. The plugin runs against stand-ins for kubectl and curl. No cluster,
## no network.
test-kubectl-gentian:
	@bash scripts/tests/test-kubectl-gentian.sh

## The bootstrap chart's phase switches render as the installer passes them
## (--set-string, so "false" is a string). Needs helm, no cluster.
test-bootstrap-switches:
	@bash scripts/tests/test-bootstrap-switches.sh

## The NetworkPolicy on the operator's pods lists every port the operator
## serves and opens the listener's to the director and the usher alone.
## Needs helm, no cluster.
test-operator-network-policy:
	@bash scripts/tests/test-operator-network-policy.sh

## The NetworkPolicy on each shared store -- PostgreSQL, MariaDB, the cache, SeaweedFS --
## selects that server's pods, lists or records as closed every port they
## declare, and admits every client of scripts/tests/store-clients.yaml and
## nobody it says to refuse. Needs helm, no cluster.
test-store-network-policies:
	@bash scripts/tests/test-store-network-policies.sh

test-mail-listeners:
	@bash scripts/tests/test-mail-listeners.sh

## The bootstrap chart reads the cluster's settings from the Cluster claim,
## passed as a values file as it is: the file alone decides the render, a
## field it leaves out has the XRD's default, and what B-01 names on the
## command line renders the same. Needs helm, no cluster.
test-bootstrap-reads-claim:
	@bash scripts/tests/test-bootstrap-reads-claim.sh

## The models the gateway offers are the Cluster claim's spec.llm: the
## gateway's chart writes them into its configuration file from the claim the
## LLM ApplicationSet hands it, a provider's token stays in its Secret, and
## the gateway takes models from nowhere else. Needs helm, no cluster.
test-llm-models:
	@bash scripts/tests/test-llm-models.sh

## The kernel namespaces refuse an ingress nothing lists, and the list is
## internal/kernel/kernelnet/inventory.yaml. Holds what the repository deploys
## into a kernel namespace to that list (every port, every webhook, every
## pinned version), and the installer's switch to what it says. Rendered with
## helm, no cluster.
test-kernel-network-policies:
	@bash scripts/tests/test-kernel-network-policies.sh

## Write the kernel namespaces' NetworkPolicies from the inventory.
gen-kernel-network-policies:
	@go run ./internal/kernel/kernelnet/gen kernel/security/network-policies/kernel-network-policies.yaml

## The mail edge in front of the real Postfix and Dovecot, in local
## containers: the client's address through the proxy, TLS ending at the
## servers, the PROXY-protocol ports refusing anything without a header, the
## limits. Needs docker, helm and the network, so it is its own target and
## not part of verify.
test-mail-edge-lab:
	@bash scripts/tests/test-mail-edge-lab.sh

## The Postfix of a cluster that hosts no mailboxes, with its login check,
## in front of a provider that demands a login: a workspace's login submits
## and the provider sees Postfix's, the provider's login is refused, a bounce
## is counted and a deferred message shows in the queue metrics. Needs docker,
## helm and the network, so it is its own target and not part of verify.
test-mail-send-lab:
	@bash scripts/tests/test-mail-send-lab.sh

## A realm asked to send mail sends it: the Keycloak the chart pins beside a
## mail server that demands a login, the kernel realm written by the
## installer's request in every mail mode and a tenant realm as the
## Composition declares it, each with a login of its own. Needs docker and the
## network, so it is its own target and not part of verify.
test-realm-smtp-lab:
	@bash scripts/tests/test-realm-smtp-lab.sh

## An agent bridge opens a person's mailbox with the token it is handed for a
## call, and nothing else does: Keycloak's token exchange and Dovecot's token
## check. Needs docker and the network, so it is its own target and not part
## of verify.
test-mailbox-exchange-lab:
	@bash scripts/tests/test-mailbox-exchange-lab.sh

## Every mail lab, as the CI job Mail labs runs them. Each runs even when one
## before it failed, and the target fails if any did.
test-mail-labs:
	@rc=0; for t in test-mail-edge-lab test-mail-send-lab test-realm-smtp-lab test-mailbox-exchange-lab; do \
		echo "== $$t"; $(MAKE) --no-print-directory $$t || rc=1; \
	done; exit $$rc

## The master realm's service accounts keep the Admin REST API across the
## upgrade to Keycloak 26.8.2, which refuses a token without the kc-admin-api
## scope: the installer's shell on 26.8.0, the same database on 26.8.2, and a
## new one. Needs docker and the network, so it is its own target and not
## part of verify.
test-admin-api-scope-lab:
	@bash scripts/tests/test-admin-api-scope-lab.sh

## Nobody signs in as a service identity: the tenant realm's browser,
## password grant and device door flows, as the composition renders them,
## built in the Keycloak the chart pins with the platform's extension, deny an
## account marked gentianAccount: service even with the right password or a
## device password. Needs docker and the network, so it is its own target and
## not part of verify.
test-service-identity-signin-lab:
	@bash scripts/tests/test-service-identity-signin-lab.sh

## The Jobs that move a tenant's objects -- bucket, capture, upload, manifest,
## restore, bundle deletion, purge -- run container by container against the
## object store the platform deploys, with the storage tools image built here.
## Needs docker and go, so it is its own target and not part of verify.
test-object-storage-lab:
	@bash scripts/tests/test-object-storage-lab.sh

test-wildcard-cache:
	@bash scripts/tests/test-wildcard-cache.sh

## C-03 asks whether the DNS credential exists without needing an OpenBao
## token, and says "could not check" rather than "missing" when it cannot tell.
test-dns-credential-check:
	@bash scripts/tests/test-dns-credential-check.sh

## The kernel cache's start script, in the pinned image: no password and the
## old password after a rotation are refused, saved users survive a restart.
## Needs helm and docker; skips without them, except under CI.
test-cache-auth:
	@bash scripts/tests/test-cache-auth.sh

## Names read from a file of several documents carry no `---`, with either
## program installed as yq.
test-yq-documents:
	@bash scripts/tests/test-yq-documents.sh

# One size per cluster: the table, the library that reads it, and the steps.
test-sizes:
	@bash scripts/tests/test-sizes.sh

## The identity service is told the cluster's mail mode, which decides who
## writes keycloak-smtp-credentials.
test-identity-mail-mode:
	@bash scripts/tests/test-identity-mail-mode.sh

## D-03's check tells the keycloak-smtp-credentials the step writes from one an
## earlier install left, and one apply settles it.
test-realm-mail-secret-check:
	@bash scripts/tests/test-realm-mail-secret-check.sh

## A-05's check sees an edge EnvoyProxy without the chart's spread rule.
test-edge-spread:
	@bash scripts/tests/test-edge-spread.sh

test-edge-annotations:
	@bash scripts/tests/test-edge-annotations.sh

## A purge deletes a namespace's contents itself and finalizes the namespace
## only once it is empty, and fails naming what is left; A-01 warns about
## objects older than their namespace; A-02..A-05 check() want running
## Deployments, not only a release record. kubectl is a stand-in; no cluster.
test-namespace-teardown:
	@bash scripts/tests/test-namespace-teardown.sh

## An uninstall or a purge takes the teardown lock, however a purge is
## confirmed, and a second one is refused while it is held; exiting removes the
## lock and still kills the port-forwards. Library only; no cluster.
test-teardown-lock:
	@bash scripts/tests/test-teardown-lock.sh

## What the retry wrappers and the paths that delete, wait and strip
## finalizers ask of kubectl, helm and bao, held to a recorded transcript.
## Library and steps only; no cluster.
test-release-helpers:
	@bash scripts/tests/test-release-helpers.sh

test-internal-ca:
	@bash scripts/tests/test-internal-ca.sh

## A-10's scratch StorageClass: the default class with reclaimPolicy Delete,
## replaced only while no volume uses it. No cluster.
test-scratch-storage-class:
	@bash scripts/tests/test-scratch-storage-class.sh

## A PersistentVolumeClaim syncs in the wave of the workload that mounts it (#1802)
lint-pvc-sync-wave:
	@python3 scripts/lint/lint-pvc-sync-wave.py

test-credential-catalogue-wanted:
	@bash scripts/tests/test-credential-catalogue-wanted.sh

test-abort-report-subshell:
	@bash scripts/tests/test-abort-report-subshell.sh

## The bundle signing key is seeded once, from the recovery kit or at random,
## the kit carries it, and the Cluster claim is given its id once. Stubs bao;
## needs no cluster.
test-bundle-signing:
	@bash scripts/tests/test-bundle-signing.sh

test-dns-credential-single-writer:
	@bash scripts/tests/test-dns-credential-single-writer.sh

# A zone at Infomaniak: a webhook for the DNS-01 solver, a webhook for the
# records, one token checked scope by scope.
test-dns-provider-infomaniak:
	@bash scripts/tests/test-dns-provider-infomaniak.sh

test-dns-names:
	@bash scripts/tests/test-dns-names.sh

# One writer per kernel object: the bootstrap chart or the operator's chart.
test-kernel-chart-single-writer:
	@bash scripts/tests/test-kernel-chart-single-writer.sh

## Argo CD's credential for the repositories it reads before the vault can
## serve one (gentian-os, deployments): what A-06 registers and for which auth
## mode, what its check() asks, that C-05 removes the bridge only once the
## claim's Secret carries a login, and that no token is printed or passed as
## an argument. kubectl is a stand-in; no cluster.
test-argocd-repo-credentials:
	@bash scripts/tests/test-argocd-repo-credentials.sh

## --dry-run and --validate change nothing. Runs install.sh in both modes in a
## sandbox: stand-ins for git, gpg, kubectl, helm, curl and bao that fail the
## test on anything that would change something, and a HOME -- deployments
## checkout included -- that must be byte-identical afterwards. One of the two
## tests that execute install.sh. No cluster, no network; about a minute.
test-dry-run-changes-nothing:
	@bash scripts/tests/test-dry-run-changes-nothing.sh

## One run, one cluster: a run whose settings, deployments checkout and
## kubectl cluster describe different clusters stops before it reads, caches,
## writes or applies anything. Reproduces the three ways a second cluster's
## settings reached the first, with install.sh against stand-ins in a sandbox
## HOME; the other test that executes it. No cluster, no network.
test-one-cluster:
	@bash scripts/tests/test-one-cluster.sh

## test-install-settings: where a setting comes from when more than one place
## could say -- the environment before install.env before the claim, the issuer
## mode read back from the claim, one default each for the gentian-os and
## gentian-ui refs, and no default for the deployments repository.
test-install-settings:
	@bash scripts/tests/test-install-settings.sh

## The break-glass key is found by the id clusters/<id>/kernel/signing/keys.env
## records, whether or not the kernel domain has been read; no second key is
## generated beside it; a stray key under the placeholder address is never
## the answer; and a head signed by one is covered by a commit signed with the
## recorded key. When keys.env records a key this keyring does not hold the
## installer refuses, and --rotate-break-glass-key replaces it only after a
## person confirmed at a terminal. A real gpg with a keyring in a temporary
## directory; skips when gpg is absent.
test-signing-key-lookup:
	@bash scripts/tests/test-signing-key-lookup.sh

## secretMode: the installer makes a credential once and keeps it, in both
## modes. seed-openbao.sh runs for real against a stand-in for the vault's KV
## API: derived gives values written down in the test, on every run; random
## gives others and the same ones on the second run, the model gateway's path
## included, which that script rewrites every time. The client secrets the
## installer makes are read back from the vault or from the Secret their
## reader mounts before a new one is drawn. No cluster.
test-secret-mode:
	@bash scripts/tests/test-secret-mode.sh

## A cluster that names mail.egressHost is refused before anything is applied
## unless one node carries the sending address and it resolves back to the name.
test-mail-egress:
	@bash scripts/tests/test-mail-egress.sh

## Pre-flight reports whether Secrets are encrypted at rest: from the API
## server's flags where it sees them, else from the claim's attestation; a
## warning unless GENTIAN_REQUIRE_SECRET_ENCRYPTION=true. Stubs kubectl.
test-secrets-at-rest:
	@bash scripts/tests/test-secrets-at-rest.sh

## The log forwarder renders only where the claim names a destination, keeps
## credentials on the node (Vector's own test runner, with Docker) and its
## alert rules pass promtool (with Docker).
test-log-forwarding:
	@bash scripts/tests/test-log-forwarding.sh

## A Keycloak admin token that ran out while an activation link was being
## issued is said so and replaced, and a link that cannot be handed over
## leaves the commands that issue one.
test-activation-token:
	@bash scripts/tests/test-activation-token.sh

## Every mail mode of the claim gives the kernel realm a mail server, and the
## operator's Job script names the cluster's own mail by the same word.
test-realm-smtp-settings:
	@bash scripts/tests/test-realm-smtp-settings.sh

## A run from a newer checkout is not satisfied while the cluster names, or
## runs, the build before: that run is how a cluster takes a newer build.
test-build-pin:
	@bash scripts/tests/test-build-pin.sh

## B-01 is not satisfied while an existing bootstrap Application holds other
## values than the chart renders. Stubs kubectl; needs no cluster.
test-bootstrap-app-drift:
	@bash scripts/tests/test-bootstrap-app-drift.sh

## The root Application: Argo CD renders the bootstrap chart as the installer
## does, a run that disagrees with the claim is refused, and the installer
## keeps the two objects that are its own. Stubs kubectl; needs no cluster.
test-bootstrap-root:
	@bash scripts/tests/test-bootstrap-root.sh

## The default profile step 0 places (the Operations Console) is written only
## when it hashes to the digest the catalog's index lists, or to a pin given
## in GENTIAN_DEFAULT_PROFILES; a mismatch stops, an unreachable catalog
## warns, an existing definition is kept. curl is a stand-in catalog; no
## network. That the files are the director's, byte for byte, is a Go test
## (internal/director/gitops/installer_profiles_test.go).
test-default-profile-digest:
	@bash scripts/tests/test-default-profile-digest.sh

## Step 0 adds the catalogs the store lists in GET /v1/meta that the Cluster
## claim has no source of that name for, marked addedBy: store, and changes or
## removes none; an unreachable store is a warning. curl is a stand-in store;
## no network.
test-store-catalogues:
	@bash scripts/tests/test-store-catalogues.sh

## The OpenBao CLI archive's name for every host the installer supports, and
## that an archive which does not match the release's checksum list installs
## nothing. curl and uname are stand-ins; no network.
test-openbao-cli-download:
	@bash scripts/tests/test-openbao-cli-download.sh

## Which storage B-01 renders for the vault: the claim's for a new cluster,
## and the running vault's until its volume says the data was moved. A
## kubectl that answers from the environment; no cluster.
test-openbao-storage-switch:
	@bash scripts/tests/test-openbao-storage-switch.sh

## The vault's snapshot job, its move from file to Raft storage and the
## restore of a snapshot, against OpenBao servers on this host. Skips
## without bao, age, openssl, curl, jq and python3 with PyYAML.
test-openbao-snapshot:
	@bash scripts/tests/test-openbao-snapshot.sh

## The same, and that each address answers for the version versions.yaml pins.
## Queries the release, so it needs network and is not part of the offline
## lint set. Run it when the pin moves.
verify-openbao-cli-release:
	@GENTIAN_TEST_ONLINE=1 bash scripts/tests/test-openbao-cli-download.sh

## Report which declared credentials are satisfied. --source picks where to look:
## vault (installer preflight), cluster (day-2), git (CI on a deployments branch).
check-credentials:
	@bash scripts/check-credentials.sh --source=$${SOURCE:-cluster}

## Assert every pinned image digest is a manifest list, not a single
## architecture. Queries the registry, so it needs network and is not part of
## the offline lint set.
lint-image-digests:
	@bash scripts/lint/lint-image-digests.sh

## Render every chart in the repository and validate the objects with
## kubeconform -strict against the oldest Kubernetes the installer accepts.
## Needs helm, kubeconform (make install-kubeconform) and the network.
lint-chart-schemas:
	@KUBECONFORM="$(KUBECONFORM)" bash scripts/lint/lint-chart-schemas.sh

## Assert no image under kernel/, charts/ or crossplane/ is tagged latest, and
## that the images which must be exact (the model gateway) are named by tag
## and digest, in the files and in what the gateway's chart renders. Reads only
## the repository; lint-image-digests is the half that asks the registry.
lint-image-pins:
	@bash scripts/lint/lint-image-pins.sh

## Assert the identity appset names the Keycloak event listener image by the
## hash of its sources (scripts/tools/listener-tag.sh).
lint-listener-tag:
	@bash scripts/lint/lint-listener-tag.sh

## The Postfix chart names the mail policy image by the hash of its sources
## (scripts/tools/mail-policy-tag.sh).
lint-mail-policy-tag:
	@bash scripts/lint/lint-mail-policy-tag.sh

## Assert every component version is pinned in versions.yaml: the bootstrap
## chart reads each upstream chart's repository and version from it, and no CI
## workflow, Makefile line or installer script assigns a literal *_VERSION.
lint-version-pins:
	@python3 scripts/lint/lint-version-pins.py

## Assert every step's check() agrees with its provides: header.
lint-step-contracts:
	@bash scripts/lint/lint-step-contracts.sh

## Syntax-check the shell this repo embeds in Kubernetes Jobs. `bash -n` on a
## library proves the library parses, not the script it writes into a Job, and
## that script only fails in a cluster, half way through its own changes.
lint-job-scripts:
	@bash scripts/lint/lint-job-scripts.sh

## Refuse a reconcile that returns a Result together with an error.
## controller-runtime ignores the Result when the error is set, so a
## RequeueAfter beside an error is a delay that never happens.
lint-result-with-error:
	@go run ./scripts/lint/result-with-error internal cmd

## Assert every function call in every shell file resolves. Catches deleting a
## function whose last caller was not checked — the most repeated mistake here.
lint-resolvable:
	@bash scripts/lint/lint-resolvable.sh

## Assert every reader of an OpenBao path names a field the catalog declares
## and the installer writes. A value under the right path with the wrong key
## reads as absent and presents as an ESO fault; it has cost two clusters.
lint-credential-fields:
	@python3 scripts/lint/lint-credential-fields.py

## Assert every generated requirement names a validator its own CRD admits.
## The catalog and the CRD are generated from different sources, so each can
## be internally correct while disagreeing with the other — which aborted a
## real install at C-06.
lint-credential-validators:
	@python3 scripts/lint/lint-credential-validators.py

## Assert the generator and the installer agree on which provider tables exist,
## and that every generated requirement is one a cluster can actually be
## prompted for. Neither side can check this alone.
lint-credential-catalogue:
	@python3 scripts/lint/lint-credential-catalogue.py

## Fail if anything writes a password where Dovecot expects a hash.
lint-password-schemes:
	@bash scripts/lint/lint-password-schemes.sh

## Report shell defaults for settings the Cluster XRD already answers. Not
## fatal; the number must only go down.
lint-claim-defaults:
	@bash scripts/lint/lint-claim-defaults.sh

## Count the places this repo names one specific deployment — a cluster id, the
## platform domain, a tenant. Reported, not fatal; the number must only go down.
lint-live-identifiers:
	@bash scripts/lint/lint-live-identifiers.sh

## Assert every gentian-cluster-config key a Composition reads is one the
## producer writes. sprig's dig defaults a missing key to "", so a rename or
## typo renders empty rather than failing — and the render fixtures do not
## catch it either, because they supply a partial ConfigMap.
lint-cluster-config-keys:
	@python3 scripts/lint/lint-cluster-config-keys.py

## Assert the operator may read every GroupVersionKind it constructs.
##
## envtest does not enforce RBAC, so the controller suite passes with a
## ServiceAccount a real cluster would refuse. That is not hypothetical: the mail
## reconcile began waiting on a Crossplane-composed Keycloak Client, every test
## passed, and the deploy could not read it — every tenant reconcile failed until
## the marker was added. Replacing a Job with a wait on the object Crossplane
## owns turns a write into a read, and each such step arms the same trap.
lint-rbac-coverage:
	@python3 scripts/lint/lint-rbac-coverage.py

## kubebuilder markers are machine input, copied into the CRD and — for a CEL
## rule — compiled by the API server. A typographic quote is not a token CEL
## knows, so the API server refuses the whole CRD and every test installing it
## panics before its first assertion. Two commits shipped that, a day apart.
## Assert every manifest the installer and gtnctl SCAFFOLD validates against the
## CRDs this repo ships.
##
## A scaffold arrives already written, with comments explaining itself, so its
## fields read as decided rather than guessed. gtnctl wrote spec.mail.quotaPerUser
## and spec.mail.rateLimit into every tenant-defaults component; TenantMail has
## neither, CRDs reject an unknown field outright, and so every first tenant
## deploy on a fresh cluster died at admission and rolled back. It fails on
## someone else's cluster, never where it was written -- which is what makes it
## a lint rather than a review.
## Assert a scaffolded tenant lands exactly on the `base` plan.
##
## resourceplans.yaml calls the two sets of quotas "deliberately identical" and
## nothing checked. Identical-by-comment holds until someone edits one of them,
## and the result is not a failure: the tenant runs, reporting a custom ceiling
## that matches no plan and bills against no SKU. Wrong quietly, about money.
lint-plan-defaults:
	@python3 scripts/lint/lint-plan-defaults.py

## Refuse a ComponentProfile still written in the old vocabulary. The API
## server prunes a renamed field rather than refusing it, so the component
## installs Ready and without what it asked for.
lint-legacy-profile-fields:
	@python3 scripts/lint/lint-legacy-profile-fields.py

## Refuse a step whose `requires:` names something that runs after it. The
## driver reads the line as documentation, so nothing failed -- the contract
## was simply false, and a reorder would have trusted it.
lint-step-order:
	@python3 scripts/lint/lint-step-order.py

lint-scaffold-schemas:
	@python3 scripts/lint/lint-scaffold-schemas.py

lint-marker-ascii:
	@python3 scripts/lint/lint-marker-ascii.py

## Assert every composed resource name is one Kubernetes will accept.
##
## Composed resources are named from the thing they represent, and Keycloak
## names things Kubernetes will not take: gentian_useruuid has an underscore,
## VERIFY_PROFILE lowercases to verify_profile, some catalogs name a mapper
## "full name". Each produces an invalid-RFC-1123 error and leaves the composite
## Synced=False. `crossplane render` does not catch it — no API server sees the
## object — so the fixtures go green with a name the cluster refuses.
lint-composed-resource-names:
	@python3 scripts/lint/lint-composed-resource-names.py

## kubectl resolves a resource name without its group to whichever group it
## finds first, and other groups serve some of ours (tenants: KubeVirt CSI on
## KKP; clusters: CloudNativePG). A kubectl command names ours in full.
lint-qualified-resource-names:
	@python3 scripts/lint/lint-qualified-resource-names.py

test-qualified-resource-names:
	@bash scripts/tests/test-qualified-resource-names.sh

## A run asks for the bootstrap credentials only when a selected step reads
## one; a step that reads none says `# credentials: none`, and this keeps the
## line true by following the step's calls.
lint-step-credentials:
	@python3 scripts/lint/lint-step-credentials.py

test-step-credentials:
	@bash scripts/tests/test-step-credentials.sh

## A function-sequencer rule holds back everything after a name until a resource
## matching it exists. A name nothing renders therefore blocks the rest forever,
## and the sequencer reports that as an ordinary delay on a composite that stays
## Synced=True — which is how `networkpolicy` outlived its resource by seven
## weeks and kept every tenant's OpenBao policy from ever being created.
lint-sequencer-targets:
	@python3 scripts/lint/lint-sequencer-targets.py

## A credential has two halves: something writes it to OpenBao, and ESO reads it
## back into a Secret. When only the write is permitted the value stores fine and
## never materializes — a 403 on the read, and a satisfaction probe that reports
## the credential missing while it sits in the path. Three paths have shipped that
## way. Every path this repo builds must be ESO-readable or declared operator-only.
lint-eso-readable-paths:
	@python3 scripts/lint/lint-eso-readable-paths.py

## Fail when a render fixture composes a kind provider-kubernetes-kinds.yaml does not cover
lint-provider-rbac:
	@python3 scripts/lint/lint-provider-rbac.py

## Fail when a provider resource type in use -- in a Composition, a render
## fixture, a kernel chart, Go or a script, here or in the gentian-apps checkout
## beside this one -- is not in crossplane/providers/activation.yaml, or when
## that list names a type the pinned provider packages do not ship. Crossplane
## installs only the listed types, so an unlisted one never appears on a cluster.
lint-provider-activation:
	@python3 scripts/lint/lint-provider-activation.py

## Every composed managed resource names only the forProvider fields its
## pinned provider declares (crossplane/providers/types/*.yaml): an undeclared
## field stops the whole composite at apply time, which render does not see.
lint-composed-provider-fields:
	@python3 scripts/lint/lint-composed-provider-fields.py

## A-04 passes an empty default activation list and B-05 applies ours before
## the providers; the lint above fails on what it should. kubectl and helm are
## stand-ins; no cluster.
test-provider-activation:
	@bash scripts/tests/test-provider-activation.sh

## provider-vault signs in at the vault as its own ServiceAccount and holds no
## token: the installer, the provider's runtime config, its ProviderConfig and
## the composition name the same account and role. kubectl and the vault are
## stand-ins; no cluster.
test-vault-provider-signin:
	@bash scripts/tests/test-vault-provider-signin.sh

## Re-read every provider package's resource types at the versions
## crossplane/providers/providers.yaml pins, into crossplane/providers/types/.
## Needs the crossplane CLI and the network; run it when a provider pin moves.
refresh-provider-types:
	python3 scripts/gen/gen-provider-types.py

## Shell placeholders in Helm templates, which nothing expands
lint-template-placeholders:
	@python3 scripts/lint/lint-template-placeholders.py

## Fail on macOS/BSD portability violations in the shell the installer runs.
lint-portability:
	@bash scripts/lint/lint-portability.sh

## Assert every shell function is reached by something that runs. The other
## half of lint-resolvable: that one catches a call with no definition, this
## one a definition with no call.
lint-unreachable:
	@python3 scripts/lint/lint-unreachable.py

## Assert every bootstrap Application name resolves to a chart template.
## Reads only the repository — no cluster.
lint-bootstrap-apps:
	@bash scripts/lint/lint-bootstrap-apps.sh

## Assert every scripts/steps/*.sh declares its contract and defines apply(),
## and that none of them names a kernel namespace by hand. Reads only the step
## files — no cluster, no kubeconfig.
validate-steps: lint-namespace-layout lint-retired-namespaces lint-step-contracts
	@SCRIPT_DIR="$(CURDIR)" bash -c 'source scripts/lib/load.sh; source scripts/lib/driver.sh; validate_steps'

lint-namespace-layout:
	@bash scripts/lint/lint-namespace-layout.sh

## Assert no tracked file names a namespace the layout no longer has -- as a
## variable's default, a template's fallback or a literal in a manifest. The
## lint above reads the steps and the bootstrap chart; this reads everything,
## and what it leaves alone is listed in it with the reason.
lint-retired-namespaces:
	@python3 scripts/lint/lint-retired-namespaces.py

## Build the operator container image
docker-build:
	docker build -t $(IMG) .

clean:
	rm -rf config/crd/*.yaml api/v1alpha1/zz_generated.deepcopy.go

# ---------------------------------------------------------------------------
# Crossplane unit tests (no cluster required)
# ---------------------------------------------------------------------------

## Fail a render test whose composition.yaml is not a link to a Composition in
## crossplane/compositions/ — missing, dangling or a copy.
check-render-fixtures:
	@bash scripts/lint/check-render-fixtures.sh

## Run crossplane render golden-file tests for all test cases in crossplane/tests/unit/render/
## Skip directories without an expected.yaml (run 'make test-unit-render-update' to generate them)
## A directory with an expected-error.txt holds a claim the Composition must
## refuse: the render has to fail, and with the one line that file holds.
test-unit-render: check-render-fixtures
	@echo "=== crossplane render golden tests ==="
	@failed=0; \
	for dir in crossplane/tests/unit/render/*/; do \
		name=$$(basename "$$dir"); \
		if [ ! -f "$$dir/xr.yaml" ] || [ ! -f "$$dir/composition.yaml" ] || [ ! -f "$$dir/functions.yaml" ]; then \
			echo "SKIP: $$name (missing xr/composition/functions.yaml)"; \
			continue; \
		fi; \
		if [ ! -f "$$dir/expected.yaml" ] && [ ! -f "$$dir/expected-error.txt" ]; then \
			echo "SKIP: $$name (no expected.yaml — run 'make test-unit-render-update' to generate)"; \
			continue; \
		fi; \
		req_args=""; \
		if [ -d "$$dir/required-resources" ]; then \
			req_args="-e $$dir/required-resources"; \
		fi; \
		obs_args=""; \
		if [ -d "$$dir/observed-resources" ]; then \
			obs_args="-o $$dir/observed-resources"; \
		elif [ -f "$$dir/observed-resources.yaml" ]; then \
			obs_args="-o $$dir/observed-resources.yaml"; \
		fi; \
		actual=$$(crossplane render "$$dir/xr.yaml" "$$dir/composition.yaml" "$$dir/functions.yaml" $$req_args $$obs_args 2>&1); \
		rc=$$?; \
		if [ -f "$$dir/expected-error.txt" ]; then \
			want=$$(cat "$$dir/expected-error.txt"); \
			if [ $$rc -eq 0 ]; then \
				echo "FAIL: $$name (rendered, and must be refused)"; \
				failed=1; \
			elif ! printf '%s' "$$actual" | grep -qF -- "$$want"; then \
				echo "FAIL: $$name (refused, but not with the sentence in expected-error.txt)"; \
				echo "$$actual"; \
				failed=1; \
			else \
				echo "PASS: $$name (refused)"; \
			fi; \
		elif [ $$rc -ne 0 ]; then \
			echo "FAIL: $$name (crossplane render exited $$rc)"; \
			echo "$$actual"; \
			failed=1; \
		else \
			diff_out=$$(diff -u "$$dir/expected.yaml" <(echo "$$actual")); \
			if [ -n "$$diff_out" ]; then \
				echo "FAIL: $$name (output differs from expected.yaml)"; \
				echo "$$diff_out"; \
				failed=1; \
			else \
				echo "PASS: $$name"; \
			fi; \
		fi; \
	done; \
	exit $$failed

## Regenerate all expected.yaml golden files under crossplane/tests/unit/render/
test-unit-render-update:
	@echo "=== regenerating render golden files ==="
	@for dir in crossplane/tests/unit/render/*/; do \
		name=$$(basename "$$dir"); \
		if [ ! -f "$$dir/xr.yaml" ] || [ ! -f "$$dir/composition.yaml" ] || [ ! -f "$$dir/functions.yaml" ]; then \
			echo "SKIP: $$name (missing xr/composition/functions.yaml)"; \
			continue; \
		fi; \
		if [ -f "$$dir/expected-error.txt" ]; then \
			echo "KEPT: $$name (a refusal; expected-error.txt is written by hand)"; \
			continue; \
		fi; \
		req_args=""; \
		if [ -d "$$dir/required-resources" ]; then \
			req_args="-e $$dir/required-resources"; \
		fi; \
		obs_args=""; \
		if [ -d "$$dir/observed-resources" ]; then \
			obs_args="-o $$dir/observed-resources"; \
		elif [ -f "$$dir/observed-resources.yaml" ]; then \
			obs_args="-o $$dir/observed-resources.yaml"; \
		fi; \
		crossplane render "$$dir/xr.yaml" "$$dir/composition.yaml" "$$dir/functions.yaml" $$req_args $$obs_args \
			> "$$dir/expected.yaml" && echo "UPDATED: $$name" || echo "FAIL: $$name"; \
	done

## Run XRD schema validation tests using crossplane beta validate
test-unit-schema:
	@echo "=== XRD schema tests ==="
	@echo "--- valid fixtures (must pass)"
	@for f in crossplane/tests/unit/schema/valid/*.yaml; do \
		[ -f "$$f" ] || continue; \
		crossplane beta validate crossplane/xrds/ "$$f" \
			--crossplane-image="$(CROSSPLANE_IMAGE)" 2>&1 \
			&& echo "PASS: $$f" || { echo "FAIL: $$f"; exit 1; }; \
	done
	@echo "--- invalid fixtures (must fail validation)"
	@for f in crossplane/tests/unit/schema/invalid/*.yaml; do \
		[ -f "$$f" ] || continue; \
		if crossplane beta validate crossplane/xrds/ "$$f" \
			--crossplane-image="$(CROSSPLANE_IMAGE)" 2>&1; then \
			echo "FAIL (expected rejection): $$f"; exit 1; \
		else \
			echo "PASS (correctly rejected): $$f"; \
		fi; \
	done

## Run all crossplane unit tests (render + schema)
test-unit: test-unit-render test-unit-schema
	@echo "=== all crossplane unit tests passed ==="

## Assert what the authorization rules actually permit, not just what they say.
## Two layers that fail in different ways:
##   OpenBao path policies — who may read which secret path. The tenant-admin
##   deny on gentian-os/kernel/* is the one rule where a mistake is a breach.
##   Skips cleanly when `bao` is absent.
##   The OpenFGA model — who may launch an app or read a document.
## test-unit-render covers the same policies as TEXT; these run them.
test-policy: test-policy-openbao test-policy-authz
	@echo "=== authorization policy tests passed ==="

test-policy-openbao:
	@bash scripts/tools/verify-openbao-policies.sh

test-policy-authz:
	@bash scripts/tools/verify-authz-model.sh
	@bash scripts/tools/verify-authz-vocabulary.sh

## verify-authz-vocabulary: documents, director and model name the same relations.
verify-authz-vocabulary:
	@bash scripts/tools/verify-authz-vocabulary.sh

## test-director-contract: the director's tests with a real OpenFGA deciding.
##
## `go test ./internal/director/...` answers authorization from a table; this
## runs the same tests against OpenFGA loaded with model v1, which is what shows
## the table and the model agree. Needs docker.
test-director-contract:
	@bash scripts/tools/test-director-contract.sh

## run-director-dev: the real director API on 127.0.0.1:8090 with local stand-ins
## for Keycloak, OpenFGA, git and the store — for UI work without a cluster.
run-director-dev:
	@bash scripts/dev/director-dev.sh

## verify-claim-applied: the live cluster carries what its Cluster claim says.
##
## Not part of `test`, because it needs a cluster rather than a checkout. The
## settings that reach ApplicationSets do so as Helm parameters the installer
## writes once and never re-applies, so git and the claim can agree while the
## cluster runs on something else — which is how mail.serviceMode came to say
## kernel in the claim and external on the cluster, leaving Dovecot running
## with no owner. Read-only: it reports, it does not reconcile.
verify-claim-applied:
	@bash scripts/tools/verify-claim-applied.sh

## verify-argocd-config: Argo CD is configured the way the installer configures one.
##
## Argo CD's own ConfigMaps are written by scripts/lib/argocd.sh and reconciled by
## nothing — deliberately, because they are bootstrap settings that must be right
## before the thing that would reconcile them is trustworthy. The cost is that a
## key patched onto a cluster and never added to the script is lost on the next
## one, and a key added to the script is absent here, with neither side unhappy.
## Read-only: it reports, it does not patch.
verify-argocd-config:
	@python3 scripts/tools/verify-argocd-config.py

## verify-image-updates: the cluster runs the images CI publishes.
##
## Also not part of `test`, and for the same reason as above: the annotations
## argocd-image-updater reads are written onto an Application the installer
## applies once. lint-template-placeholders.py guards the template those
## annotations come from; this checks what the cluster ended up with, because
## the two can disagree for as long as nobody looks.
##
## The updater reports success when it does nothing — an image it cannot
## resolve is skipped, not failed, so the cluster reads Healthy with pods
## Running while every merged fix stays unpublished. Read-only.
verify-image-updates:
	@bash scripts/tools/verify-image-updates.sh

## Install crossplane CLI (if not present) and kubeconform (if not present)
install-tools: install-kubeconform
	@which crossplane >/dev/null 2>&1 || { \
		echo "Installing crossplane CLI..."; \
		tmpdir=$$(mktemp -d); \
		( cd "$$tmpdir" && XP_VERSION=$(CROSSPLANE_CLI_VERSION) bash "$(shell pwd)/scripts/bootstrap/install-crossplane-cli.sh" \
		  && sudo mv crossplane /usr/local/bin/crossplane ); \
		rmdir "$$tmpdir"; \
	}
	@echo "crossplane: $$(crossplane version 2>&1 | head -1)"

## Install kubeconform $(KUBECONFORM_VERSION) into /usr/local/bin (if not present).
## CI installs it with this target too.
install-kubeconform:
	@which $(KUBECONFORM) >/dev/null 2>&1 || { \
		echo "Installing kubeconform $(KUBECONFORM_VERSION)..."; \
		OS=$$(uname -s | tr '[:upper:]' '[:lower:]'); \
		ARCH=$$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/'); \
		curl -fsSL "https://github.com/yannh/kubeconform/releases/download/$(KUBECONFORM_VERSION)/kubeconform-$${OS}-$${ARCH}.tar.gz" \
			| sudo tar -xz -C /usr/local/bin kubeconform; \
	}
	@echo "kubeconform: $$($(KUBECONFORM) -v)"

# ---------------------------------------------------------------------------
# E2E tests (live dev cluster required)
# ---------------------------------------------------------------------------

## Re-run the kernel mail (Dovecot) smoke check without a full install
verify-kernel-services:
	@crossplane/tests/e2e/scripts/e2e-verify-kernel-services.sh
