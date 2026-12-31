/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
produces this file on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package metrics

import (
	"context"
	"fmt"
	"sync"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// InstallationConfigMapPrefix names the operator's identity ConfigMap in
	// the extension namespace: prefix + "-" + release namespace.
	//
	// Why the extension namespace, and why the release namespace is in the
	// NAME: the manager ClusterRole grants ConfigMap create/update/patch only
	// in the extension namespace (cattle-ui-plugin-system), which every
	// release on the cluster shares — a fixed name there would collide across
	// two independent installations. Bracketing the release namespace into
	// the name keeps each installation's identity in its own key: distinct
	// releases read and write distinct maps regardless of install order, and
	// readers aggregate only what they themselves resolved.
	InstallationConfigMapPrefix = "aif-installation"
	// FactoryIDConfigMapKey is the key holding the installation's UUID.
	FactoryIDConfigMapKey = "factoryId"
	// SettingsObjectName is the Settings object the chart renders into the
	// release namespace (settings.yaml) with helm.sh/resource-policy: keep.
	// Its metadata.uid seeds the persisted identity on first assignment.
	SettingsObjectName = "settings"
)

// FactoryIDConfig configures FactoryIDResolver.
type FactoryIDConfig struct {
	// Namespace is the release namespace the Settings seed object lives in
	// (OPERATOR_NAMESPACE: the pod's own namespace). Identity is per
	// installation and the Settings seed is release-scoped, so this stays
	// per-install even with several releases on one cluster.
	Namespace string
	// ExtensionNamespace is the shared namespace holding the identity
	// ConfigMap (EXTENSION_NAMESPACE). ConfigMap write access is granted
	// here and only here by the manager Role.
	ExtensionNamespace string
	// ExplicitID is the chart-configured installation UUID
	// (--factory-id / metrics.factoryID), settable at installation: it
	// forces the identity for restore-reuse of a previously observed
	// factory_id, or distinguishes parallel lab installs. Empty means
	// "assign once and persist".
	ExplicitID string
}

func installationConfigMapName(releaseNamespace string) string {
	return fmt.Sprintf("%s-%s", InstallationConfigMapPrefix, releaseNamespace)
}

// FactoryIDResolver reports the installation's stable factory_id.
//
// Resolution order:
//  1. --factory-id / metrics.factoryID, when configured: ADOPTED once and
//     persisted. It may never REPLACE a different persisted identity — a
//     values bump on a normal upgrade would otherwise silently rekey every
//     existing time series. A deliberate re-identification is an explicit op:
//     delete the identity ConfigMap first (the refusal names it).
//  2. The persisted value in the identity ConfigMap (validated to be a UUID;
//     corrupted values are refused loudly, never auto-repaired or rekeyed).
//     Survives upgrades, restarts, plain `helm uninstall` (the map is not
//     helm-owned) and reinstall of the same release.
//  3. The seed: metadata.uid of Settings/settings in the release namespace
//     (validated). The chart ships that object with
//     helm.sh/resource-policy: keep, and its UID is stable per install. If
//     it is missing (older chart install, plain-Go deployment) or malformed,
//     resolution falls through to (4) — the seed is determinism sugar, not
//     an invariant.
//  4. A freshly generated UUIDv4, assigned create-or-adopt: the CREATE is the
//     write, and losing the CREATE means ADOPTING the winning value — never
//     overwriting it. Two replicas starting with no settings and no map may
//     both mint candidates, but exactly one CREATE wins; the loser reads the
//     winner back and both replicas converge on one identity. Random
//     candidates never overwrite in either direction.
//
// Persistence precedes publication in every path, so a restart reads a
// durable id rather than minting a second one.
//
// Identity reads and writes go through the UNCACHEd client: the resolver may
// run from a scrape on a replica whose informers have not synced yet, and an
// informer's empty store must not be confused with "nothing persisted" (it
// would mint a new identity over a durable one). First resolution costs the
// process a couple of direct GETs; the memo then serves for its lifetime.
type FactoryIDResolver struct {
	Config FactoryIDConfig

	// uncached serves every identity read and write; bypasses the manager
	// cache deliberately (rationale above).
	uncached client.Client

	mu sync.Mutex
	// factoryID is the memoized identity; empty until resolved once.
	factoryID string
	// resolved distinguishes "not yet resolved" from a held (possibly
	// unknown) identity.
	resolved bool
}

