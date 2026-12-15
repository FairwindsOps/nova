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

	"github.com/fairwindsops/nova/pkg/output"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	release "helm.sh/helm/v4/pkg/release/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/klog/v2"
)

const (
	argoInClusterServer   = "https://kubernetes.default.svc"
	argoRepoURLAnnotation = "nova.fairwinds.com/argocd-repo-url"
)

var (
	argoAppGVR = schema.GroupVersionResource{
		Group:    "argoproj.io",
		Version:  "v1alpha1",
		Resource: "applications",
	}
	semverRe       = regexp.MustCompile(`^v?\d+\.\d+(?:\.\d+)?(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
	labelSemver3Re = regexp.MustCompile(`^v?\d+\.\d+\.\d+(?:[-+_][0-9A-Za-z._-]+)?$`)
	labelSemver2Re = regexp.MustCompile(`^v?\d+\.\d+(?:[-+_][0-9A-Za-z._-]+)?$`)
)

type releaseOwner struct {
	name         string
	namespace    string
	appNamespace string
	isArgoApp    bool
}

type annotatedRelease struct {
	rel       *release.Release
	argoApp   string
	argoAppNS string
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
	if app.GetDeletionTimestamp() != nil {
		return nil, nil
	}
	if !isInClusterDestination(app) {
		return nil, nil
	}
	destNamespace, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "namespace")
	destNamespace = strings.TrimSpace(destNamespace)
	includeRelease := filterNamespace == "" || destNamespace == filterNamespace

	// ArgoCD ignores spec.source when spec.sources is non-empty.
	var rawSources []any
	var syncedRevisions []string
	if multiSrc, found, _ := unstructured.NestedSlice(app.Object, "spec", "sources"); found && len(multiSrc) > 0 {
		rawSources = multiSrc
		syncedRevisions, _, _ = unstructured.NestedStringSlice(app.Object, "status", "sync", "revisions")
	} else if src, found, _ := unstructured.NestedMap(app.Object, "spec", "source"); found && src != nil {
		rawSources = []any{src}
		if rev, _, _ := unstructured.NestedString(app.Object, "status", "sync", "revision"); rev != "" {
			syncedRevisions = []string{rev}
		}
	}
	useSyncedRevisions := len(syncedRevisions) == len(rawSources)

	var releases []*release.Release
	var owners []releaseOwner
	for i, raw := range rawSources {
		src, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		chartName, _, _ := unstructured.NestedString(src, "chart")
		chartName = strings.TrimSpace(chartName)
		if chartName == "" {
			continue
		}
		var chartVersion string
		if useSyncedRevisions {
			if rev := strings.TrimSpace(syncedRevisions[i]); isConcreteVersion(rev) {
				chartVersion = rev
			}
		}
		if chartVersion == "" {
			targetRev, _, _ := unstructured.NestedString(src, "targetRevision")
			if targetRev = strings.TrimSpace(targetRev); isConcreteVersion(targetRev) {
				chartVersion = targetRev
			}
		}
		if chartVersion == "" {
			continue
		}
		releaseName, _, _ := unstructured.NestedString(src, "helm", "releaseName")
		releaseName = strings.TrimSpace(releaseName)
		if releaseName == "" {
			releaseName = app.GetName()
		}
		if includeRelease {
			annotations := map[string]string{output.ArgoCDManagedAnnotation: "true"}
			if repoURL, _, _ := unstructured.NestedString(src, "repoURL"); strings.TrimSpace(repoURL) != "" {
				annotations[argoRepoURLAnnotation] = normalizeRepoURL(repoURL)
			}
			if helmVer, _, _ := unstructured.NestedString(src, "helm", "version"); strings.TrimSpace(helmVer) != "" {
				annotations[output.ArgoCDHelmVersionAnnotation] = strings.TrimSpace(helmVer)
			}
			releases = append(releases, &release.Release{
				Name:      releaseName,
				Namespace: destNamespace,
				Chart: &chart.Chart{
					Metadata: &chart.Metadata{
						Name:        chartName,
						Version:     chartVersion,
						Annotations: annotations,
					},
				},
			})
		}
		owners = append(owners, releaseOwner{name: releaseName, namespace: destNamespace})
		if appName := app.GetName(); appName != "" {
			owners = append(owners, releaseOwner{name: appName, namespace: destNamespace, appNamespace: app.GetNamespace(), isArgoApp: true})
		}
	}
	return releases, owners
}

func isConcreteVersion(v string) bool {
	return semverRe.MatchString(v)
}

func normalizeRepoURL(u string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(u), "/"))
}

func repoURLMatches(argoRepoURL, candidateRepoURL, chartName string) bool {
	if argoRepoURL == "" || candidateRepoURL == "" {
		return false
	}
	a := strings.TrimPrefix(normalizeRepoURL(argoRepoURL), "oci://")
	b := strings.TrimPrefix(normalizeRepoURL(candidateRepoURL), "oci://")
	if a == b {
		return true
	}
	// ArtifactHub OCI repositories often include "/<chartName>" in repository.url,
	// whereas ArgoCD stores the registry/org prefix in spec.source.repoURL.
	return chartName != "" && b == a+"/"+strings.ToLower(chartName)
}

func versionsEqual(a, b string) bool {
	if a == b {
		return true
	}
	return strings.TrimPrefix(a, "v") == strings.TrimPrefix(b, "v")
}

// getAnnotatedReleases discovers Helm charts from ArgoCD-managed workload
// labels/annotations (helm.sh/chart + argocd.argoproj.io/tracking-id or instance).
func (h *Helm) getAnnotatedReleases(ctx context.Context, namespace string) []annotatedRelease {
	if h.Kube == nil || h.Kube.Client == nil {
		return nil
	}
	var releases []annotatedRelease
	collect := func(obj metav1.Object) {
		r, ok := releaseFromObjectMeta(obj)
		if !ok {
			return
		}
		if namespace != "" && r.rel.Namespace != namespace {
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

	if list, err := h.Kube.Client.AppsV1().Deployments(namespace).List(ctx, listOpts); err == nil {
		for i := range list.Items {
			collect(&list.Items[i])
		}
	} else {
		logListErr("deployments", err)
	}
	if list, err := h.Kube.Client.AppsV1().DaemonSets(namespace).List(ctx, listOpts); err == nil {
		for i := range list.Items {
			collect(&list.Items[i])
		}
	} else {
		logListErr("daemonsets", err)
	}
	if list, err := h.Kube.Client.AppsV1().StatefulSets(namespace).List(ctx, listOpts); err == nil {
		for i := range list.Items {
			collect(&list.Items[i])
		}
	} else {
		logListErr("statefulsets", err)
	}

	return releases
}

func releaseFromObjectMeta(obj metav1.Object) (annotatedRelease, bool) {
	labels := obj.GetLabels()
	annotations := obj.GetAnnotations()

	argoAppNS, argoApp := argoTrackingApp(annotations["argocd.argoproj.io/tracking-id"])
	if argoApp == "" {
		argoAppNS, argoApp = splitArgoAppInstance(firstNonEmpty(
			annotations["argocd.argoproj.io/instance"],
			labels["argocd.argoproj.io/instance"],
		))
	}
	if argoApp == "" {
		return annotatedRelease{}, false
	}

	chartLabel := labels["helm.sh/chart"]
	if chartLabel == "" {
		return annotatedRelease{}, false
	}
	chartName, chartVersion, ok := parseHelmChartLabel(chartLabel)
	if !ok {
		return annotatedRelease{}, false
	}

	releaseName := firstNonEmpty(
		annotations["meta.helm.sh/release-name"],
		argoApp,
	)
	releaseNamespace := firstNonEmpty(
		annotations["meta.helm.sh/release-namespace"],
		obj.GetNamespace(),
	)

	return annotatedRelease{
		argoApp:   argoApp,
		argoAppNS: argoAppNS,
		rel: &release.Release{
			Name:      releaseName,
			Namespace: releaseNamespace,
			Chart: &chart.Chart{
				Metadata: &chart.Metadata{
					Name:        chartName,
					Version:     chartVersion,
					AppVersion:  labels["app.kubernetes.io/version"],
					Annotations: map[string]string{output.ArgoCDManagedAnnotation: "true"},
				},
			},
		},
	}, true
}

func argoTrackingApp(trackingID string) (appNamespace, appName string) {
	app, _, ok := strings.Cut(trackingID, ":")
	if !ok {
		return "", ""
	}
	return splitArgoAppInstance(app)
}

func splitArgoAppInstance(app string) (appNamespace, appName string) {
	app = strings.TrimSpace(app)
	if app == "" {
		return "", ""
	}
	// ArgoCD apps-in-any-namespace format: "<appNamespace>_<appName>"
	if ns, name, hasNS := strings.Cut(app, "_"); hasNS && name != "" {
		return strings.TrimSpace(ns), strings.TrimSpace(name)
	}
	return "", app
}

// filterOwnedAnnotatedReleases drops annotated releases whose (releaseName, namespace)
// or ArgoCD Application name already belongs to a Helm secret or ArgoCD Application,
// preventing umbrella subchart workloads, cross-namespace manifests, and
// custom-releaseName ArgoCD workloads from leaking or duplicating.
func filterOwnedAnnotatedReleases(annotated []annotatedRelease, owners []releaseOwner) []*release.Release {
	if len(annotated) == 0 {
		return nil
	}
	type ownerKey struct{ name, namespace string }
	owned := make(map[ownerKey]struct{}, len(owners))
	ownedAnyNS := make(map[string]struct{})
	ownedArgoApps := make(map[string]struct{})
	ownedArgoAppsByNS := make(map[ownerKey]struct{})
	for _, o := range owners {
		if o.name == "" {
			continue
		}
		if o.isArgoApp {
			ownedArgoApps[o.name] = struct{}{}
			if o.appNamespace != "" {
				ownedArgoAppsByNS[ownerKey{o.name, o.appNamespace}] = struct{}{}
			}
		}
		if o.namespace == "" {
			ownedAnyNS[o.name] = struct{}{}
		} else {
			owned[ownerKey{o.name, o.namespace}] = struct{}{}
		}
	}
	filtered := make([]*release.Release, 0, len(annotated))
	for _, a := range annotated {
		if a.rel == nil {
			continue
		}
		if _, exists := owned[ownerKey{a.rel.Name, a.rel.Namespace}]; exists {
			continue
		}
		if _, exists := ownedAnyNS[a.rel.Name]; exists {
			continue
		}
		if a.argoApp != "" {
			if a.argoAppNS != "" {
				if _, exists := ownedArgoAppsByNS[ownerKey{a.argoApp, a.argoAppNS}]; exists {
					continue
				}
			} else if _, exists := ownedArgoApps[a.argoApp]; exists {
				continue
			}
			if _, exists := owned[ownerKey{a.argoApp, a.rel.Namespace}]; exists {
				continue
			}
		}
		filtered = append(filtered, a.rel)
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

// getArgoCDVersion detects the ArgoCD version running in the cluster by
// inspecting Deployments labeled app.kubernetes.io/part-of=argocd.
func (h *Helm) getArgoCDVersion(ctx context.Context) string {
	if h.Kube == nil || h.Kube.Client == nil {
		return ""
	}
	list, err := h.Kube.Client.AppsV1().Deployments(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/part-of=argocd",
	})
	if err != nil {
		klog.V(3).Infof("skipping ArgoCD version detection: %v", err)
		return ""
	}
	var fallback string
	for i := range list.Items {
		d := &list.Items[i]
		v := strings.TrimSpace(d.Labels["app.kubernetes.io/version"])
		if v == "" {
			for _, c := range d.Spec.Template.Spec.Containers {
				if strings.Contains(strings.ToLower(c.Image), "argocd") {
					if idx := strings.LastIndex(c.Image, ":"); idx != -1 {
						tag := strings.TrimSpace(c.Image[idx+1:])
						if tag != "" && tag != "latest" && !strings.Contains(tag, "/") && !strings.Contains(tag, "@") {
							v = tag
							break
						}
					}
				}
			}
		}
		if v == "" {
			continue
		}
		if d.Labels["app.kubernetes.io/name"] == "argocd-server" || strings.Contains(d.Name, "argocd-server") {
			return v
		}
		if fallback == "" {
			fallback = v
		}
	}
	return fallback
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
