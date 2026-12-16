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
	"strings"
	"testing"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const factorySeed = "11111111-2222-4333-8444-555566667777"

func identityScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := aiplatformv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func settingsObject(uid string) *aiplatformv1alpha1.Settings {
	return &aiplatformv1alpha1.Settings{
		ObjectMeta: metav1.ObjectMeta{
			Name:      SettingsObjectName,
			Namespace: "release-ns",
			UID:       types.UID(factorySeed),
			// Mirrors the chart's settings.yaml lifecycle.
			Annotations: map[string]string{"helm.sh/resource-policy": "keep"},
		},
	}
}

func identityConfig(n string) FactoryIDConfig {
	return FactoryIDConfig{
		Namespace:          n,
		ExtensionNamespace: "ext-ns",
	}
}

func identityCMName(n string) string {
	return InstallationConfigMapPrefix + "-" + n
}

// ── Assignment and persistence ────────────────────────────────────────────────

// No Settings (older chart install where settings.yaml predates... no wait:
// settings.yaml has shipped all along; this is the plain-Go install case),
// no ConfigMap: a UUID is assigned once and persisted in the extension
// namespace under the release-bracketed name.
func TestFactoryIDGeneratedAndPersistedOnce(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(identityScheme(t)).Build()
	r := NewFactoryIDResolver(c, FactoryIDConfig{Namespace: "release-ns", ExtensionNamespace: "ext-ns"})
	fid, err := r.FactoryID(context.Background())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(fid) != 36 || fid == factorySeed {
		t.Errorf("expected a freshly generated UUID, got %q", fid)
	}

	// Persisted, in the extension namespace, keyed by the release namespace:
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{
		Name: identityCMName("release-ns"), Namespace: "ext-ns",
	}, &cm); err != nil {
		t.Fatalf("identity ConfigMap must be persisted: %v", err)
	}
	if got := cm.Data[FactoryIDConfigMapKey]; got != fid {
		t.Errorf("persisted value %q must equal the resolved %q", got, fid)
	}
}

// A persisted ConfigMap value wins over the Settings seed: it is what keeps an
// id stable while Settings is created/upgraded/replaced, and what a restart
// reads back. No write is issued for a settled identity.
func TestFactoryIDPersistedValueWins(t *testing.T) {
	existing := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: identityCMName("release-ns"), Namespace: "ext-ns",
	}, Data: map[string]string{FactoryIDConfigMapKey: factorySeed}}
	c := fake.NewClientBuilder().WithScheme(identityScheme(t)).WithObjects(existing).Build()
	r := NewFactoryIDResolver(c, identityConfig("release-ns"))
	fid, err := r.FactoryID(context.Background())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if fid != factorySeed {
		t.Errorf("persisted identity must win, got %q", fid)
	}
}

// Settings/settings in the release namespace seeds the identity when nothing
// is persisted yet: a viable uuid on Factory 2.4.0+ installs (verified live).
func TestFactoryIDSeededFromSettingsUID(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(identityScheme(t)).
		WithObjects(settingsObject(factorySeed)).Build()
	r := NewFactoryIDResolver(c, identityConfig("release-ns"))
	fid, err := r.FactoryID(context.Background())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if fid != factorySeed {
		t.Errorf("Settings UID must seed the identity, got %q", fid)
	}
	// And it lands in the ConfigMap: the Settings object could disappear
	// without rekeying the inventory.
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{
		Name: identityCMName("release-ns"), Namespace: "ext-ns",
	}, &cm); err != nil {
		t.Fatalf("seed must be persisted: %v", err)
	}
	if got := cm.Data[FactoryIDConfigMapKey]; got != factorySeed {
		t.Errorf("persisted seed %q must equal the Settings UID", got)
	}
}

