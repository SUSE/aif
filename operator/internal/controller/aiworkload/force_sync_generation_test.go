package aiworkload

import (
	"strconv"
	"testing"
)

// Fleet's HelmOp type declares forceSyncGeneration with omitempty, and Fleet
// writes the whole object back when it adds its finalizer, so a rendered 0 is
// dropped. Re-applying the 0 is then a spec change that bumps the generation
// right after creation, while Fleet is still resolving the chart version; a
// reconcile reading a stale status then writes the Bundle without
// spec.helm.version and the agent installs the newest chart instead of the
// pinned one. Rendering the field only for a non-zero retry epoch keeps the
// applied spec identical to what Fleet writes back.

func setRetryEpoch(annotations map[string]string, epoch int64) map[string]string {
	if annotations == nil {
		annotations = map[string]string{}
	}
	if epoch > 0 {
		annotations[retryEpochAnnotation] = strconv.FormatInt(epoch, 10)
	}
	return annotations
}

func TestRender_HelmOpForceSyncGenerationOnlyForRetryEpoch(t *testing.T) {
	for _, epoch := range []int64{0, 3} {
		e := newHelmOpDepsEnv(t, true)
		e.w.Annotations = setRetryEpoch(e.w.Annotations, epoch)
		c := depComponent()
		c.DependsOn = nil
		e.render(t, c)
		ho, ok := fleetObject(t, e.c, helmOpGVK.Kind, blueprintBundleName(e.w.Name, c.ChartName))
		if !ok {
			t.Fatal("HelmOp not rendered")
		}
		got, found := ho.Object["spec"].(map[string]any)["forceSyncGeneration"]
		if epoch == 0 {
			if found {
				t.Fatalf("epoch 0: spec.forceSyncGeneration = %v, want it omitted", got)
			}
			continue
		}
		if !found || got != epoch {
			t.Fatalf("epoch %d: spec.forceSyncGeneration = %v (found=%v), want %d", epoch, got, found, epoch)
		}
	}
}

func TestRender_GitOpsHelmOpForceSyncGenerationOnlyForRetryEpoch(t *testing.T) {
	for _, epoch := range []int64{0, 3} {
		e := newGitOpsSwitchEnv(t)
		e.w.Annotations = setRetryEpoch(e.w.Annotations, epoch)
		if err := e.render(t, gitOpsSwitchBundle); err != nil {
			t.Fatalf("ensureBlueprintGitFile: %v", err)
		}
		docs := gitOpsDocs(t, e.remote, gitOpsSwitchBundle)
		if len(docs) != 1 {
			t.Fatalf("published %d documents, want 1", len(docs))
		}
		if docs[0]["kind"] != helmOpGVK.Kind {
			t.Fatalf("published kind = %v, want %s", docs[0]["kind"], helmOpGVK.Kind)
		}
		got, found := docs[0]["spec"].(map[string]any)["forceSyncGeneration"]
		if epoch == 0 {
			if found {
				t.Fatalf("epoch 0: published spec.forceSyncGeneration = %v, want it omitted", got)
			}
			continue
		}
		if !found || got != float64(epoch) {
			t.Fatalf("epoch %d: published spec.forceSyncGeneration = %v (found=%v), want %d", epoch, got, found, epoch)
		}
	}
}
