// Copyright 2020 FairwindsOps Inc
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
	"slices"
	"strings"

	"github.com/fairwindsops/nova/pkg/output"
	version "github.com/mcuadros/go-version"
	release "helm.sh/helm/v4/pkg/release/v1"
	"k8s.io/klog/v2"
)

const useStarCountThreshold = 10

type packageKey struct {
	Name       string
	Repository string
}

// FindBestArtifactHubMatch takes the helm releases found in the cluster and attempts to match those to a package in artifacthub
func FindBestArtifactHubMatch(clusterRelease *release.Release, ahubPackages []ArtifactHubHelmPackage) *output.ReleaseOutput {
	packagesByName := map[packageKey]ArtifactHubHelmPackage{}
	packageScores := map[packageKey]float32{}
	packageStars := map[packageKey]int{}
	var useStars bool
	for _, p := range ahubPackages {
		if p.Name != clusterRelease.Chart.Metadata.Name {
			continue
		}

		key := packageKey{Name: p.Name, Repository: p.Repository.Name}
		packageScores[key] = scoreChartSimilarity(clusterRelease, p)
		packagesByName[key] = p
		packageStars[key] = p.Stars

		if p.Stars >= useStarCountThreshold {
			useStars = true // If any package has more than 10 stars, we add a point to the highest star package
		}
	}

	var highStars int
	for _, stars := range packageStars {
		if stars > highStars {
			highStars = stars
		}
	}

	var highScore float32
	var highScorePackage ArtifactHubHelmPackage
	for k, score := range packageScores {
		if score > 0 && useStars && packageStars[k] == highStars {
			klog.V(10).Infof("adding a point to the highest star package: %s:%s", k.Repository, k.Name)
			score++ // Add a point to the highest star package
		}
		candidate := packagesByName[k]
		if score > highScore || (score == highScore && score > 0 && isBetterArtifactHubTieBreak(candidate, highScorePackage)) {
			highScore = score
			highScorePackage = candidate
		}
	}
	klog.V(10).Infof("highScore for '%s': %f, highScorePackage Repo: %s", clusterRelease.Chart.Metadata.Name, highScore, highScorePackage.Repository.Name)
	return prepareOutput(clusterRelease, highScorePackage)
}

func isBetterArtifactHubTieBreak(candidate, current ArtifactHubHelmPackage) bool {
	if candidate.Stars != current.Stars {
		return candidate.Stars > current.Stars
	}
	if len(candidate.AvailableVersions) != len(current.AvailableVersions) {
		return len(candidate.AvailableVersions) > len(current.AvailableVersions)
	}
	return candidate.Repository.Name < current.Repository.Name
}

func prepareOutput(release *release.Release, pkg ArtifactHubHelmPackage) *output.ReleaseOutput {
	description := release.Chart.Metadata.Description
	if description == "" {
		description = pkg.Description
	}
	home := release.Chart.Metadata.Home
	if home == "" {
		home = pkg.HomeURL
	}
	return &output.ReleaseOutput{
		ReleaseName: release.Name,
		ChartName:   release.Chart.Metadata.Name,
		Namespace:   release.Namespace,
		Description: description,
		Home:        home,
		Icon:        release.Chart.Metadata.Icon,
		Installed: output.VersionInfo{
			Version:     release.Chart.Metadata.Version,
			AppVersion:  release.Chart.Metadata.AppVersion,
			KubeVersion: release.Chart.Metadata.KubeVersion,
		},
		Latest: output.VersionInfo{
			Version:     pkg.Version,
			AppVersion:  pkg.AppVersion,
			KubeVersion: pkg.KubeVersion,
		},
		IsOld:       version.Compare(release.Chart.Metadata.Version, pkg.Version, "<"),
		Deprecated:  pkg.Deprecated,
		HelmVersion: output.HelmVersion(release, "3"),
		Source:      output.Source(release),
		Version:     output.SourceVersion(release, "3"),
	}
}

var preferredRepositories = []string{"bitnami", "fairwinds-stable", "fairwinds-incubator", "ingress-nginx", "cert-manager", "projectcalico",
	"grafana", "prometheus-community", "elastic", "hashicorp", "argo", "metrics-server", "gitlab", "jenkins", "harbor", "minio", "cluster-autoscaler",
	"aws-ebs-csi-driver", "coredns", "datadog", "deliveryhero", "falcosecurity", "kedacore", "kured", "oauth2-proxy", "rimusz"}

