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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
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
						"namespace": "cert-manager",
					},
					"source": map[string]any{
						"chart":          "cert-manager",
						"targetRevision": "v1.12.0",
						"helm": map[string]any{
							"releaseName": "cert-manager",
						},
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
						"namespace": "monitoring",
					},
					"sources": []any{
						map[string]any{
							"chart":          "kube-prometheus-stack",
							"targetRevision": "45.7.1",
						},
						map[string]any{
							"repoURL":        "https://github.com/org/values.git",
							"targetRevision": "main",
						},
					},
				},
			},
		},
	)

	h := &Helm{Kube: &kube.Connection{DynamicClient: dynClient}}

	all := h.getArgoCDReleases(context.Background(), "")
	require.Len(t, all, 2)

	filtered := h.getArgoCDReleases(context.Background(), "cert-manager")
	require.Len(t, filtered, 1)
	assert.Equal(t, "cert-manager", filtered[0].Name)
	assert.Equal(t, "cert-manager", filtered[0].Namespace)
	assert.Equal(t, "cert-manager", filtered[0].Chart.Metadata.Name)
	assert.Equal(t, "v1.12.0", filtered[0].Chart.Metadata.Version)
}

func TestGetAnnotatedReleases(t *testing.T) {
	cs := fake.NewSimpleClientset(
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
				},
			},
		},
		&appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "datadog-agent",
				Namespace: "datadog",
				Annotations: map[string]string{
					"helm.sh/chart":               "datadog-3.30.0",
					"argocd.argoproj.io/instance": "datadog-argo",
				},
			},
		},
	)

	h := &Helm{Kube: &kube.Connection{Client: cs}}
	got := h.getAnnotatedReleases(context.Background(), "")
	require.Len(t, got, 2)

	assert.Equal(t, "ingress-nginx", got[0].Name)
	assert.Equal(t, "ingress-nginx", got[0].Chart.Metadata.Name)
	assert.Equal(t, "4.7.1", got[0].Chart.Metadata.Version)
	assert.Equal(t, "1.8.1", got[0].Chart.Metadata.AppVersion)

	assert.Equal(t, "datadog-argo", got[1].Name)
	assert.Equal(t, "datadog", got[1].Namespace)
	assert.Equal(t, "datadog", got[1].Chart.Metadata.Name)
	assert.Equal(t, "3.30.0", got[1].Chart.Metadata.Version)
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
