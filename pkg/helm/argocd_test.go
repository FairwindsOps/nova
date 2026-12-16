// Copyright 2026 FairwindsOps Inc
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package helm

import (
	"context"
	"testing"

	"github.com/fairwindsops/nova/pkg/kube"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	release "helm.sh/helm/v4/pkg/release/v1"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestParseHelmChartLabel(t *testing.T) {
	tests := []struct {
		input   string
		chart   string
		version string
		ok      bool
	}{
		{"cert-manager-v1.12.0", "cert-manager", "v1.12.0", true},
		{"ingress-nginx-4.7.1", "ingress-nginx", "4.7.1", true},
		{"my-chart-1.0.0-alpha.1", "my-chart", "1.0.0-alpha.1", true},
		{"my-chart-1.2.3_build.1", "my-chart", "1.2.3+build.1", true},
		{"app-1.2.3-operator-4.5.6", "app-1.2.3-operator", "4.5.6", true},
		{"my-chart-2.0-1.2", "my-chart-2.0", "1.2", true},
		{"chart-2.0-1.0.0", "chart-2.0", "1.0.0", true},
		{"simple-1.2", "simple", "1.2", true},
		{"no-version-here", "", "", false},
		{"-1.0.0", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			c, v, ok := parseHelmChartLabel(tt.input)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.chart, c)
			assert.Equal(t, tt.version, v)
		})
	}
}

func TestGetArgoCDReleases(t *testing.T) {
	scheme := runtime.NewScheme()
	dynClient := dfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{
			argoAppGVR: "ApplicationList",
		},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind":       "Application",
				"metadata": map[string]any{
					"name":      "cert-manager-app",
					"namespace": "argocd",
				},
				"spec": map[string]any{
					"destination": map[string]any{
						"server":    "https://kubernetes.default.svc",
						"namespace": "cert-manager",
					},
					"source": map[string]any{
						"chart":          "cert-manager",
						"targetRevision": "1.12.*",
						"helm": map[string]any{
							"releaseName": "cert-manager",
						},
					},
				},
				"status": map[string]any{
					"sync": map[string]any{
						"revision": "v1.12.3",
					},
				},
			},
		},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind":       "Application",
				"metadata": map[string]any{
					"name":      "multi-source-app",
					"namespace": "argocd",
				},
				"spec": map[string]any{
					"destination": map[string]any{
						"name":      "in-cluster",
						"namespace": "monitoring",
					},
					// Stale spec.source should be ignored when spec.sources is present.
					"source": map[string]any{
						"chart":          "stale-chart",
						"targetRevision": "0.1.0",
					},
					"sources": []any{
						map[string]any{
							"chart":          "kube-prometheus-stack",
							"targetRevision": "45.7.*",
						},
						map[string]any{
							"repoURL":        "https://github.com/org/values.git",
							"targetRevision": "main",
						},
					},
				},
				"status": map[string]any{
					"sync": map[string]any{
						"revisions": []any{"45.7.1", "abc123"},
					},
				},
			},
		},
		// Remote spoke cluster app should be skipped.
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind":       "Application",
				"metadata": map[string]any{
					"name":      "spoke-cert-manager",
					"namespace": "argocd",
				},
				"spec": map[string]any{
					"destination": map[string]any{
						"server":    "https://spoke-cluster.example.com",
						"namespace": "cert-manager",
					},
					"source": map[string]any{
						"chart":          "cert-manager",
						"targetRevision": "v1.11.0",
					},
				},
			},
		},
		// Unresolved wildcard with no synced revision should be skipped.
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind":       "Application",
				"metadata": map[string]any{
					"name":      "unsynced-wildcard",
					"namespace": "argocd",
				},
				"spec": map[string]any{
					"destination": map[string]any{
						"namespace": "default",
					},
					"source": map[string]any{
						"chart":          "redis",
						"targetRevision": "*",
					},
				},
			},
		},
		// Empty destination.namespace should NOT fall back to "argocd".
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind":       "Application",
				"metadata": map[string]any{
					"name":      "cluster-scoped-app",
					"namespace": "argocd",
				},
				"spec": map[string]any{
					"source": map[string]any{
						"chart":          "kyverno",
						"targetRevision": "3.1.0",
					},
				},
			},
		},
	)

	h := &Helm{Kube: &kube.Connection{DynamicClient: dynClient}}

	all, _, ok := h.getArgoCDReleases(context.Background(), "")
	require.True(t, ok)
	require.Len(t, all, 3)

	filtered, _, ok := h.getArgoCDReleases(context.Background(), "cert-manager")
	require.True(t, ok)
	require.Len(t, filtered, 1)
	assert.Equal(t, "cert-manager", filtered[0].Name)
	assert.Equal(t, "cert-manager", filtered[0].Namespace)
	assert.Equal(t, "cert-manager", filtered[0].Chart.Metadata.Name)
	assert.Equal(t, "v1.12.3", filtered[0].Chart.Metadata.Version)

	argocdNS, _, ok := h.getArgoCDReleases(context.Background(), "argocd")
	require.True(t, ok)
	assert.Empty(t, argocdNS)
}

