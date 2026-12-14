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

package v1alpha1

import (
	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	BlueprintNameLabel    = "ai-factory.suse.com/blueprint-name"
	BlueprintVersionLabel = "ai-factory.suse.com/blueprint-version"

	// BlueprintSourceLabel is a provenance marker: the Helm chart stamps
	// BlueprintSourceBundled on blueprints shipped with the product. This is
	// distinct from spec.source (the BlueprintOrigin enum SUSE/Nvidia/Partner/Community/Custom).
	BlueprintSourceLabel   = "ai-factory.suse.com/source"
	BlueprintSourceBundled = "bundled"

	// BlueprintCatalogLabel records which catalog a Blueprint belongs to.
	// Bundled blueprints carry BlueprintCatalogDefault; git-sourced blueprints
	// are grouped by their catalog name.
	BlueprintCatalogLabel   = "ai-factory.suse.com/catalog"
	BlueprintCatalogDefault = "suse-default"
)

// ComponentVendor selects the secret-injection profile for a Blueprint
// component. "suse" preserves the historical combined-secret + global.imagePullSecrets
// behavior. "nvidia" creates ngc-secret + ngc-api in the target namespace
// and writes both common pull-secret value paths.
// +kubebuilder:validation:Enum=suse;nvidia
type ComponentVendor string

const (
	ComponentVendorSUSE   ComponentVendor = "suse"
	ComponentVendorNvidia ComponentVendor = "nvidia"
)

// BlueprintOrigin identifies where a blueprint came from.
// Named "Origin" (not "Source") to avoid collision with the existing
// BlueprintSource struct in aiworkload_types.go, which is a reference type.
// The user-visible field name remains "source" via the JSON tag.
// +kubebuilder:validation:Enum=SUSE;Nvidia;Partner;Community;Custom
type BlueprintOrigin string

const (
	BlueprintOriginSUSE      BlueprintOrigin = "SUSE"
	BlueprintOriginNvidia    BlueprintOrigin = "Nvidia"
	BlueprintOriginPartner   BlueprintOrigin = "Partner"
	BlueprintOriginCommunity BlueprintOrigin = "Community"
	BlueprintOriginCustom    BlueprintOrigin = "Custom"
)

// RollbackPolicy controls whether workloads of a Blueprint version may be rolled back.
// +kubebuilder:validation:Enum=Allowed;Disabled
type RollbackPolicy string

const (
	RollbackAllowed  RollbackPolicy = "Allowed"
	RollbackDisabled RollbackPolicy = "Disabled"
)