func scoreChartSimilarity(release *release.Release, pkg ArtifactHubHelmPackage) float32 {
	var ret float32
	meta := release.Chart.Metadata
	hasChartMeta := meta.Home != "" || meta.Description != "" || len(meta.Sources) > 0 || len(meta.Maintainers) > 0
	matchedIdentity := false

	if repoURL := meta.Annotations[argoRepoURLAnnotation]; repoURLMatches(repoURL, pkg.Repository.URL, meta.Name) {
		klog.V(10).Infof("+10 score for %s repo URL match (ahub package repo %s)", meta.Name, pkg.Repository.Name)
		ret += 10
		matchedIdentity = true
	}
	if meta.Home != "" && meta.Home == pkg.HomeURL {
		klog.V(10).Infof("+1 score for %s Home URL (ahub package repo %s)", meta.Name, pkg.Repository.Name)
		ret++
		matchedIdentity = true
	}
	if meta.Description != "" && meta.Description == pkg.Description {
		klog.V(10).Infof("+1 score for %s Description (ahub package repo %s)", meta.Name, pkg.Repository.Name)
		ret++
		matchedIdentity = true
	}
	for _, source := range pkg.Links {
		if source.Name == "source" {
			if containsString(meta.Sources, source.URL) {
				klog.V(10).Infof("+1 score for %s source links (ahub package repo %s)", meta.Name, pkg.Repository.Name)
				ret++
				matchedIdentity = true
			}
		}
	}
	pkgMaintainers := map[string]bool{}
	for _, m := range pkg.Maintainers {
		pkgMaintainers[m.Name] = true
	}
	matchedMaintainers := 0
	for _, m := range meta.Maintainers {
		if pkgMaintainers[m.Name] {
			matchedMaintainers++
		}
	}
	if matchedMaintainers > 0 {
		klog.V(10).Infof("+1 score for %s Maintainers (ahub package repo %s)", meta.Name, pkg.Repository.Name)
		ret++
		matchedIdentity = true
	}
	if clusterVersionExistsInPackage(meta.Version, pkg) {
		klog.V(10).Infof("+1 score for %s, current version exists in available versions (ahub package %s)", meta.Name, pkg.Repository.Name)
		ret++
		matchedIdentity = true
	}
	// Without Chart.yaml metadata (e.g. ArgoCD-discovered releases), require at least
	// one chart-identity match (repoURL or installed version in available_versions)
	// so unrelated charts don't match purely on repo-level flags.
	if !hasChartMeta && !matchedIdentity {
		return 0
	}
	if pkg.Repository.VerifiedPublisher {
		klog.V(10).Infof("+1 score for %s verified publisher (ahub package repo %s)", meta.Name, pkg.Repository.Name)
		ret++
	}
	if pkg.Official {
		klog.V(10).Infof("+1 score for %s verified publisher (ahub package repo %s)", meta.Name, pkg.Repository.Name)
		ret++
	}
	if pkg.Repository.Official {
		klog.V(10).Infof("+1 score for %s verified publisher (ahub package repo %s)", meta.Name, pkg.Repository.Name)
		ret++
	}
	if containsString(preferredRepositories, pkg.Repository.Name) {
		klog.V(10).Infof("+1.5 score for %s, preferred repo (ahub package repo %s)", meta.Name, pkg.Repository.Name)
		ret += 1.5
	}
	klog.V(10).Infof("calculated score repo: %s, release: %s, stars: %d, score: %f\n\n", pkg.Repository.Name, release.Name, pkg.Stars, ret)
	return ret
}

func clusterVersionExistsInPackage(clusterVersion string, pkg ArtifactHubHelmPackage) bool {
	for _, packageVersion := range pkg.AvailableVersions {
		if versionsEqual(packageVersion.Version, clusterVersion) {
			return true
		}
	}
	return false
}

func containsString(arr []string, val string) bool {
	return slices.Contains(arr, val)
}

// IsValidRelease returns a bool indicating whether a version string is valid or not.
func IsValidRelease(version string) bool {
	var specialForms = []string{
		"SNAPSHOT",
		"snapshot",
		"dev",
		"alpha",
		"a",
		"beta",
		"b",
		"RC",
		"rc",
		"#",
		"p",
		"pl",
		"weekly",
		"daily",
	}

	for _, invalid := range specialForms {
		if strings.Contains(version, invalid) {
			return false
		}
	}
	return true
}
