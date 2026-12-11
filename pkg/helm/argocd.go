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

const argoInClusterServer = "https://kubernetes.default.svc"

var (
	argoAppGVR = schema.GroupVersionResource{
		Group:    "argoproj.io",
		Version:  "v1alpha1",
		Resource: "applications",
	}
	semver3Re = regexp.MustCompile(`^v?\d+\.\d+\.\d+(?:[-+_][0-9A-Za-z._-]+)?$`)
	semver2Re = regexp.MustCompile(`^v?\d+\.\d+(?:[-+_][0-9A-Za-z._-]+)?$`)
)

// getArgoCDReleases discovers Helm charts deployed via ArgoCD Application CRDs.
func (h *Helm) getArgoCDReleases(ctx context.Context, namespace string) []*release.Release {
	if h.Kube == nil || h.Kube.DynamicClient == nil {
		return nil
	}
	appList, err := h.Kube.DynamicClient.Resource(argoAppGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil && apierrors.IsForbidden(err) && namespace != "" {
		appList, err = h.Kube.DynamicClient.Resource(argoAppGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
	}
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			klog.V(3).Infof("skipping ArgoCD Application discovery: %v", err)
			return nil
		}
		if apierrors.IsForbidden(err) {
			klog.V(2).Infof("skipping ArgoCD Application discovery (forbidden): %v", err)
			return nil
		}
		klog.Warningf("error listing ArgoCD Applications: %v", err)
		return nil
	}

	var releases []*release.Release
	for _, item := range appList.Items {
		releases = append(releases, releasesFromArgoApp(item, namespace)...)
	}
	return releases
}

func isInClusterDestination(app unstructured.Unstructured) bool {
	server, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "server")
	name, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "name")
	server = strings.TrimRight(strings.TrimSpace(server), "/")
	name = strings.TrimSpace(name)

	if server == "" && name == "" {
		return true
	}
	if server != "" {
		return server == argoInClusterServer
	}
	return name == "in-cluster"
}

func releasesFromArgoApp(app unstructured.Unstructured, filterNamespace string) []*release.Release {
	if !isInClusterDestination(app) {
		return nil
	}
	destNamespace, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "namespace")
	if filterNamespace != "" && destNamespace != filterNamespace {
		return nil
	}

	// ArgoCD ignores spec.source when spec.sources is non-empty.
	var sources []map[string]any
	var syncedRevisions []string
	if multiSrc, found, _ := unstructured.NestedSlice(app.Object, "spec", "sources"); found && len(multiSrc) > 0 {
		for _, s := range multiSrc {
			if m, ok := s.(map[string]any); ok {
				sources = append(sources, m)
			}
		}
		syncedRevisions, _, _ = unstructured.NestedStringSlice(app.Object, "status", "sync", "revisions")
	} else if src, found, _ := unstructured.NestedMap(app.Object, "spec", "source"); found && src != nil {
		sources = append(sources, src)
		if rev, _, _ := unstructured.NestedString(app.Object, "status", "sync", "revision"); rev != "" {
			syncedRevisions = []string{rev}
		}
	}

	var releases []*release.Release
	for i, src := range sources {
		chartName, _, _ := unstructured.NestedString(src, "chart")
		if chartName == "" {
			continue
		}
		var chartVersion string
		if i < len(syncedRevisions) && isConcreteVersion(syncedRevisions[i]) {
			chartVersion = syncedRevisions[i]
		} else {
			targetRev, _, _ := unstructured.NestedString(src, "targetRevision")
			if isConcreteVersion(targetRev) {
				chartVersion = targetRev
			}
		}
		if chartVersion == "" {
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

func isConcreteVersion(v string) bool {
	return semver3Re.MatchString(v) || semver2Re.MatchString(v)
}

// getAnnotatedReleases discovers Helm charts from workload labels/annotations
// (e.g. helm.sh/chart, meta.helm.sh/release-name, argocd.argoproj.io/instance).
func (h *Helm) getAnnotatedReleases(ctx context.Context, namespace string) []*release.Release {
	if h.Kube == nil || h.Kube.Client == nil {
		return nil
	}
	var releases []*release.Release
	collect := func(obj metav1.Object) {
		r := releaseFromObjectMeta(obj)
		if r == nil {
			return
		}
		if namespace != "" && r.Namespace != namespace {
			return
		}
		releases = append(releases, r)
	}
	logListErr := func(kind string, err error) {
		if apierrors.IsForbidden(err) {
			klog.V(2).Infof("skipping %s for helm annotations (forbidden): %v", kind, err)
			return
		}
		klog.Warningf("error listing %s for helm annotations: %v", kind, err)
	}

	if list, err := h.Kube.Client.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{}); err == nil {
		for i := range list.Items {
			collect(&list.Items[i])
		}
	} else {
		logListErr("deployments", err)
	}
	if list, err := h.Kube.Client.AppsV1().DaemonSets(namespace).List(ctx, metav1.ListOptions{}); err == nil {
		for i := range list.Items {
			collect(&list.Items[i])
		}
	} else {
		logListErr("daemonsets", err)
	}
	if list, err := h.Kube.Client.AppsV1().StatefulSets(namespace).List(ctx, metav1.ListOptions{}); err == nil {
		for i := range list.Items {
			collect(&list.Items[i])
		}
	} else {
		logListErr("statefulsets", err)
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
		argoTrackingAppName(annotations["argocd.argoproj.io/tracking-id"]),
		annotations["argocd.argoproj.io/instance"],
		labels["argocd.argoproj.io/instance"],
		labels["app.kubernetes.io/instance"],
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

func argoTrackingAppName(trackingID string) string {
	app, _, ok := strings.Cut(trackingID, ":")
	if !ok {
		return ""
	}
	return strings.TrimSpace(app)
}

// filterOwnedAnnotatedReleases drops annotated releases whose (releaseName, namespace)
// already belongs to a Helm secret release, preventing umbrella subchart workloads
// (e.g. grafana inside kube-prometheus-stack) from appearing as separate releases.
func filterOwnedAnnotatedReleases(annotated, helmReleases []*release.Release) []*release.Release {
	if len(helmReleases) == 0 || len(annotated) == 0 {
		return annotated
	}
	type ownerKey struct{ name, namespace string }
	owned := make(map[ownerKey]struct{}, len(helmReleases))
	for _, r := range helmReleases {
		if r == nil {
			continue
		}
		owned[ownerKey{r.Name, r.Namespace}] = struct{}{}
	}
	filtered := make([]*release.Release, 0, len(annotated))
	for _, r := range annotated {
		if r == nil {
			continue
		}
		if _, exists := owned[ownerKey{r.Name, r.Namespace}]; exists {
			continue
		}
		filtered = append(filtered, r)
	}
	return filtered
}

// parseHelmChartLabel splits a helm.sh/chart value like "cert-manager-v1.12.0"
// into ("cert-manager", "v1.12.0", true). Scans right-to-left so version-like
// segments inside the chart name (e.g. "app-1.2.3-operator-4.5.6") are not
// misparsed as the chart version.
func parseHelmChartLabel(val string) (string, string, bool) {
	for _, re := range []*regexp.Regexp{semver3Re, semver2Re} {
		for i := len(val) - 1; i > 0; i-- {
			if val[i] == '-' && i+1 < len(val) {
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
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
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