func TestIsInClusterDestination(t *testing.T) {
	cases := []struct {
		server string
		name   string
		want   bool
	}{
		{"https://kubernetes.default.svc", "", true},
		{"https://kubernetes.default.svc:443", "", true},
		{"https://kubernetes.default.svc.cluster.local:443/", "", true},
		{"", "in-cluster", true},
		{"https://spoke.example.com", "", false},
		{"", "spoke-cluster", false},
	}
	for _, tc := range cases {
		app := unstructured.Unstructured{
			Object: map[string]any{
				"spec": map[string]any{
					"destination": map[string]any{
						"server": tc.server,
						"name":   tc.name,
					},
				},
			},
		}
		assert.Equal(t, tc.want, isInClusterDestination(app), "server=%q name=%q", tc.server, tc.name)
	}
}

func TestGetArgoCDReleasesNamespaceFallbackOnForbidden(t *testing.T) {
	scheme := runtime.NewScheme()
	dynClient := dfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{
			argoAppGVR: "ApplicationList",
		},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind":       "Application",
				"metadata": map[string]any{
					"name":      "team-app",
					"namespace": "team-a",
				},
				"spec": map[string]any{
					"destination": map[string]any{
						"namespace": "team-a",
					},
					"source": map[string]any{
						"chart":          "polaris",
						"targetRevision": "5.8.0",
					},
				},
			},
		},
	)
	dynClient.PrependReactor("list", "applications", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == metav1.NamespaceAll {
			return true, nil, apierrors.NewForbidden(argoAppGVR.GroupResource(), "", nil)
		}
		return false, nil, nil
	})

	h := &Helm{Kube: &kube.Connection{DynamicClient: dynClient}}
	got, _, ok := h.getArgoCDReleases(context.Background(), "team-a")
	require.True(t, ok)
	require.Len(t, got, 1)
	assert.Equal(t, "polaris", got[0].Chart.Metadata.Name)
}