// BlueprintComponent defines one Helm chart in a Blueprint.
// +kubebuilder:validation:XValidation:rule="!has(self.dependsOn) || !(self.chartName in self.dependsOn)",message="a component cannot depend on itself"
type BlueprintComponent struct {
	// ChartRepo is the Rancher ClusterRepo name. HTTP, OCI, and git-backed
	// ClusterRepos are supported. For git-backed repos (spec.gitRepo) the operator
	// fetches the indexed commit directly and deploys the chart as a self-contained
	// Fleet Bundle; such charts must compress to under ~1MiB.
	// The reserved name aif-builtin is not a ClusterRepo: it selects a chart built
	// into the operator. Today that is aif-overlay, which renders nothing, so the
	// component is only its Kustomize overlay; it takes no Helm values.
	// +kubebuilder:validation:MinLength=1
	ChartRepo string `json:"chartRepo"`
	// ChartName is the Helm chart name.
	// +kubebuilder:validation:MinLength=1
	ChartName string `json:"chartName"`
	// ChartVersion is the semver chart version.
	// +kubebuilder:validation:MinLength=1
	ChartVersion string `json:"chartVersion"`
	// Vendor selects the secret-injection profile. Defaults to "suse" so
	// existing blueprints behave identically after CRD upgrade.
	// +kubebuilder:default=suse
	// +optional
	Vendor ComponentVendor `json:"vendor,omitempty"`
	// AdditionalPullSecretVendors lists extra vendors whose pull secrets are
	// delivered to this component's namespace without touching its Helm values,
	// for charts that create pods from another vendor's images (the chart's
	// values must reference the secrets). Optional; absent behaves as before.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=2
	AdditionalPullSecretVendors []ComponentVendor `json:"additionalPullSecretVendors,omitempty"`
	// Values are the Helm values for this component.
	// +optional
	Values *apixv1.JSON `json:"values,omitempty"`
	// Questions replaces this chart's questions.yaml in the Blueprint UI.
	// Omit to use chart questions; an empty questions array selects YAML only.
	// +optional
	Questions *BlueprintQuestions `json:"questions,omitempty"`
	// TargetNamespace optionally pins this component to a fixed namespace.
	// When empty, the AIWorkload's targetNamespace (from the install wizard) is used.
	// Must be a valid DNS-1123 label (lowercase alphanumerics and '-', starting
	// and ending with an alphanumeric, max 63 chars).
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	TargetNamespace string `json:"targetNamespace,omitempty"`
	// ReleaseName optionally pins this component's Helm release name.
	// When empty, the chart name is used (the historical default). The operator
	// still passes this through capReleaseName, so a value within the limit is
	// used verbatim while an over-long one is truncated to a valid release name.
	// Must be a valid Helm release name (lowercase alphanumerics and '-', starting
	// and ending with an alphanumeric, max 53 chars — Helm/Fleet's release-name limit).
	// +optional
	// +kubebuilder:validation:MaxLength=53
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	ReleaseName string `json:"releaseName,omitempty"`
	// Kustomize post-renders the component's rendered Helm output. Optional.
	// Absent means the component deploys exactly as before this field existed.
	// +optional
	Kustomize *ComponentKustomize `json:"kustomize,omitempty"`

	// DependsOn lists sibling component chartNames (this blueprint's listMapKey)
	// that must be Ready before this component deploys. Maps to Fleet's
	// HelmOp/Bundle spec.dependsOn.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	DependsOn []string `json:"dependsOn,omitempty"`

	// ValuesFrom reads extra Helm values at deploy time from ConfigMap or
	// Secret keys, passed through to Fleet's spec.helm.valuesFrom.
	// +optional
	// +kubebuilder:validation:MaxItems=8
	ValuesFrom []ComponentValuesFrom `json:"valuesFrom,omitempty"`
}

// ValuesFromKeyRef points at one key of a ConfigMap or Secret.
type ValuesFromKeyRef struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// +optional
	Key string `json:"key,omitempty"`
}

// ComponentValuesFrom is one deploy-time values source.
// +kubebuilder:validation:XValidation:rule="has(self.configMapKeyRef) != has(self.secretKeyRef)",message="set exactly one of configMapKeyRef or secretKeyRef"
type ComponentValuesFrom struct {
	// +optional
	ConfigMapKeyRef *ValuesFromKeyRef `json:"configMapKeyRef,omitempty"`
	// +optional
	SecretKeyRef *ValuesFromKeyRef `json:"secretKeyRef,omitempty"`
}

// ComponentKustomize configures a Kustomize post-render overlay for a component.
// Exactly one content source (Files or GitRef) must be set.
// +kubebuilder:validation:XValidation:rule="has(self.files) != has(self.gitRef)",message="set exactly one of files or gitRef"
type ComponentKustomize struct {
	// Dir is the directory holding kustomization.yaml, relative to the embedded
	// overlay tree (for Files) or the git path (for GitRef). Becomes the Fleet
	// HelmOp/Bundle spec.kustomize.dir. Must be a clean relative path: no empty,
	// "." or ".." segments and no leading or trailing slash.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^([^/.][^/]*|\.[^/.][^/]*|\.\.[^/]+)(/([^/.][^/]*|\.[^/.][^/]*|\.\.[^/]+))*$`
	Dir string `json:"dir"`
	// Files is the inline overlay: path -> file content. Embedded verbatim into
	// the rendered bundle's spec.resources.
	// +optional
	Files map[string]string `json:"files,omitempty"`
	// GitRef fetches the overlay from a git-backed Rancher ClusterRepo, then
	// embeds it the same way as Files.
	// +optional
	GitRef *ComponentKustomizeGitRef `json:"gitRef,omitempty"`
}

