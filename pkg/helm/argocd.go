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
	"regexp"
	"strings"

	chart "helm.sh/helm/v4/pkg/chart/v2"
	release "helm.sh/helm/v4/pkg/release/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/klog/v2"
)

var (
	argoAppGVR = schema.GroupVersionResource{
		Group:    "argoproj.io",
		Version:  "v1alpha1",
		Resource: "applications",
	}
	semver3Re = regexp.MustCompile(`^v?\d+\.\d+\.\d+(?:[-+][0-9A-Za-z._-]+)?$`)
	semver2Re = regexp.MustCompile(`^v?\d+\.\d+(?:[-+][0-9A-Za-z._-]+)?$`)
)

// getArgoCDReleases discovers Helm charts deployed via ArgoCD Application CRDs.
func (h *Helm) getArgoCDReleases(ctx context.Context, namespace string) []*release.Release {
	if h.Kube == nil || h.Kube.DynamicClient == nil {
		return nil
	}
	appList, err := h.Kube.DynamicClient.Resource(argoAppGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) || meta.IsNoMatchError(err) {
			klog.V(3).Infof("skipping ArgoCD Application discovery: %v", err)
			return nil
		}
		klog.V(3).Infof("error listing ArgoCD Applications: %v", err)
		return nil
	}

	var releases []*release.Release
	for _, item := range appList.Items {
		releases = append(releases, releasesFromArgoApp(item, namespace)...)
	}
	return releases
}

func releasesFromArgoApp(app unstructured.Unstructured, filterNamespace string) []*release.Release {
	destNamespace, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "namespace")
	if destNamespace == "" {
		destNamespace = app.GetNamespace()
	}
	if filterNamespace != "" && destNamespace != filterNamespace {
		return nil
	}

	var sources []map[string]any
	if src, found, _ := unstructured.NestedMap(app.Object, "spec", "source"); found && src != nil {
		sources = append(sources, src)
	}
	if multiSrc, found, _ := unstructured.NestedSlice(app.Object, "spec", "sources"); found {
		for _, s := range multiSrc {
			if m, ok := s.(map[string]any); ok {
				sources = append(sources, m)
			}
		}
	}

	var releases []*release.Release
	for _, src := range sources {
		chartName, _, _ := unstructured.NestedString(src, "chart")
		chartVersion, _, _ := unstructured.NestedString(src, "targetRevision")
		if chartName == "" || chartVersion == "" {
			continue
		}
		releaseName, _, _ := unstructured.NestedString(src, "helm", "releaseName")
		if releaseName == "" {
			releaseName = app.GetName()
		}
		releases = append(releases, &release.Release{
			Name:      releaseName,
			Namespace: destNamespace,
			Chart: &chart.Chart{
				Metadata: &chart.Metadata{
					Name:    chartName,
					Version: chartVersion,
				},
			},
		})
	}
	return releases
}

// getAnnotatedReleases discovers Helm charts from workload labels/annotations
// (e.g. helm.sh/chart, meta.helm.sh/release-name, argocd.argoproj.io/instance).
func (h *Helm) getAnnotatedReleases(ctx context.Context, namespace string) []*release.Release {
	if h.Kube == nil || h.Kube.Client == nil {
		return nil
	}
	var releases []*release.Release
	collect := func(obj metav1.Object) {
		if r := releaseFromObjectMeta(obj); r != nil {
			releases = append(releases, r)
		}
	}

	if list, err := h.Kube.Client.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{}); err == nil {
		for i := range list.Items {
			collect(&list.Items[i])
		}
	} else {
		klog.V(3).Infof("error listing deployments for helm annotations: %v", err)
	}
	if list, err := h.Kube.Client.AppsV1().DaemonSets(namespace).List(ctx, metav1.ListOptions{}); err == nil {
		for i := range list.Items {
			collect(&list.Items[i])
		}
	} else {
		klog.V(3).Infof("error listing daemonsets for helm annotations: %v", err)
	}
	if list, err := h.Kube.Client.AppsV1().StatefulSets(namespace).List(ctx, metav1.ListOptions{}); err == nil {
		for i := range list.Items {
			collect(&list.Items[i])
		}
	} else {
		klog.V(3).Infof("error listing statefulsets for helm annotations: %v", err)
	}

	return releases
}

func releaseFromObjectMeta(obj metav1.Object) *release.Release {
	labels := obj.GetLabels()
	annotations := obj.GetAnnotations()

	chartLabel := labels["helm.sh/chart"]
	if chartLabel == "" {
		chartLabel = annotations["helm.sh/chart"]
	}
	if chartLabel == "" {
		return nil
	}
	chartName, chartVersion, ok := parseHelmChartLabel(chartLabel)
	if !ok {
		return nil
	}

	releaseName := firstNonEmpty(
		annotations["meta.helm.sh/release-name"],
		labels["app.kubernetes.io/instance"],
		annotations["argocd.argoproj.io/instance"],
		labels["argocd.argoproj.io/instance"],
		chartName,
	)
	releaseNamespace := firstNonEmpty(
		annotations["meta.helm.sh/release-namespace"],
		obj.GetNamespace(),
	)

	return &release.Release{
		Name:      releaseName,
		Namespace: releaseNamespace,
		Chart: &chart.Chart{
			Metadata: &chart.Metadata{
				Name:       chartName,
				Version:    chartVersion,
				AppVersion: labels["app.kubernetes.io/version"],
			},
		},
	}
}

// parseHelmChartLabel splits a helm.sh/chart value like "cert-manager-v1.12.0"
// into ("cert-manager", "v1.12.0", true).
func parseHelmChartLabel(val string) (string, string, bool) {
	for _, re := range []*regexp.Regexp{semver3Re, semver2Re} {
		for i := 0; i < len(val); i++ {
			if val[i] == '-' && i > 0 && i+1 < len(val) {
				ver := val[i+1:]
				if re.MatchString(ver) {
					return val[:i], ver, true
				}
			}
		}
	}
	return "", "", false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// mergeReleases combines release slices in priority order, keeping the first
// occurrence for each (releaseName, chartName, namespace) key.
func mergeReleases(groups ...[]*release.Release) []*release.Release {
	type key struct{ name, chart, namespace string }
	seen := make(map[key]struct{})
	var merged []*release.Release
	for _, group := range groups {
		for _, r := range group {
			if r == nil || r.Chart == nil || r.Chart.Metadata == nil {
				continue
			}
			k := key{r.Name, r.Chart.Metadata.Name, r.Namespace}
			if _, exists := seen[k]; exists {
				continue
			}
			seen[k] = struct{}{}
			merged = append(merged, r)
		}
	}
	return merged
}