func TestGetAnnotatedReleases(t *testing.T) {
	cs := fake.NewSimpleClientset(
		// Non-ArgoCD workload (e.g. EKS managed addon) should be ignored.
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "coredns",
				Namespace: "kube-system",
				Labels: map[string]string{
					"helm.sh/chart": "coredns-1.50.4",
				},
			},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ingress-nginx-controller",
				Namespace: "ingress-nginx",
				Labels: map[string]string{
					"helm.sh/chart":              "ingress-nginx-4.7.1",
					"app.kubernetes.io/version":  "1.8.1",
					"app.kubernetes.io/instance": "ingress-nginx",
				},
				Annotations: map[string]string{
					"meta.helm.sh/release-name":      "ingress-nginx",
					"meta.helm.sh/release-namespace": "ingress-nginx",
					"argocd.argoproj.io/instance":    "ingress-nginx",
				},
			},
		},
		&appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "datadog-agent",
				Namespace: "datadog",
				Labels: map[string]string{
					"helm.sh/chart":              "datadog-3.30.0",
					"app.kubernetes.io/instance": "datadog-component",
				},
				Annotations: map[string]string{
					"argocd.argoproj.io/instance": "datadog-argo",
				},
			},
		},
		&appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "redis-master",
				Namespace: "cache",
				Labels: map[string]string{
					"helm.sh/chart": "redis-17.11.3",
				},
				Annotations: map[string]string{
					// Apps-in-any-namespace tracking-id format: "<appNamespace>_<appName>:..."
					"argocd.argoproj.io/tracking-id": "team-a_redis-argo:apps/StatefulSet:cache/redis-master",
				},
			},
		},
		// Cross-namespace release annotation should not leak when filtering by "cache".
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "cross-ns-dep",
				Namespace: "cache",
				Labels: map[string]string{
					"helm.sh/chart": "other-1.0.0",
				},
				Annotations: map[string]string{
					"meta.helm.sh/release-name":      "other",
					"meta.helm.sh/release-namespace": "other-ns",
					"argocd.argoproj.io/instance":    "other",
				},
			},
		},
	)

	h := &Helm{Kube: &kube.Connection{Client: cs}}
	got := h.getAnnotatedReleases(context.Background(), "")
	require.Len(t, got, 4)

	byName := make(map[string]*release.Release, len(got))
	for _, a := range got {
		byName[a.rel.Name] = a.rel
	}

	assert.NotContains(t, byName, "coredns")

	require.Contains(t, byName, "ingress-nginx")
	assert.Equal(t, "ingress-nginx", byName["ingress-nginx"].Chart.Metadata.Name)
	assert.Equal(t, "4.7.1", byName["ingress-nginx"].Chart.Metadata.Version)
	assert.Equal(t, "1.8.1", byName["ingress-nginx"].Chart.Metadata.AppVersion)

	// argocd.argoproj.io/instance should win over app.kubernetes.io/instance.
	require.Contains(t, byName, "datadog-argo")
	assert.Equal(t, "datadog", byName["datadog-argo"].Namespace)
	assert.Equal(t, "datadog", byName["datadog-argo"].Chart.Metadata.Name)
	assert.Equal(t, "3.30.0", byName["datadog-argo"].Chart.Metadata.Version)

	// argocd.argoproj.io/tracking-id with namespace prefix should extract app name.
	require.Contains(t, byName, "redis-argo")
	assert.Equal(t, "cache", byName["redis-argo"].Namespace)
	assert.Equal(t, "redis", byName["redis-argo"].Chart.Metadata.Name)
	assert.Equal(t, "17.11.3", byName["redis-argo"].Chart.Metadata.Version)

	cacheOnly := h.getAnnotatedReleases(context.Background(), "cache")
	require.Len(t, cacheOnly, 1)
	assert.Equal(t, "redis-argo", cacheOnly[0].rel.Name)
}

func TestFilterOwnedAnnotatedReleasesDropsSubcharts(t *testing.T) {
	owners := []releaseOwner{
		{name: "kube-prometheus-stack", namespace: "monitoring", isArgoApp: true},
	}
	annotated := []annotatedRelease{
		{
			argoApp: "kube-prometheus-stack",
			rel: &release.Release{
				Name:      "kube-prometheus-stack",
				Namespace: "monitoring",
				Chart: &chart.Chart{
					Metadata: &chart.Metadata{Name: "grafana", Version: "7.3.0"},
				},
			},
		},
		// Custom meta.helm.sh/release-name and cross-namespace workload owned by the same ArgoCD app.
		{
			argoApp: "kube-prometheus-stack",
			rel: &release.Release{
				Name:      "custom-release-name",
				Namespace: "kube-system",
				Chart: &chart.Chart{
					Metadata: &chart.Metadata{Name: "kube-state-metrics", Version: "5.0.0"},
				},
			},
		},
		{
			argoApp: "standalone",
			rel: &release.Release{
				Name:      "standalone",
				Namespace: "monitoring",
				Chart: &chart.Chart{
					Metadata: &chart.Metadata{Name: "polaris", Version: "5.8.0"},
				},
			},
		},
	}

	got := filterOwnedAnnotatedReleases(annotated, owners)
	require.Len(t, got, 1)
	assert.Equal(t, "standalone", got[0].Name)
}

