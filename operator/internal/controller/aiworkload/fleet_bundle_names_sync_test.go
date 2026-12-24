/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package aiworkload

import (
	"context"
	stderrors "errors"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
)

// A version that renames a component (vllm -> vllm-stack) must replace the
// stale name in spec.fleetBundleNames, keep the pass's unsaved status, and
// leave the object writable by the status update that ends the pass.
func TestSyncFleetBundleNames_RecordsRenamedComponent(t *testing.T) {
	ctx := context.Background()
	w := &aiplatformv1alpha1.AIWorkload{
		ObjectMeta: metav1.ObjectMeta{Name: "wl", Namespace: "default"},
		Spec: aiplatformv1alpha1.AIWorkloadSpec{
			DeployStrategy:   aiplatformv1alpha1.AIWorkloadDeployFleetBundle,
			FleetBundleNames: []string{"wl-vllm", "wl-open-webui"},
		},
	}
	c := fake.NewClientBuilder().WithScheme(gitRepoTestScheme()).
		WithStatusSubresource(&aiplatformv1alpha1.AIWorkload{}).WithObjects(w).Build()
	r := &AIWorkloadReconciler{Client: c, Scheme: gitRepoTestScheme()}
	if err := c.Get(ctx, client.ObjectKeyFromObject(w), w); err != nil {
		t.Fatal(err)
	}
	w.Status.Phase = aiplatformv1alpha1.AIWorkloadPhasePending // unsaved, from this pass

	components := []aiplatformv1alpha1.BlueprintComponent{{ChartName: "vllm-stack"}, {ChartName: "open-webui"}}
	if err := r.syncFleetBundleNames(ctx, w, components); err != nil {
		t.Fatalf("sync: %v", err)
	}

	want := []string{"wl-vllm-stack", "wl-open-webui"}
	if !slices.Equal(w.Spec.FleetBundleNames, want) {
		t.Fatalf("in-memory fleetBundleNames = %v, want %v", w.Spec.FleetBundleNames, want)
	}
	if w.Status.Phase != aiplatformv1alpha1.AIWorkloadPhasePending {
		t.Fatalf("in-memory status was lost: phase = %q", w.Status.Phase)
	}
	stored := &aiplatformv1alpha1.AIWorkload{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(w), stored); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stored.Spec.FleetBundleNames, want) {
		t.Fatalf("stored fleetBundleNames = %v, want %v", stored.Spec.FleetBundleNames, want)
	}
	if err := c.Status().Update(ctx, w); err != nil {
		t.Fatalf("status update after sync must not conflict: %v", err)
	}

	// Already current: no write.
	rv := w.ResourceVersion
	if err := r.syncFleetBundleNames(ctx, w, components); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if w.ResourceVersion != rv {
		t.Fatalf("an unchanged list must not be written (resourceVersion %s -> %s)", rv, w.ResourceVersion)
	}
}

// Deleting a GitOps workload must remove the git file of a component whose
// bundle is not (yet) in spec.fleetBundleNames, found through the owner label;
// otherwise Fleet keeps deploying it after the workload is gone.
func TestGitOpsDeletion_RemovesFileOfUnlistedBundle(t *testing.T) {
	e := newGitOpsSwitchEnv(t, seedHelmOp(gitOpsSwitchBundle, switchUID, false))
	e.r.Recorder = record.NewFakeRecorder(16)
	e.w.Spec.DeployStrategy = aiplatformv1alpha1.AIWorkloadDeployGitOps
	e.w.Spec.FleetBundleNames = []string{"private-source-workload-old"}
	if err := e.render(t, gitOpsSwitchBundle); err != nil {
		t.Fatalf("publish: %v", err)
	}
	filePath := gitOpsFilePath(gitOpsSwitchBundle)
	if !gitOpsFileExists(t, e.remote, filePath) {
		t.Fatalf("setup: %s was not published", filePath)
	}

	ctx := context.Background()
	e.w.Finalizers = []string{aiWorkloadFinalizer}
	if err := e.c.Update(ctx, e.w); err != nil {
		t.Fatal(err)
	}
	if err := e.c.Delete(ctx, e.w); err != nil {
		t.Fatal(err)
	}
	if err := e.c.Get(ctx, client.ObjectKeyFromObject(e.w), e.w); err != nil {
		t.Fatal(err)
	}
	if _, err := e.r.handleDeletion(ctx, e.w); err != nil {
		t.Fatalf("handleDeletion: %v", err)
	}
	if gitOpsFileExists(t, e.remote, filePath) {
		t.Fatalf("%s must be removed on deletion even though it is not in fleetBundleNames", filePath)
	}
}