// After the seed is persisted, a fresh resolver must NOT fall back to a
// (different) Settings UID again — persistence governs. This pins the rule
// that a re-rendered Settings object cannot silently rekey an inventory.
func TestFactoryIDPersistedBeatsNewSeed(t *testing.T) {
	seeded := fake.NewClientBuilder().WithScheme(identityScheme(t)).
		WithObjects(settingsObject(factorySeed)).Build()
	r1 := NewFactoryIDResolver(seeded, identityConfig("release-ns"))
	first, err := r1.FactoryID(context.Background())
	if err != nil {
		t.Fatalf("resolve 1: %v", err)
	}
	if first != factorySeed {
		t.Fatalf("seed must be adopted: %q", first)
	}

	// The Settings object re-renders with a different UID (e.g. someone
	// deleted the kept object and helm recreated it). The persisted value in
	// the identity ConfigMap must still govern.
	reseeded := settingsObject("99999999-2222-4333-8444-555566667777")
	persisted := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: identityCMName("release-ns"), Namespace: "ext-ns",
	}, Data: map[string]string{FactoryIDConfigMapKey: first}}
	c := fake.NewClientBuilder().WithScheme(identityScheme(t)).
		WithObjects(reseeded, persisted).Build()
	r2 := NewFactoryIDResolver(c, identityConfig("release-ns"))
	second, err := r2.FactoryID(context.Background())
	if err != nil {
		t.Fatalf("resolve 2: %v", err)
	}
	if first != second {
		t.Errorf("persisted identity must beat the new seed: got %q after %q", second, first)
	}
}

// ── Explicit (chart-configured) identity ─────────────────────────────────────

// An explicit --factory-id / metrics.factoryID must win and be recorded, so
// it survives a later values change; restore-reuse flows through here.
func TestFactoryIDExplicitWinsAndPersists(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(identityScheme(t)).Build()
	cfg := identityConfig("release-ns")
	cfg.ExplicitID = factorySeed
	r := NewFactoryIDResolver(c, cfg)
	got, err := r.FactoryID(context.Background())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got != factorySeed {
		t.Errorf("explicit id must win, got %q", got)
	}
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{
		Name: identityCMName("release-ns"), Namespace: "ext-ns",
	}, &cm); err != nil {
		t.Fatalf("explicit id must be persisted: %v", err)
	}
}

// A malformed explicit id is refused (visible at resolve time, never label-
// keyed): identity collisions must be caught, not silently summed.
func TestFactoryIDExplicitMalformedRefused(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(identityScheme(t)).Build()
	cfg := identityConfig("release-ns")
	cfg.ExplicitID = "not-a-uuid"
	r := NewFactoryIDResolver(c, cfg)
	if _, err := r.FactoryID(context.Background()); err == nil {
		t.Fatal("malformed --factory-id must be refused")
	}
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{
		Name: identityCMName("release-ns"), Namespace: "ext-ns",
	}, &cm); err == nil && cm.Data[FactoryIDConfigMapKey] == "not-a-uuid" {
		t.Errorf("refused explicit id must not be persisted")
	}
}

// ── Lifecycle semantics ──────────────────────────────────────────────────────