func TestMergeReleasesPriority(t *testing.T) {
	helmSecret := []*release.Release{
		{
			Name:      "cert-manager",
			Namespace: "cert-manager",
			Chart: &chart.Chart{
				Metadata: &chart.Metadata{
					Name:        "cert-manager",
					Version:     "v1.12.0",
					Description: "from-helm-secret",
				},
			},
		},
	}
	argo := []*release.Release{
		{
			Name:      "cert-manager",
			Namespace: "cert-manager",
			Chart: &chart.Chart{
				Metadata: &chart.Metadata{
					Name:    "cert-manager",
					Version: "v1.12.0",
				},
			},
		},
		{
			Name:      "polaris",
			Namespace: "polaris",
			Chart: &chart.Chart{
				Metadata: &chart.Metadata{
					Name:    "polaris",
					Version: "5.8.0",
				},
			},
		},
	}
	annotated := []*release.Release{
		{
			Name:      "polaris",
			Namespace: "polaris",
			Chart: &chart.Chart{
				Metadata: &chart.Metadata{
					Name:    "polaris",
					Version: "5.7.0",
				},
			},
		},
		{
			Name:      "goldilocks",
			Namespace: "goldilocks",
			Chart: &chart.Chart{
				Metadata: &chart.Metadata{
					Name:    "goldilocks",
					Version: "6.5.0",
				},
			},
		},
	}

	merged := mergeReleases(helmSecret, argo, annotated)
	require.Len(t, merged, 3)
	assert.Equal(t, "from-helm-secret", merged[0].Chart.Metadata.Description)
	assert.Equal(t, "5.8.0", merged[1].Chart.Metadata.Version)
	assert.Equal(t, "6.5.0", merged[2].Chart.Metadata.Version)
}

func TestGetHelmReleasesForbiddenSecretsFallsBackToArgo(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("list", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", nil)
	})

	scheme := runtime.NewScheme()
	dynClient := dfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{argoAppGVR: "ApplicationList"},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind":       "Application",
				"metadata":   map[string]any{"name": "cert-manager", "namespace": "argocd"},
				"spec": map[string]any{
					"destination": map[string]any{"namespace": "cert-manager"},
					"source":      map[string]any{"chart": "cert-manager", "targetRevision": "v1.12.0"},
				},
			},
		},
	)

	h := &Helm{Kube: &kube.Connection{Client: cs, DynamicClient: dynClient}}
	got, err := h.GetHelmReleases("", nil, nil)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "cert-manager", got[0].Chart.Metadata.Name)
}

func TestArgoCDReleaseMatchesCustomRepoAndArtifactHub(t *testing.T) {
	argoRel := &release.Release{
		Name:      "cert-manager",
		Namespace: "cert-manager",
		Chart: &chart.Chart{
			Metadata: &chart.Metadata{
				Name:    "cert-manager",
				Version: "1.12.0",
			},
		},
	}

	repo := &Repo{
		URL: "https://charts.jetstack.io",
		Charts: &ChartReleases{
			Entries: map[string][]ChartRelease{
				"cert-manager": {
					{Name: "cert-manager", Version: "1.12.0", Home: "https://cert-manager.io", Description: "A Helm chart for cert-manager"},
					{Name: "cert-manager", Version: "1.14.0", Home: "https://cert-manager.io", Description: "A Helm chart for cert-manager"},
				},
			},
		},
	}

	h := &Helm{}
	customOut := h.GetHelmReleasesVersion([]*Repo{repo}, []*release.Release{argoRel})
	require.Len(t, customOut, 1)
	assert.Equal(t, "1.14.0", customOut[0].Latest.Version)
	assert.True(t, customOut[0].IsOld)

	// ArtifactHub: empty Home/Description on argoRel must not award points to an empty-metadata package.
	emptyMetaPkg := ArtifactHubHelmPackage{
		Name:       "cert-manager",
		Version:    "1.12.0",
		Repository: ArtifactHubRepository{Name: "random-empty"},
	}
	realPkg := ArtifactHubHelmPackage{
		Name:              "cert-manager",
		Version:           "1.14.0",
		HomeURL:           "https://cert-manager.io",
		Description:       "A Helm chart for cert-manager",
		AvailableVersions: []AvailableVersion{{Version: "1.12.0"}, {Version: "1.14.0"}},
		Repository:        ArtifactHubRepository{Name: "cert-manager", VerifiedPublisher: true},
	}
	ahOut := FindBestArtifactHubMatch(argoRel, []ArtifactHubHelmPackage{emptyMetaPkg, realPkg})
	require.NotNil(t, ahOut)
	assert.Equal(t, "1.14.0", ahOut.Latest.Version)
	assert.True(t, ahOut.IsOld)
}

