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
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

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
