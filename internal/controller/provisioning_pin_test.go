/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"

	"github.com/gentian-org/gentian-os/internal/backup"
)

func jobDigest(t *testing.T, job *batchv1.Job) string {
	t.Helper()
	raw, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// The Jobs provisioning hands to the cluster, pinned whole.
//
// The admin environment blocks, the images and the object-storage script
// these Jobs carry were written out here and again in the inventory
// (internal/backup), which the delete and restore Jobs are built from. They
// are the inventory's now. A provisioning Job's pod template is immutable and
// its script is hashed to decide whether a finished Job is run again, so
// "the same thing, built from one place" has to mean byte for byte: each
// digest below was taken from the Jobs as they were built before the two
// were made one, and a change to any of them is a change to what every
// tenant is provisioned with -- which has to be meant, and is then made by
// replacing the digest.
func TestProvisioningJobsAreWhatTheyWere(t *testing.T) {
	t.Setenv("POSTGRES_PROVISIONER_IMAGE", "")
	t.Setenv("MARIADB_PROVISIONER_IMAGE", "")
	t.Setenv("CACHE_PROVISIONER_IMAGE", "")
	t.Setenv("SEAWEEDFS_IMAGE", "")
	tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}
	for name, c := range map[string]struct {
		job  *batchv1.Job
		want string
	}{
		// The postgres role, the MariaDB user and the cache user moved
		// once, deliberately, when the app's password left the spec:
		// ROLE_PW, DB_PASS and CACHE_USER_PASSWORD are read from the
		// Secret of the Job's name, which the Job owns
		// (ensureProvisioningJobSecrets), and are written into no Job.
		// Nothing else in these Jobs changed.
		"postgres role": {
			makeRoleJob(tenant, "tenant-demo", "demo_wiki", "wiki", true, gentianov1alpha1.SchemaPreferenceAppSchema, true, 25, nil),
			// Moved deliberately: psql refuses an unencrypted connection
			// (PGSSLMODE); and again when the role was given a connection
			// limit, so that one app cannot take the shared server; and
			// again when the Job began to reconcile the app's schema roles.
			"602bda4e61fd10475a148fd499d1b09cdaa61853d88387ee661a1bf4ff0c3aae",
		},
		// Moved deliberately when the user was given a connection limit.
		"mariadb setup": {makeMariaDBSetupJob(tenant, "shop", true, true, 25), "109966ca13a4f9d3450e4e62f25254d84ec97b3979258175a00375f938fa22d4"},
		// Both bucket digests moved once when the Jobs' image became the
		// S3 server's own, and again, deliberately, when the server became
		// SeaweedFS: the bucket and the app's identity are made with weed
		// shell in the server's image (kernel.DefaultSeaweedFSImage), the
		// master's address is the one Secret value the pod reads, and the
		// pod carries the label the store's NetworkPolicy admits it by.
		// The keyed one moved once more, deliberately, when the app's key
		// pair left the spec: APP_ACCESS_KEY and APP_SECRET_KEY are read
		// from the Secret of the Job's name, which the Job owns
		// (ensureProvisioningJobSecrets), and are written into no Job.
		// Both moved again, deliberately, when the store's administration
		// became mutual TLS: the pod mounts the client certificate
		// (backup.ObjectStoreClientTLSSecret), weed shell reads its
		// [grpc.client] settings from WEED_GRPC_*, and the filer's signing
		// key, which s3.configure needs a token of, is read from the
		// store's signing Secret.
		"bucket":         {makeS3BucketJob(tenant, "wiki", true, backup.ObjectStorageOptions{}), "b8b6bda18925bf9da9324ce60f1e574280306f454068d0a337d44573311c28b2"},
		"bucket, no key": {makeS3BucketJob(tenant, "wiki", false, backup.ObjectStorageOptions{}), "56ebf6847888baa1559a5429f977c4c1bb81c6fbd8267282480dcd42419cda2a"},
		// Moved deliberately when the user was held to its prefix and saved,
		// and again when the Job came to address the cache by engine-neutral
		// names (cache-admin, CACHE_*, redis-cli), and again when the user
		// came to store the script it runs (SCRIPT LOAD) and lost FUNCTION.
		"cache user": {makeCacheACLJob(tenant, "wiki", true), "62d776a6c6338a6975da5bf419c41656519d14267731772070a2aaa970137fa1"},
	} {
		if got := jobDigest(t, c.job); got != c.want {
			t.Errorf("%s: the Job provisioning creates has changed (digest %s, pinned %s)", name, got, c.want)
		}
	}
}