func TestGetHelmReleasesArgoUmbrellaAndCustomReleaseName(t *testing.T) {
	cs := fake.NewSimpleClientset(
		// Subchart workload of ArgoCD-deployed umbrella chart "insights-agent".
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "insights-admission",
				Namespace: "insights-agent",
				Labels: map[string]string{
					"helm.sh/chart": "insights-admission-2.2.0",
				},
				Annotations: map[string]string{
					"argocd.argoproj.io/tracking-id": "insights-agent:apps/Deployment:insights-agent/insights-admission",
				},
			},
		},
		// Workload of ArgoCD app "cert-manager-app" whose helm.releaseName is "cert-manager".
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "cert-manager",
				Namespace: "cert-manager",
				Labels: map[string]string{
					"helm.sh/chart": "cert-manager-v1.12.0",
				},
				Annotations: map[string]string{
					"argocd.argoproj.io/tracking-id": "cert-manager-app:apps/Deployment:cert-manager/cert-manager",
				},
			},
		},
	)

	scheme := runtime.NewScheme()
	dynClient := dfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{argoAppGVR: "ApplicationList"},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind":       "Application",
				"metadata":   map[string]any{"name": "insights-agent", "namespace": "argocd"},
				"spec": map[string]any{
					"destination": map[string]any{"server": "https://kubernetes.default.svc", "namespace": "insights-agent"},
					"source":      map[string]any{"chart": "insights-agent", "targetRevision": "2.15.0"},
				},
			},
		},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind":       "Application",
				"metadata":   map[string]any{"name": "cert-manager-app", "namespace": "argocd"},
				"spec": map[string]any{
					"destination": map[string]any{"server": "https://kubernetes.default.svc", "namespace": "cert-manager"},
					"source": map[string]any{
						"chart":          "cert-manager",
						"targetRevision": "v1.12.0",
						"helm":           map[string]any{"releaseName": "cert-manager"},
					},
				},
			},
		},
	)

	h := &Helm{Kube: &kube.Connection{Client: cs, DynamicClient: dynClient}}
	got, err := h.GetHelmReleases("", nil, nil)
	require.NoError(t, err)
	require.Len(t, got, 2)

	names := []string{got[0].Name, got[1].Name}
	assert.ElementsMatch(t, []string{"insights-agent", "cert-manager"}, names)
}

func TestGetHelmReleasesAllForbiddenReturnsError(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("list", "*", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), "", nil)
	})

	scheme := runtime.NewScheme()
	dynClient := dfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{argoAppGVR: "ApplicationList"},
	)
	dynClient.PrependReactor("list", "applications", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(argoAppGVR.GroupResource(), "", nil)
	})

	h := &Helm{Kube: &kube.Connection{Client: cs, DynamicClient: dynClient}}
	_, err := h.GetHelmReleases("", nil, nil)
	require.Error(t, err)
	assert.True(t, apierrors.IsForbidden(err))
}