func failUIDLabelList(err error) interceptor.Funcs {
	return interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			listOpts := &client.ListOptions{}
			for _, opt := range opts {
				opt.ApplyToList(listOpts)
			}
			if listOpts.LabelSelector != nil && strings.Contains(listOpts.LabelSelector.String(), workloadUIDLabel) {
				return err
			}
			return c.List(ctx, list, opts...)
		},
	}
}

// When listing by workload UID label returns Forbidden (e.g. restricted
// fleet-default namespace on a locked-down cluster), allWorkloadBundleNames
// must fall back to the statically recorded names in spec.fleetBundleNames
// and allow deletion to complete, deleting the recorded bundle and removing the finalizer.
// Note: The GitOps deploy strategy shares the same allWorkloadBundleNames discovery check in handleDeletion.
func TestHandleDeletion_ForbiddenFallsBackToRecordedNames(t *testing.T) {
	ctx := context.Background()
	w := &aiplatformv1alpha1.AIWorkload{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "wl-forbidden",
			Namespace:  "default",
			UID:        "test-uid-forbidden",
			Finalizers: []string{aiWorkloadFinalizer},
		},
		Spec: aiplatformv1alpha1.AIWorkloadSpec{
			DeployStrategy:   aiplatformv1alpha1.AIWorkloadDeployFleetBundle,
			FleetBundleNames: []string{"recorded-bundle"},
		},
	}
	ts := metav1.Now()
	w.DeletionTimestamp = &ts

	// Create a Bundle for the recorded name so handleDeletion can delete it
	recordedBundle := &unstructured.Unstructured{}
	recordedBundle.SetGroupVersionKind(bundleGVK)
	recordedBundle.SetName("recorded-bundle")
	recordedBundle.SetNamespace("fleet-local")

	forbiddenList := failUIDLabelList(apierrors.NewForbidden(
		schema.GroupResource{Group: "fleet.cattle.io", Resource: "bundles"}, "restricted", stderrors.New("rbac denied")))

	scheme := gitRepoTestScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(w, recordedBundle).WithInterceptorFuncs(forbiddenList).Build()
	rec := record.NewFakeRecorder(16)
	r := &AIWorkloadReconciler{Client: c, Scheme: scheme, Recorder: rec}

	// 1. Direct test: allWorkloadBundleNames must ignore Forbidden and fall back to recorded names
	names, err := r.allWorkloadBundleNames(ctx, w)
	if err != nil {
		t.Fatalf("allWorkloadBundleNames should ignore Forbidden and succeed, got: %v", err)
	}
	if !slices.Equal(names, []string{"recorded-bundle"}) {
		t.Fatalf("expected recorded names %v, got %v", []string{"recorded-bundle"}, names)
	}

	// 2. handleDeletion must proceed to clean up recorded bundles and remove the finalizer
	if _, err := r.handleDeletion(ctx, w); err != nil {
		t.Fatalf("handleDeletion should not fail on Forbidden List: %v", err)
	}
	if slices.Contains(w.Finalizers, aiWorkloadFinalizer) {
		t.Fatalf("finalizer should have been removed, but remains: %v", w.Finalizers)
	}

	// 3. Confirm that the recorded bundle was indeed deleted from the cluster
	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(bundleGVK)
	err = c.Get(ctx, types.NamespacedName{Name: "recorded-bundle", Namespace: "fleet-local"}, got)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("recorded bundle should be deleted, got %v", err)
	}
}

