package aiworkload

import (
	"sort"

	aiplatformv1alpha1 "github.com/SUSE/aif-operator/api/v1alpha1"
	"github.com/SUSE/aif-operator/internal/naming"
)

// HelmOpKey identifies one desired HelmOp/Bundle and how many clusters it targets.
type HelmOpKey struct {
	Namespace          string // fleet-local | fleet-default
	Name               string // deterministic bundle name
	ComponentChartName string // chart name (for componentStatuses.componentName)
	ReleaseName        string // capped Helm release name (for componentStatuses.releaseName)
	ExpectedClusters   int    // clusters this HelmOp is responsible for
}

// blueprintBundleName is the deterministic bundle/HelmOp name for a component, a pure
// function of (workload, chartName). Mirrors the naming used by ensureBlueprintHelmOp.
func blueprintBundleName(workloadName, chartName string) string {
	return naming.TruncateDNS1123Label(workloadName+"-"+naming.Slugify(chartName), 63)
}

// blueprintBundleNames is spec.fleetBundleNames for a blueprint workload: one
// bundle name per component, in the Blueprint's component order.
func blueprintBundleNames(workloadName string, components []aiplatformv1alpha1.BlueprintComponent) []string {
	names := make([]string, 0, len(components))
	for _, c := range components {
		names = append(names, blueprintBundleName(workloadName, c.ChartName))
	}
	return names
}

// desiredHelmOpKeys returns the sorted set of HelmOps a blueprint workload should have.
// FleetBundle and GitOps use up to two objects per component: fleet-local for
// the local target and fleet-default for downstream targets. Non-blueprint
// strategies (Helm) return nil.
func desiredHelmOpKeys(
	workloadName string,
	targetClusters []string,
	components []aiplatformv1alpha1.BlueprintComponent,
	strategy aiplatformv1alpha1.AIWorkloadDeployStrategy,
) []HelmOpKey {
	localCount, downstreamCount := 0, 0
	for _, c := range targetClusters {
		if c == "local" {
			localCount = 1
		} else {
			downstreamCount++
		}
	}
	hasLocal := localCount > 0
	hasDownstream := downstreamCount > 0

	keys := make([]HelmOpKey, 0, len(components)*2)
	for _, c := range components {
		name := blueprintBundleName(workloadName, c.ChartName)
		release := capReleaseName(componentReleaseName(c))
		switch strategy {
		case aiplatformv1alpha1.AIWorkloadDeployFleetBundle, aiplatformv1alpha1.AIWorkloadDeployGitOps:
			if hasLocal {
				keys = append(keys, HelmOpKey{Namespace: "fleet-local", Name: name, ComponentChartName: c.ChartName, ReleaseName: release, ExpectedClusters: localCount})
			}
			if hasDownstream {
				keys = append(keys, HelmOpKey{Namespace: "fleet-default", Name: name, ComponentChartName: c.ChartName, ReleaseName: release, ExpectedClusters: downstreamCount})
			}
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Namespace != keys[j].Namespace {
			return keys[i].Namespace < keys[j].Namespace
		}
		return keys[i].Name < keys[j].Name
	})
	return keys
}