func TestGetHelmReleasesForbiddenSecretsNonArgoClusterReturnsError(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("list", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", nil)
	})

	scheme := runtime.NewScheme()
	dynClient := dfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{argoAppGVR: "ApplicationList"},
	)
	dynClient.PrependReactor("list", "applications", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(argoAppGVR.GroupResource(), "")
	})

	h := &Helm{Kube: &kube.Connection{Client: cs, DynamicClient: dynClient}}
	_, err := h.GetHelmReleases("", nil, nil)
	require.Error(t, err)
	assert.True(t, apierrors.IsForbidden(err))
}

func TestArgoCDRepoURLAndVPrefixMatching(t *testing.T) {
	argoRel := &release.Release{
		Name:      "redis",
		Namespace: "cache",
		Chart: &chart.Chart{
			Metadata: &chart.Metadata{
				Name:        "redis",
				Version:     "v17.11.3",
				Annotations: map[string]string{argoRepoURLAnnotation: "https://dandydeveloper.github.io/charts"},
			},
		},
	}

	// ArtifactHub: repoURL match must beat bitnami (preferred + verified + official + stars + matching version).
	bitnamiPkg := ArtifactHubHelmPackage{
		Name:              "redis",
		Version:           "19.0.0",
		Stars:             50,
		Official:          true,
		AvailableVersions: []AvailableVersion{{Version: "17.11.3"}, {Version: "19.0.0"}},
		Repository:        ArtifactHubRepository{Name: "bitnami", URL: "https://charts.bitnami.com/bitnami", VerifiedPublisher: true, Official: true},
	}
	dandyPkg := ArtifactHubHelmPackage{
		Name:              "redis",
		Version:           "17.12.0",
		AvailableVersions: []AvailableVersion{{Version: "17.12.0"}},
		Repository:        ArtifactHubRepository{Name: "dandydeveloper", URL: "https://dandydeveloper.github.io/charts/"},
	}
	ahOut := FindBestArtifactHubMatch(argoRel, []ArtifactHubHelmPackage{bitnamiPkg, dandyPkg})
	require.NotNil(t, ahOut)
	assert.Equal(t, "17.12.0", ahOut.Latest.Version)

	// OCI repoURL matching: ArgoCD omits "oci://" while ArtifactHub includes "oci://" and "/<chart>".
	ociRel := &release.Release{
		Name:      "redis",
		Namespace: "cache",
		Chart: &chart.Chart{
			Metadata: &chart.Metadata{
				Name:        "redis",
				Version:     "18.0.0",
				Annotations: map[string]string{argoRepoURLAnnotation: "registry-1.docker.io/bitnamicharts"},
			},
		},
	}
	ociPkg := ArtifactHubHelmPackage{
		Name:       "redis",
		Version:    "18.5.0",
		Repository: ArtifactHubRepository{Name: "bitnami-oci", URL: "oci://registry-1.docker.io/bitnamicharts/redis"},
	}
	ociOut := FindBestArtifactHubMatch(ociRel, []ArtifactHubHelmPackage{dandyPkg, ociPkg})
	require.NotNil(t, ociOut)
	assert.Equal(t, "18.5.0", ociOut.Latest.Version)

	// Custom repo: v-prefix mismatch and repoURL preference (with mirror fallback when no repoURL matches).
	wrongRepo := &Repo{
		URL: "https://charts.bitnami.com/bitnami",
		Charts: &ChartReleases{
			Entries: map[string][]ChartRelease{
				"redis": {{Name: "redis", Version: "17.11.3"}, {Name: "redis", Version: "19.0.0"}},
			},
		},
	}
	rightRepo := &Repo{
		URL: "https://dandydeveloper.github.io/charts/",
		Charts: &ChartReleases{
			Entries: map[string][]ChartRelease{
				"redis": {{Name: "redis", Version: "17.11.3"}, {Name: "redis", Version: "17.12.0"}},
			},
		},
	}
	h := &Helm{}
	customOut := h.GetHelmReleasesVersion([]*Repo{wrongRepo, rightRepo}, []*release.Release{argoRel})
	require.Len(t, customOut, 1)
	assert.Equal(t, "17.12.0", customOut[0].Latest.Version)

	mirrorRepo := &Repo{
		URL: "https://mirror.internal/charts",
		Charts: &ChartReleases{
			Entries: map[string][]ChartRelease{
				"redis": {{Name: "redis", Version: "17.11.3"}, {Name: "redis", Version: "17.13.0"}},
			},
		},
	}
	mirrorOut := h.GetHelmReleasesVersion([]*Repo{mirrorRepo}, []*release.Release{argoRel})
	require.Len(t, mirrorOut, 1)
	assert.Equal(t, "17.13.0", mirrorOut[0].Latest.Version)
}