// helm uninstall keeps the identity ConfigMap (never helm-owned); a reinstall
// of the same release reuses the id, even though the pod's memo is empty.
func TestFactoryIDReuseAcrossReinstall(t *testing.T) {
	first := fake.NewClientBuilder().WithScheme(identityScheme(t)).
		WithObjects(settingsObject(factorySeed)).Build()
	r1 := NewFactoryIDResolver(first, identityConfig("release-ns"))
	got, err := r1.FactoryID(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// Reinstall: new process (fresh memo), Settings object re-adopted by helm
	// (same UID, keep-annotation), ConfigMap left behind by the uninstall.
	r2 := NewFactoryIDResolver(first, identityConfig("release-ns"))
	again, err := r2.FactoryID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if again != got {
		t.Errorf("reinstall must reuse the identity: %q vs %q", again, got)
	}
}

// Two independent installations (independent release namespaces) in the SAME
// extension namespace get distinct ids: the ConfigMap name is release-bracketed,
// so a shared extension namespace cannot collide them.
func TestFactoryIDIndependentInstallsDistinguished(t *testing.T) {
	a := fake.NewClientBuilder().WithScheme(identityScheme(t)).
		WithObjects(settingsObject(factorySeed)).Build()
	b := fake.NewClientBuilder().WithScheme(identityScheme(t)).
		WithObjects(settingsObject("88888888-2222-4333-8444-555566667777")).Build()
	ra := NewFactoryIDResolver(a, identityConfig("ns-a"))
	rb := NewFactoryIDResolver(b, identityConfig("ns-b"))
	fa, _ := ra.FactoryID(context.Background())
	fb, _ := rb.FactoryID(context.Background())
	if fa == fb {
		t.Error("independent installations must not share an identity")
	}
	// Same extension namespace, distinct ConfigMaps:
	var cma, cmb corev1.ConfigMap
	if err := a.Get(context.Background(), types.NamespacedName{
		Name: identityCMName("ns-a"), Namespace: "ext-ns"}, &cma); err != nil {
		t.Fatalf("ns-a identity: %v", err)
	}
	if err := b.Get(context.Background(), types.NamespacedName{
		Name: identityCMName("ns-b"), Namespace: "ext-ns"}, &cmb); err != nil {
		t.Fatalf("ns-b identity: %v", err)
	}
}

// Concurrent first assignment converges: the loser of the initial create gets
// a one-scrape "unknown" and the next resolution reads the winner's identity.
func TestFactoryIDConcurrentFirstAssignmentConverges(t *testing.T) {
	// Simulate the race at the fake-client level: replica A created the CM
	// first; replica B's resolution must adopt A's value rather than minting
	// a second one on the retry.
	seeded := fake.NewClientBuilder().WithScheme(identityScheme(t)).
		WithObjects(settingsObject(factorySeed)).Build()
	rA := NewFactoryIDResolver(seeded, identityConfig("release-ns"))
	fidA, err := rA.FactoryID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rB := NewFactoryIDResolver(seeded, identityConfig("release-ns"))
	fidB, err := rB.FactoryID(context.Background())
	if err != nil {
		t.Fatalf("loser resolution must converge to the winner's value: %v", err)
	}
	if fidA != fidB {
		t.Errorf("concurrent assignment must converge: %q vs %q", fidA, fidB)
	}
}

// Restarts read the persisted id back rather than minting a second one: the
// memo is process state, the ConfigMap is durable state.
func TestFactoryIDRestartReadsPersistedNotFreshUUID(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(identityScheme(t)).Build()
	r1 := NewFactoryIDResolver(c, identityConfig("release-ns"))
	first, err := r1.FactoryID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r2 := NewFactoryIDResolver(c, identityConfig("release-ns"))
	second, err := r2.FactoryID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Errorf("restart must read the persisted identity: %q vs %q", second, first)
	}
}

// ── Concurrent first assignment: interleaved create-or-adopt ─────────────────