// NewFactoryIDResolver builds an identity resolver. uncached must be a client
// that reads straight from the API server (the manager's APIReader-backed
// client, or client.New(config)), never the shared informer-backed one.
func NewFactoryIDResolver(uncached client.Client, config FactoryIDConfig) *FactoryIDResolver {
	return &FactoryIDResolver{Config: config, uncached: uncached}
}

// FactoryID returns the installation identity, resolving on first use.
// Resolution errors are transient-state errors; the collector labels with
// "unknown" and the next resolution retries.
func (r *FactoryIDResolver) FactoryID(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resolved {
		return r.factoryID, nil
	}

	fid, err := r.resolve(ctx)
	if err != nil {
		return "", err
	}
	r.factoryID = fid
	r.resolved = true
	return fid, nil
}

func (r *FactoryIDResolver) resolve(ctx context.Context) (string, error) {
	// 1. Explicitly configured identity: validated, then claimed. A malformed
	// UUID is refused rather than percolated into labels; a valid one is
	// adopted (and persisted) unless a DIFFERENT identity already persisted —
	// refusing replaces-nothing beats silently rekeying history on a normal
	// upgrade (t3 policy review).
	if explicit := r.Config.ExplicitID; explicit != "" {
		if _, err := uuid.Parse(explicit); err != nil {
			return "", fmt.Errorf("--factory-id %q is not a valid UUID: %w", explicit, err)
		}
		return r.claim(ctx, explicit, true)
	}

	// 2. Persisted identity governs everything else: this is what makes the
	//    id survive upgrades, restarts and reinstall. A stored value that is
	//    not a UUID is refused loudly rather than trusting it into labels or
	//    silently repairing it.
	if fid, err := r.loadPersisted(ctx); err != nil {
		return "", fmt.Errorf("reading persisted factory_id: %w", err)
	} else if fid != "" {
		if _, err := uuid.Parse(fid); err != nil {
			return "", fmt.Errorf("stored factory_id %q is not a valid UUID; refusing to use or overwrite it", fid)
		}
		return fid, nil
	}

	// 3. Seed from the release namespace's Settings UID — the chart's own
	//    keep-annotation object, present on every Helm install since before
	//    this metric existed. Its UID differs per install and is claimed
	//    once; step 2 then outranks it, so it is never re-read while a
	//    persisted id exists. A missing Settings (older chart, plain-Go
	//    install, `kubectl delete settings`) or an unusable UID falls
	//    through to (4); the seed is determinism sugar, not an invariant.
	var settings aiplatformv1alpha1.Settings
	err := r.uncached.Get(ctx, types.NamespacedName{
		Namespace: r.Config.Namespace,
		Name:      SettingsObjectName,
	}, &settings)
	if err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("reading Settings identity seed: %w", err)
	}
	if err == nil && validFactoryID(string(settings.UID)) {
		// The seed LOOKS like a pre-assigned identity: claim it under the
		// same create-or-adopt discipline as a minted candidate, so a
		// concurrent replica that already persisted a seed can be adopted.
		return r.claim(ctx, string(settings.UID), false)
	}
	// The Settings object is there but carries no usable UID: fall through
	// to random assignment (determinism was only a nicety).

	// 4. Assign once, persist first (the CREATE is the persistence), then
	//    publish — never in the other order, or a restart between minting
	//    and persisting would mint a second identity.
	return r.claim(ctx, uuid.NewString(), false)
}