func TestGetHelmReleasesNamespaceFilterSuppressesCrossNSArgoSubchart(t *testing.T) {
	cs := fake.NewSimpleClientset(
		&appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "node-exporter",
				Namespace: "kube-system",
				Labels: map[string]string{
					"helm.sh/chart": "prometheus-node-exporter-4.14.0",
				},
				Annotations: map[string]string{
					"argocd.argoproj.io/tracking-id": "kube-prometheus-stack:apps/DaemonSet:kube-system/node-exporter",
				},
			},
		},
	)
	scheme := runtime.NewScheme()
	dynClient := dfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{argoAppGVR: "ApplicationList"},
		&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind":       "Application",
				"metadata":   map[string]any{"name": "kube-prometheus-stack", "namespace": "argocd"},
				"spec": map[string]any{
					"destination": map[string]any{"server": "https://kubernetes.default.svc", "namespace": "monitoring"},
					"source":      map[string]any{"chart": "kube-prometheus-stack", "targetRevision": "45.7.1"},
				},
			},
		},
	)

	h := &Helm{Kube: &kube.Connection{Client: cs, DynamicClient: dynClient}}
	got, err := h.GetHelmReleases("kube-system", nil, nil)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestFilterOwnedAnnotatedReleasesAppsInAnyNamespaceNoCollision(t *testing.T) {
	owners := []releaseOwner{
		{name: "redis", namespace: "team-a", appNamespace: "team-a", isArgoApp: true},
	}
	annotated := []annotatedRelease{
		{
			argoApp:   "redis",
			argoAppNS: "team-a",
			rel: &release.Release{
				Name:      "redis",
				Namespace: "team-a",
				Chart:     &chart.Chart{Metadata: &chart.Metadata{Name: "redis-sub", Version: "1.0.0"}},
			},
		},
		{
			argoApp:   "redis",
			argoAppNS: "team-b",
			rel: &release.Release{
				Name:      "redis",
				Namespace: "team-b",
				Chart:     &chart.Chart{Metadata: &chart.Metadata{Name: "redis", Version: "17.11.3"}},
			},
		},
	}

	got := filterOwnedAnnotatedReleases(annotated, owners)
	require.Len(t, got, 1)
	assert.Equal(t, "team-b", got[0].Namespace)
}

func TestIsConcreteVersionPrereleaseAndBuild(t *testing.T) {
	assert.True(t, isConcreteVersion("1.0.0-rc.1+build.1"))
	assert.True(t, isConcreteVersion("v1.28.0-rke2r1+1"))
	assert.False(t, isConcreteVersion("1.12.*"))
	assert.False(t, isConcreteVersion("main"))
}

func TestReleasesFromArgoAppMismatchedSyncedRevisionsFallsBack(t *testing.T) {
	app := unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       "Application",
			"metadata":   map[string]any{"name": "multi", "namespace": "argocd"},
			"spec": map[string]any{
				"destination": map[string]any{"namespace": "default"},
				"sources": []any{
					map[string]any{"chart": "chart-a", "targetRevision": "1.0.0"},
					map[string]any{"chart": "chart-b", "targetRevision": "2.0.0"},
				},
			},
			"status": map[string]any{
				"sync": map[string]any{
					// Stale revisions slice length != len(sources)
					"revisions": []any{"9.9.9"},
				},
			},
		},
	}
	rels, _ := releasesFromArgoApp(app, "")
	require.Len(t, rels, 2)
	assert.Equal(t, "1.0.0", rels[0].Chart.Metadata.Version)
	assert.Equal(t, "2.0.0", rels[1].Chart.Metadata.Version)
}