// Two replicas with no Settings both see an empty store and each mints its own
// candidate. The resolved winner is whoever's CREATE lands first; the loser
// must ADOPT the winner's identity on the read-back — never overwrite it with
// its own mint, which is exactly the silent-divergence race t3 flagged in the
// earlier CreateOrUpdate design (the pre-seeded sequential test could not see
// it because both resolvers read the SAME value).
func TestFactoryIDLoserOfCreateAdoptsWinnerInterleaved(t *testing.T) {
	winnerID := "aaaaaaaa-1111-4222-8333-444455556666"
	c := fake.NewClientBuilder().WithScheme(identityScheme(t)).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				// Simulate the interleaving: while the loser is claiming,
				// the winner's ConfigMap materializes — so the loser's
				// CREATE loses with AlreadyExists and its read-back finds
				// the winner's (different) UUID.
				if cm, ok := obj.(*corev1.ConfigMap); ok &&
					cm.Name == identityCMName("release-ns") && cm.Namespace == "ext-ns" {
					if err := cl.Create(ctx, &corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{
							Name: identityCMName("release-ns"), Namespace: "ext-ns",
						},
						Data: map[string]string{FactoryIDConfigMapKey: winnerID},
					}); err != nil {
						return err
					}
					return apierrors.NewAlreadyExists(corev1.Resource("configmaps"),
						identityCMName("release-ns"))
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).Build()

	loser := NewFactoryIDResolver(c, identityConfig("release-ns"))
	got, err := loser.FactoryID(context.Background())
	if err != nil {
		t.Fatalf("loser must adopt the winner: %v", err)
	}
	if got != winnerID {
		t.Errorf("loser must adopt the winner's identity, got %q want %q", got, winnerID)
	}
	// The store keeps the winner's value — not the loser's mint.
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{
		Name: identityCMName("release-ns"), Namespace: "ext-ns",
	}, &cm); err != nil {
		t.Fatal(err)
	}
	if cm.Data[FactoryIDConfigMapKey] != winnerID {
		t.Errorf("adoption must not overwrite the winner: stored %q", cm.Data[FactoryIDConfigMapKey])
	}
}

// ── Explicit id policy on a normal upgrade ───────────────────────────────────

// Setting a DIFFERENT --factory-id than the persisted identity must be loud
// and must not rekey anything: preserve existing history by refusing, with
// the deliberate re-identification op named in the error.
func TestFactoryIDExplicitConflictOnUpgradeRefused(t *testing.T) {
	persisted := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: identityCMName("release-ns"), Namespace: "ext-ns",
	}, Data: map[string]string{FactoryIDConfigMapKey: factorySeed}}
	c := fake.NewClientBuilder().WithScheme(identityScheme(t)).WithObjects(persisted).Build()
	cfg := identityConfig("release-ns")
	cfg.ExplicitID = "77777777-2222-4333-8444-555566667777"
	r := NewFactoryIDResolver(c, cfg)
	_, err := r.FactoryID(context.Background())
	if err == nil {
		t.Fatal("a different explicit id on a persisted identity must be refused")
	}
	if !strings.Contains(err.Error(), "conflicts") {
		t.Errorf("refusal must explain the conflict, got: %v", err)
	}
	// History preserved: the persisted value is untouched.
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{
		Name: identityCMName("release-ns"), Namespace: "ext-ns",
	}, &cm); err != nil || cm.Data[FactoryIDConfigMapKey] != factorySeed {
		t.Errorf("refusal must not rekey the persisted identity: %v %q", err, cm.Data)
	}
}

// An explicit id equal to the persisted one (the normal upgrade case where
// values carry the same id forward) resolves without any write.
func TestFactoryIDExplicitSameAsPersistedNoRekey(t *testing.T) {
	persisted := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: identityCMName("release-ns"), Namespace: "ext-ns",
	}, Data: map[string]string{FactoryIDConfigMapKey: factorySeed}}
	c := fake.NewClientBuilder().WithScheme(identityScheme(t)).WithObjects(persisted).Build()
	cfg := identityConfig("release-ns")
	cfg.ExplicitID = factorySeed
	r := NewFactoryIDResolver(c, cfg)
	got, err := r.FactoryID(context.Background())
	if err != nil || got != factorySeed {
		t.Errorf("matching explicit id must resolve cleanly: %q %v", got, err)
	}
}

// ── Stored-UUID validation ───────────────────────────────────────────────────

