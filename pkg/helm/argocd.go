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
	semver3Re      = regexp.MustCompile(`^v?\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?$`)
	semver2Re      = regexp.MustCompile(`^v?\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?$`)
	labelSemver3Re = regexp.MustCompile(`^v?\d+\.\d+\.\d+(?:[-+_][0-9A-Za-z._-]+)?$`)
	labelSemver2Re = regexp.MustCompile(`^v?\d+\.\d+(?:[-+_][0-9A-Za-z._-]+)?$`)
)

type releaseOwner struct {
	name      string
	namespace string
}

// getArgoCDReleases discovers Helm charts deployed via ArgoCD Application CRDs.
// It also returns the set of (ownerName, namespace) keys owned by those Applications
// (including both helm.releaseName and Application metadata.name) and whether the
// API list succeeded.
func (h *Helm) getArgoCDReleases(ctx context.Context, namespace string) ([]*release.Release, []releaseOwner, bool) {
	if h.Kube == nil || h.Kube.DynamicClient == nil {
		return nil, nil, false
	}
	appList, err := h.Kube.DynamicClient.Resource(argoAppGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil && apierrors.IsForbidden(err) && namespace != "" {
		appList, err = h.Kube.DynamicClient.Resource(argoAppGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
	}
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			klog.V(3).Infof("skipping ArgoCD Application discovery: %v", err)
			return nil, nil, false
		}
		if apierrors.IsForbidden(err) {
			klog.V(2).Infof("skipping ArgoCD Application discovery (forbidden): %v", err)
			return nil, nil, false
		}
		klog.Warningf("error listing ArgoCD Applications: %v", err)
		return nil, nil, false
	}

	var releases []*release.Release
	var owners []releaseOwner
	for _, item := range appList.Items {
		rels, appOwners := releasesFromArgoApp(item, namespace)
		releases = append(releases, rels...)
		owners = append(owners, appOwners...)
	}
	return releases, owners, true
}

func isInClusterDestination(app unstructured.Unstructured) bool {
	server, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "server")
	name, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "name")
	server = strings.ToLower(strings.TrimRight(strings.TrimSpace(server), "/"))
	name = strings.TrimSpace(name)

	if server == "" && name == "" {
		return true
	}
	if server != "" {
		switch server {
		case argoInClusterServer,
			argoInClusterServer + ":443",
			argoInClusterServer + ".cluster.local",
			argoInClusterServer + ".cluster.local:443":
			return true
		default:
			return false
		}
	}
	return name == "in-cluster"
}

func releasesFromArgoApp(app unstructured.Unstructured, filterNamespace string) ([]*release.Release, []releaseOwner) {
	if !isInClusterDestination(app) {
		return nil, nil
	}
	destNamespace, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "namespace")
	if filterNamespace != "" && destNamespace != filterNamespace {
		return nil, nil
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
	var owners []releaseOwner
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
		owners = append(owners, releaseOwner{name: releaseName, namespace: destNamespace})
		if appName := app.GetName(); appName != "" && appName != releaseName {
			owners = append(owners, releaseOwner{name: appName, namespace: destNamespace})
		}
	}
	return releases, owners
}

func isConcreteVersion(v string) bool {
	return semver3Re.MatchString(v) || semver2Re.MatchString(v)
}

// getAnnotatedReleases discovers Helm charts from ArgoCD-managed workload
// labels/annotations (helm.sh/chart + argocd.argoproj.io/tracking-id or instance).
// It also returns whether at least one Kubernetes list call succeeded.
func (h *Helm) getAnnotatedReleases(ctx context.Context, namespace string) ([]*release.Release, bool) {
	if h.Kube == nil || h.Kube.Client == nil {
		return nil, false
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

	listOpts := metav1.ListOptions{LabelSelector: "helm.sh/chart"}
	anyOK := false

	if list, err := h.Kube.Client.AppsV1().Deployments(namespace).List(ctx, listOpts); err == nil {
		anyOK = true
		for i := range list.Items {
			collect(&list.Items[i])
		}
	} else {
		logListErr("deployments", err)
	}
	if list, err := h.Kube.Client.AppsV1().DaemonSets(namespace).List(ctx, listOpts); err == nil {
		anyOK = true
		for i := range list.Items {
			collect(&list.Items[i])
		}
	} else {
		logListErr("daemonsets", err)
	}
	if list, err := h.Kube.Client.AppsV1().StatefulSets(namespace).List(ctx, listOpts); err == nil {
		anyOK = true
		for i := range list.Items {
			collect(&list.Items[i])
		}
	} else {
		logListErr("statefulsets", err)
	}

	return releases, anyOK
}

func releaseFromObjectMeta(obj metav1.Object) *release.Release {
	labels := obj.GetLabels()
	annotations := obj.GetAnnotations()

	argoApp := firstNonEmpty(
		argoTrackingAppName(annotations["argocd.argoproj.io/tracking-id"]),
		annotations["argocd.argoproj.io/instance"],
		labels["argocd.argoproj.io/instance"],
	)
	if argoApp == "" {
		return nil
	}

	chartLabel := labels["helm.sh/chart"]
	if chartLabel == "" {
		return nil
	}
	chartName, chartVersion, ok := parseHelmChartLabel(chartLabel)
	if !ok {
		return nil
	}

	releaseName := firstNonEmpty(
		annotations["meta.helm.sh/release-name"],
		argoApp,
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
	app = strings.TrimSpace(app)
	// ArgoCD apps-in-any-namespace format: "<appNamespace>_<appName>:..."
	if _, name, hasNS := strings.Cut(app, "_"); hasNS && name != "" {
		return strings.TrimSpace(name)
	}
	return app
}

// filterOwnedAnnotatedReleases drops annotated releases whose (releaseName, namespace)
// already belongs to a Helm secret or ArgoCD Application release, preventing umbrella
// subchart workloads and custom-releaseName ArgoCD workloads from leaking or duplicating.
func filterOwnedAnnotatedReleases(annotated []*release.Release, owners []releaseOwner) []*release.Release {
	if len(owners) == 0 || len(annotated) == 0 {
		return annotated
	}
	owned := make(map[releaseOwner]struct{}, len(owners))
	ownedAnyNS := make(map[string]struct{})
	for _, o := range owners {
		if o.name == "" {
			continue
		}
		if o.namespace == "" {
			ownedAnyNS[o.name] = struct{}{}
		} else {
			owned[o] = struct{}{}
		}
	}
	filtered := make([]*release.Release, 0, len(annotated))
	for _, r := range annotated {
		if r == nil {
			continue
		}
		if _, exists := owned[releaseOwner{r.Name, r.Namespace}]; exists {
			continue
		}
		if _, exists := ownedAnyNS[r.Name]; exists {
			continue
		}
		filtered = append(filtered, r)
	}
	return filtered
}

// parseHelmChartLabel splits a helm.sh/chart value like "cert-manager-v1.12.0"
// into ("cert-manager", "v1.12.0", true). Scans right-to-left so version-like
// segments inside the chart name (e.g. "app-1.2.3-operator-4.5.6") are not
// misparsed as the chart version, and restores "+" build metadata from "_".
func parseHelmChartLabel(val string) (string, string, bool) {
	for _, re := range []*regexp.Regexp{labelSemver3Re, labelSemver2Re} {
		for i := len(val) - 1; i > 0; i-- {
			if val[i] == '-' && i+1 < len(val) {
				ver := val[i+1:]
				if re.MatchString(ver) {
					return val[:i], strings.Replace(ver, "_", "+", 1), true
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