// ComponentKustomizeGitRef references a directory inside a git-backed ClusterRepo.
type ComponentKustomizeGitRef struct {
	// ChartRepo is a git-backed Rancher ClusterRepo name (resolved via
	// resolveClusterRepo, reusing its git credentials).
	// +kubebuilder:validation:MinLength=1
	ChartRepo string `json:"chartRepo"`
	// Path is the directory within the repo to embed.
	// +kubebuilder:validation:MinLength=1
	Path string `json:"path"`
}

// BlueprintQuestions embeds a Rancher questions.yaml document.
// +kubebuilder:pruning:PreserveUnknownFields
type BlueprintQuestions struct {
	// Questions contains Rancher question definitions, including nested subquestions.
	Questions []map[string]apixv1.JSON `json:"questions"`
	// ExtraFields preserves document metadata not interpreted by the operator.
	// +optional
	ExtraFields map[string]apixv1.JSON `json:"-"`
}

// BlueprintSpec defines the desired state of a Blueprint version.
type BlueprintSpec struct {
	// DisplayName is the human-readable name shared across all versions.
	// +kubebuilder:validation:MinLength=1
	DisplayName string `json:"displayName"`
	// Version is the semver version string of this blueprint.
	// +kubebuilder:validation:Pattern=`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(-[a-zA-Z0-9.-]+)?(\+[a-zA-Z0-9.-]+)?$`
	Version string `json:"version"`
	// Description is an optional human-readable description.
	// +optional
	Description string `json:"description,omitempty"`
	// Icon is an optional partner logo: an https URL or a base64 raster data: URI
	// (png, gif, jpeg, webp). Use a data: URI for air-gapped installs.
	// +optional
	// +kubebuilder:validation:MaxLength=16384
	// +kubebuilder:validation:Pattern=`^(data:image\/(png|gif|jpeg|webp);base64,[A-Za-z0-9+/=]+|https:\/\/[^\s"'<>]+)$`
	Icon string `json:"icon,omitempty"`
	// Source identifies where this blueprint came from: SUSE, Nvidia, Partner
	// (for the partner catalog), Community (for the community catalog), or
	// Custom. It is declared by the blueprint author and not verified by the
	// operator.
	// To leave the source unset, omit the field entirely; the enum does not
	// include the empty string, so setting `source: ""` will fail admission.
	// +optional
	Source BlueprintOrigin `json:"source,omitempty"`
	// Deprecated marks this blueprint version as deprecated.
	// +optional
	Deprecated bool `json:"deprecated,omitempty"`
	// Rollback set to Disabled blocks rolling back from or to this version, for example
	// when its upgrade migrates data that older versions can't read. Empty means Allowed.
	// +optional
	Rollback RollbackPolicy `json:"rollback,omitempty"`
	// Questions presents one shared install/manage form. Each question names
	// its target component (chartName) and a variable path in that chart's values.
	// +optional
	Questions *BlueprintQuestions `json:"questions,omitempty"`
	// Components are the Helm charts included in this blueprint. chartName is unique per blueprint.
	// +kubebuilder:validation:MinItems=1
	// +listType=map
	// +listMapKey=chartName
	Components []BlueprintComponent `json:"components"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=bp
// +kubebuilder:printcolumn:name="Display Name",type=string,JSONPath=`.spec.displayName`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.version`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// Blueprint is the Schema for the blueprints API.
type Blueprint struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +optional
	Spec BlueprintSpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// BlueprintList contains a list of Blueprint.
type BlueprintList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Blueprint `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Blueprint{}, &BlueprintList{})
}