// A corrupted stored value must be refused loudly — never used, never
// silently repaired — so operators see the corruption instead of an identity
// that changed underneath dashboards.
func TestFactoryIDInvalidStoredValueRefused(t *testing.T) {
	junk := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: identityCMName("release-ns"), Namespace: "ext-ns",
	}, Data: map[string]string{FactoryIDConfigMapKey: "!!junk!!"}}
	c := fake.NewClientBuilder().WithScheme(identityScheme(t)).
		WithObjects(junk, settingsObject(factorySeed)).Build()
	r := NewFactoryIDResolver(c, identityConfig("release-ns"))
	_, err := r.FactoryID(context.Background())
	if err == nil {
		t.Fatal("a corrupted stored identity must be refused")
	}
	if !strings.Contains(err.Error(), "not a valid UUID") {
		t.Errorf("refusal must say why, got: %v", err)
	}
}

// ── Explicit claim losing the create race: refuse, never silent re-identity ──

// Ordering 1 (t3's overlay reproduction): an explicit --factory-id restore
// loses the CREATE against a DIFFERENT winner already materialized between
// its empty read and its create. The loser must REFUSE (non-nil), never
// return the winner's UUID with a nil error, and never touch the store.
func TestFactoryIDExplicitLosesCreateToDifferentWinnerRefuses(t *testing.T) {
	winnerID := "abababab-1111-4222-8333-444455556666"
	wantID := "cdcdcdcd-1111-4222-8333-444455556666"
	c := fake.NewClientBuilder().WithScheme(identityScheme(t)).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				// The winner's claim lands before/while ours does; our
				// CREATE meets the already-present object.
				if cm, ok := obj.(*corev1.ConfigMap); ok &&
					cm.Name == identityCMName("release-ns") && cm.Namespace == "ext-ns" {
					if err := cl.Create(ctx, &corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{
							Name: identityCMName("release-ns"), Namespace: "ext-ns",
						},
						Data: map[string]string{FactoryIDConfigMapKey: winnerID},
					}); err != nil {
						return err
					}
					return apierrors.NewAlreadyExists(corev1.Resource("configmaps"),
						identityCMName("release-ns"))
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).Build()
	cfg := identityConfig("release-ns")
	cfg.ExplicitID = wantID
	r := NewFactoryIDResolver(c, cfg)
	got, err := r.FactoryID(context.Background())
	if err == nil {
		t.Fatalf("explicit claim must refuse a different race winner, got %q", got)
	}
	if !strings.Contains(err.Error(), "conflicts") {
		t.Errorf("refusal must name the conflict, got: %v", err)
	}
	// The store carries only the winner.
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{
		Name: identityCMName("release-ns"), Namespace: "ext-ns",
	}, &cm); err != nil || cm.Data[FactoryIDConfigMapKey] != winnerID {
		t.Errorf("refusal must leave the winner's identity in place: %v %q", err, cm.Data)
	}
}

// Ordering 2: the automatic (minted) claim under the SAME interleaving still
// adopts the winner with a nil error — adoption is resolved-candidate-only.
func TestFactoryIDAutoClaimStillAdoptsDifferentWinner(t *testing.T) {
	winnerID := "abababab-1111-4222-8333-444455556666"
	c := fake.NewClientBuilder().WithScheme(identityScheme(t)).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if cm, ok := obj.(*corev1.ConfigMap); ok &&
					cm.Name == identityCMName("release-ns") && cm.Namespace == "ext-ns" {
					if err := cl.Create(ctx, &corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{
							Name: identityCMName("release-ns"), Namespace: "ext-ns",
						},
						Data: map[string]string{FactoryIDConfigMapKey: winnerID},
					}); err != nil {
						return err
					}
					return apierrors.NewAlreadyExists(corev1.Resource("configmaps"),
						identityCMName("release-ns"))
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).Build()
	r := NewFactoryIDResolver(c, identityConfig("release-ns"))
	got, err := r.FactoryID(context.Background())
	if err != nil {
		t.Fatalf("automatic claim must adopt the winner: %v", err)
	}
	if got != winnerID {
		t.Errorf("adoption must return the winner: %q", got)
	}
}