// claim stores want as the installation identity under create-or-adopt
// (compare-and-set) semantics:
//
//   - a persisted value equal to want confirms it (upgrade/restart idempotence);
//   - an empty store attempts the CREATE — the compare-and-set: losing the
//     create means another writer claimed first. What happens to the winner
//     then depends on who is asking:
//   - an AUTOMATIC candidate (a minted UUID or the Settings seed) ADOPTS
//     the winner: two replicas with nothing persisted may both mint, but
//     exactly one CREATE wins and both converge on one identity —
//     adoption, never overwrite;
//   - an EXPLICIT claim (--factory-id, a restore's identity) REFUSES a
//     different winner: returning the other replica's UUID with a nil
//     error would record a restore under an identity nobody configured,
//     and the next resolution with the real explicit value would refuse
//     again — better to refuse immediately with the named conflict.
//   - a persisted value different from want REFUSES with a name-able error
//     in both cases (see the explicit id's replace guard: changing
//     --factory-id on a normal upgrade is a loud, deliberate
//     re-identification, delete the ConfigMap first — not a silent rekey).
//
// The winner may materialize BEFORE our initial read is answered or AFTER it
// (between the read and our create); both orderings take the same path — the
// empty-read loser learns of the winner at the read-back past the lost
// create, the other loses the create against an already-present object.
func (r *FactoryIDResolver) claim(ctx context.Context, want string, explicit bool) (string, error) {
	persisted, err := r.loadPersisted(ctx)
	if err != nil {
		return "", fmt.Errorf("reading persisted factory_id: %w", err)
	}
	switch {
	case persisted == want:
		return want, nil
	case persisted == "":
		if err := r.createExact(ctx, want); err == nil {
			return want, nil
		} else if apierrors.IsAlreadyExists(err) {
			// Another writer claimed the identity between our empty read
			// and our create. Validate the winner like any persisted
			// identity, then adopt (automatic) or refuse (explicit).
			winner, err := r.loadPersisted(ctx)
			if err != nil {
				return "", fmt.Errorf("adopting concurrent factory_id claim: %w", err)
			}
			if _, err := uuid.Parse(winner); err != nil {
				return "", fmt.Errorf("adopted factory_id %q is not a valid UUID", winner)
			}
			if explicit && winner != want {
				return "", fmt.Errorf(
					"configured factory_id %q conflicts with the concurrently persisted identity %q; "+
						"delete ConfigMap %s/%s to deliberately re-identify the installation",
					want, winner, r.Config.ExtensionNamespace, installationConfigMapName(r.Config.Namespace),
				)
			}
			return winner, nil
		} else {
			return "", fmt.Errorf("persisting factory_id: %w", err)
		}
	default:
		if _, err := uuid.Parse(persisted); err != nil {
			return "", fmt.Errorf("stored factory_id %q is not a valid UUID; refusing to use or overwrite it", persisted)
		}
		return "", fmt.Errorf(
			"configured factory_id %q conflicts with the persisted identity %q; "+
				"delete ConfigMap %s/%s to deliberately re-identify the installation",
			want, persisted, r.Config.ExtensionNamespace, installationConfigMapName(r.Config.Namespace),
		)
	}
}

// loadPersisted reads the raw identity ConfigMap value. NotFound behaves like
// an empty value ("nothing persisted yet") so the fallback chain continues;
// other errors propagate.
func (r *FactoryIDResolver) loadPersisted(ctx context.Context) (string, error) {
	cm := &corev1.ConfigMap{}
	err := r.uncached.Get(ctx, types.NamespacedName{
		Namespace: r.Config.ExtensionNamespace,
		Name:      installationConfigMapName(r.Config.Namespace),
	}, cm)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return cm.Data[FactoryIDConfigMapKey], nil
}

// createExact attempts the datastore's compare-and-set: create a ConfigMap
// whose only data is the claimed identity. AlreadyExists is the "lost the
// race" answer claim() understands.
func (r *FactoryIDResolver) createExact(ctx context.Context, fid string) error {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: r.Config.ExtensionNamespace,
			Name:      installationConfigMapName(r.Config.Namespace),
		},
		Data: map[string]string{FactoryIDConfigMapKey: fid},
	}
	return r.uncached.Create(ctx, cm)
}
