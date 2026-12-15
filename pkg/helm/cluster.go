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
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/fairwindsops/nova/pkg/kube"
	"github.com/fairwindsops/nova/pkg/output"
	version "github.com/mcuadros/go-version"
	release "helm.sh/helm/v4/pkg/release/v1"
	helmstorage "helm.sh/helm/v4/pkg/storage"
	helmdriver "helm.sh/helm/v4/pkg/storage/driver"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"
)

// Helm contains a helm version and kubernetes client interface
type Helm struct {
	Kube            *kube.Connection
	DesiredVersions []DesiredVersion
}

// DesiredVersion is a specific desired version that overrides the latest from the repository
type DesiredVersion struct {
	Name    string
	Version string
}

// NewHelm returns a basic helm struct with the version of helm requested
func NewHelm(kubeContext, kubeConfigPath string) *Helm {
	return &Helm{
		Kube: kube.GetConfigInstance(kubeContext, kubeConfigPath),
	}
}

// GetReleaseOutput returns releases and chart names
func (h *Helm) GetReleaseOutput(namespace string, releaseIgnoreList []string, chartIgnoreList []string) ([]*release.Release, []string, error) {
	var chartNames = []string{}
	outputObjects, err := h.GetHelmReleases(namespace, releaseIgnoreList, chartIgnoreList)
	if err != nil {
		err = fmt.Errorf("could not detect helm 3 charts: %v", err)
	}
	if outputObjects != nil {
		chartNames = make([]string, len(outputObjects))
		for i, release := range outputObjects {
			chartNames[i] = release.Chart.Metadata.Name
		}
	}
	return outputObjects, chartNames, err
}

// GetHelmReleases returns a list of helm releases from the cluster
func (h *Helm) GetHelmReleases(namespace string, releaseIgnoreList []string, chartIgnoreList []string) ([]*release.Release, error) {
	var releases []*release.Release
	var secretsForbiddenErr error
	if h.Kube != nil && h.Kube.Client != nil {
		hs := helmdriver.NewSecrets(h.Kube.Client.CoreV1().Secrets(namespace))
		helmClient := helmstorage.Init(hs)
		deployed, err := helmClient.ListDeployed()
		if err != nil {
			if !apierrors.IsForbidden(err) {
				return nil, err
			}
			secretsForbiddenErr = err
			klog.Warningf("skipping Helm secret discovery (forbidden): %v", err)
		} else {
			releases = make([]*release.Release, 0, len(deployed))
			for _, rel := range deployed {
				r, ok := rel.(*release.Release)
				if !ok || r == nil {
					return nil, fmt.Errorf("unexpected helm release type %T", rel)
				}
				releases = append(releases, r)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var (
		argoReleases []*release.Release
		argoOwners   []releaseOwner
		argoOK       bool
		annotatedRaw []annotatedRelease
		wg           sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		argoReleases, argoOwners, argoOK = h.getArgoCDReleases(ctx, namespace)
	}()
	go func() {
		defer wg.Done()
		annotatedRaw = h.getAnnotatedReleases(ctx, namespace)
	}()
	wg.Wait()
	if secretsForbiddenErr != nil && !argoOK && len(annotatedRaw) == 0 {
		return nil, secretsForbiddenErr
	}
	owners := make([]releaseOwner, 0, len(releases)+len(argoOwners))
	for _, r := range releases {
		if r != nil {
			owners = append(owners, releaseOwner{name: r.Name, namespace: r.Namespace})
		}
	}
	owners = append(owners, argoOwners...)
	annotatedReleases := filterOwnedAnnotatedReleases(annotatedRaw, owners)
	if len(argoReleases) > 0 || len(annotatedReleases) > 0 {
		if argoVersion := h.getArgoCDVersion(ctx); argoVersion != "" {
			for _, r := range append(append([]*release.Release{}, argoReleases...), annotatedReleases...) {
				if r != nil && r.Chart != nil && r.Chart.Metadata != nil {
					if r.Chart.Metadata.Annotations == nil {
						r.Chart.Metadata.Annotations = map[string]string{}
					}
					r.Chart.Metadata.Annotations[output.ArgoCDVersionAnnotation] = argoVersion
				}
			}
		}
	}
	merged := mergeReleases(releases, argoReleases, annotatedReleases)
	return filterIgnoredReleases(merged, releaseIgnoreList, chartIgnoreList), nil
}

// OverrideDesiredVersion accepts a list of releases and overrides the version stored in the helm struct where required
func (h *Helm) OverrideDesiredVersion(rls *output.ReleaseOutput) {
	for _, override := range h.DesiredVersions {
		if rls.ChartName == override.Name {
			klog.V(3).Infof("using override: %s=%s", rls.ChartName, override.Version)
			rls.Latest = output.VersionInfo{Version: override.Version}
			rls.IsOld = version.Compare(rls.Installed.Version, override.Version, "<")
			rls.Overridden = true
		}
	}
}

// filterIgnoredReleases is a helper function that removes charts that match a release name or chart name
// provided by the user at runtime from the list of found charts in the cluster
func filterIgnoredReleases(deployed []*release.Release, releaseIgnoreList []string, chartIgnoreList []string) []*release.Release {
	// Filter out any ignored releases
	filteredDeployed := []*release.Release{}

	for _, release := range deployed {
		isIgnoredRelease := false
		isIgnoredChart := false
		if slices.Contains(releaseIgnoreList, release.Name) {
			isIgnoredRelease = true
		}
		for _, ignoreListedChart := range chartIgnoreList {
			// Check for nil to avoid a potential nil pointer exception
			if release.Chart != nil {
				if release.Chart.Name() == ignoreListedChart {
					isIgnoredChart = true
					break
				}
			}
		}
		if !isIgnoredChart && !isIgnoredRelease {
			filteredDeployed = append(filteredDeployed, release)
		}
	}

	return filteredDeployed
}