// When listing by workload UID label encounters a transient error (e.g. timeout,
// rate limiting), allWorkloadBundleNames must return the error so handleDeletion
// fails and keeps the finalizer, preventing bundles from being orphaned.
func TestHandleDeletion_TransientErrorKeepsFinalizer(t *testing.T) {
	ctx := context.Background()
	transientErr := stderrors.New("connection timeout: api-server unreachable")
	transientList := failUIDLabelList(transientErr)
	scheme := gitRepoTestScheme()

	t.Run("past keepReleaseDeleteDeadline the discovery check in handleDeletion catches the error", func(t *testing.T) {
		w := &aiplatformv1alpha1.AIWorkload{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "wl-transient-past-deadline",
				Namespace:  "default",
				UID:        "test-uid-transient-past",
				Finalizers: []string{aiWorkloadFinalizer},
			},
			Spec: aiplatformv1alpha1.AIWorkloadSpec{
				DeployStrategy:   aiplatformv1alpha1.AIWorkloadDeployFleetBundle,
				FleetBundleNames: []string{"recorded-bundle"},
			},
		}
		ts := metav1.Now()
		w.DeletionTimestamp = &ts

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(w).WithInterceptorFuncs(transientList).Build()
		rec := record.NewFakeRecorder(16)
		// Inject a clock past keepReleaseDeleteDeadline so releaseBeforeDelete warns and
		// continues (stop=false), forcing handleDeletion to reach allWorkloadBundleNames.
		r := &AIWorkloadReconciler{
			Client:   c,
			Scheme:   scheme,
			Recorder: rec,
			now:      func() time.Time { return ts.Add(keepReleaseDeleteDeadline + time.Minute) },
		}

		// 1. Direct test: allWorkloadBundleNames must return the transient error
		names, err := r.allWorkloadBundleNames(ctx, w)
		if err == nil {
			t.Fatalf("allWorkloadBundleNames should return transient error, got nil (names: %v)", names)
		}
		if !stderrors.Is(err, transientErr) {
			t.Fatalf("expected transientErr, got %v", err)
		}

		// 2. handleDeletion must reach the bundle discovery check, fail on transient error, and keep the finalizer
		if _, err := r.handleDeletion(ctx, w); err == nil {
			t.Fatalf("handleDeletion should fail on transient error to keep finalizer, got nil")
		}
		if !slices.Contains(w.Finalizers, aiWorkloadFinalizer) {
			t.Fatalf("finalizer must be kept on transient error, but was removed")
		}
	})

	t.Run("before keepReleaseDeleteDeadline the keepResources retry catches the error", func(t *testing.T) {
		w := &aiplatformv1alpha1.AIWorkload{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "wl-transient-before-deadline",
				Namespace:  "default",
				UID:        "test-uid-transient-before",
				Finalizers: []string{aiWorkloadFinalizer},
			},
			Spec: aiplatformv1alpha1.AIWorkloadSpec{
				DeployStrategy:   aiplatformv1alpha1.AIWorkloadDeployFleetBundle,
				FleetBundleNames: []string{"recorded-bundle"},
			},
		}
		ts := metav1.Now()
		w.DeletionTimestamp = &ts

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(w).WithInterceptorFuncs(transientList).Build()
		rec := record.NewFakeRecorder(16)
		r := &AIWorkloadReconciler{Client: c, Scheme: scheme, Recorder: rec}

		if _, err := r.handleDeletion(ctx, w); err == nil {
			t.Fatalf("handleDeletion before deadline should fail to keep finalizer, got nil")
		}
		if !slices.Contains(w.Finalizers, aiWorkloadFinalizer) {
			t.Fatalf("finalizer must be kept on transient error, but was removed")
		}
	})
}