func TestReleasesFromArgoAppSkipsTerminating(t *testing.T) {
	app := unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       "Application",
			"metadata": map[string]any{
				"name":              "deleting-app",
				"namespace":         "argocd",
				"deletionTimestamp": "2026-12-11T00:00:00Z",
			},
			"spec": map[string]any{
				"destination": map[string]any{"namespace": "default"},
				"source":      map[string]any{"chart": "redis", "targetRevision": "17.11.3"},
			},
		},
	}
	rels, owners := releasesFromArgoApp(app, "")
	assert.Empty(t, rels)
	assert.Empty(t, owners)
}

func TestFindBestArtifactHubMatchDeterministicTieBreak(t *testing.T) {
	rel := &release.Release{
		Name:      "my-chart",
		Namespace: "default",
		Chart: &chart.Chart{
			Metadata: &chart.Metadata{Name: "my-chart", Version: "1.0.0"},
		},
	}

	t.Run("higher stars breaks tie", func(t *testing.T) {
		pkgs := []ArtifactHubHelmPackage{
			{
				Name:              "my-chart",
				Version:           "1.1.0",
				Stars:             2,
				AvailableVersions: []AvailableVersion{{Version: "1.0.0"}, {Version: "1.1.0"}},
				Repository:        ArtifactHubRepository{Name: "repo-a", VerifiedPublisher: true},
			},
			{
				Name:              "my-chart",
				Version:           "1.2.0",
				Stars:             5,
				AvailableVersions: []AvailableVersion{{Version: "1.0.0"}, {Version: "1.2.0"}},
				Repository:        ArtifactHubRepository{Name: "repo-b", VerifiedPublisher: true},
			},
		}
		for range 20 {
			out := FindBestArtifactHubMatch(rel, pkgs)
			require.NotNil(t, out)
			assert.Equal(t, "1.2.0", out.Latest.Version)
		}
	})

	t.Run("tied high stars breaks by available versions then repo name", func(t *testing.T) {
		pkgs := []ArtifactHubHelmPackage{
			{
				Name:              "my-chart",
				Version:           "1.1.0",
				Stars:             15,
				AvailableVersions: []AvailableVersion{{Version: "1.0.0"}},
				Repository:        ArtifactHubRepository{Name: "repo-a", VerifiedPublisher: true},
			},
			{
				Name:              "my-chart",
				Version:           "1.2.0",
				Stars:             15,
				AvailableVersions: []AvailableVersion{{Version: "1.0.0"}, {Version: "1.2.0"}},
				Repository:        ArtifactHubRepository{Name: "repo-z", VerifiedPublisher: true},
			},
			{
				Name:              "my-chart",
				Version:           "1.3.0",
				Stars:             15,
				AvailableVersions: []AvailableVersion{{Version: "1.0.0"}, {Version: "1.3.0"}},
				Repository:        ArtifactHubRepository{Name: "repo-b", VerifiedPublisher: true},
			},
		}
		for range 20 {
			out := FindBestArtifactHubMatch(rel, pkgs)
			require.NotNil(t, out)
			assert.Equal(t, "1.3.0", out.Latest.Version)
		}
	})

	t.Run("metadata-less release does not match unrelated package on repo flags alone", func(t *testing.T) {
		trivyRel := &release.Release{
			Name:      "insights-agent",
			Namespace: "insights-agent",
			Chart: &chart.Chart{
				Metadata: &chart.Metadata{Name: "trivy-server", Version: "0.28.2"},
			},
		}
		unrelated := []ArtifactHubHelmPackage{
			{
				Name:              "trivy-server",
				Version:           "0.1.0",
				Stars:             20,
				AvailableVersions: []AvailableVersion{{Version: "0.1.0"}},
				Repository:        ArtifactHubRepository{Name: "some-repo", VerifiedPublisher: true, Official: true},
			},
		}
		out := FindBestArtifactHubMatch(trivyRel, unrelated)
		require.NotNil(t, out)
		assert.Empty(t, out.Latest.Version)
		assert.False(t, out.IsOld)
	})
}
