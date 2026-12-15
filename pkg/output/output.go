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

package output

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/fairwindsops/nova/pkg/containers"
	release "helm.sh/helm/v4/pkg/release/v1"

	"k8s.io/klog/v2"
)

const (
	// JSONFormat json output format
	JSONFormat = "json"
	// TableFormat table/csv output format
	TableFormat = "table"
	// SourceHelm indicates a release discovered from Helm secrets.
	SourceHelm = "helm"
	// SourceArgoCD indicates a release discovered from ArgoCD.
	SourceArgoCD = "argoCD"
	// ArgoCDManagedAnnotation marks synthetic releases discovered from ArgoCD.
	ArgoCDManagedAnnotation = "nova.fairwinds.com/argocd-managed"
	// ArgoCDHelmVersionAnnotation records spec.source.helm.version when set on an ArgoCD Application.
	ArgoCDHelmVersionAnnotation = "nova.fairwinds.com/argocd-helm-version"
	// ArgoCDVersionAnnotation records the detected ArgoCD version for ArgoCD-managed releases.
	ArgoCDVersionAnnotation = "nova.fairwinds.com/argocd-version"
)

// IsArgoCDManaged reports whether a Helm release was discovered from ArgoCD.
func IsArgoCDManaged(r *release.Release) bool {
	return r != nil && r.Chart != nil && r.Chart.Metadata != nil && r.Chart.Metadata.Annotations[ArgoCDManagedAnnotation] == "true"
}

// Source returns the release source ("argoCD" or "helm").
func Source(r *release.Release) string {
	if IsArgoCDManaged(r) {
		return SourceArgoCD
	}
	return SourceHelm
}

// SourceVersion returns the version of the release source.
// For Helm releases it matches HelmVersion; for ArgoCD-managed releases it returns the detected ArgoCD version or "unknown".
func SourceVersion(r *release.Release, helmFallback string) string {
	if !IsArgoCDManaged(r) {
		return helmFallback
	}
	if v := strings.TrimSpace(r.Chart.Metadata.Annotations[ArgoCDVersionAnnotation]); v != "" {
		return v
	}
	return "unknown"
}

// HelmVersion returns the Helm major version for a release.
// For ArgoCD-managed releases, it uses spec.source.helm.version when recorded (mapping v2/v3 to 2/3) and "unknown" otherwise.
func HelmVersion(r *release.Release, fallback string) string {
	if !IsArgoCDManaged(r) {
		return fallback
	}
	v := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(r.Chart.Metadata.Annotations[ArgoCDHelmVersionAnnotation])), "v")
	if v == "" {
		return "unknown"
	}
	return v
}

// Output is the object that Nova outputs
type Output struct {
	HelmReleases []ReleaseOutput `json:"helm"`
	IncludeAll   bool            `json:"include_all"`
}

// ContainersOutput represents the output data we need for displaying a table of out of date container images
type ContainersOutput struct {
	ContainerImages   []ContainerOutput          `json:"container_images"`
	ErrImages         []*containers.ErroredImage `json:"err_images"`
	IncludeAll        bool                       `json:"include_all"`
	LatestStringFound bool                       `json:"latest_string_found"`
}

// HelmAndContainersOutput represents the output data we need for displaying a table of out of date container images
type HelmAndContainersOutput struct {
	Helm      Output
	Container ContainersOutput
}

// ReleaseOutput represents a release
type ReleaseOutput struct {
	ReleaseName string `json:"release"`
	ChartName   string `json:"chartName"`
	Namespace   string `json:"namespace,omitempty"`
	Description string `json:"description"`
	Home        string `json:"home,omitempty"`
	Icon        string `json:"icon,omitempty"`
	Installed   VersionInfo
	Latest      VersionInfo
	IsOld       bool   `json:"outdated"`
	Deprecated  bool   `json:"deprecated"`
	HelmVersion string `json:"helmVersion"`
	Source      string `json:"source"`
	Version     string `json:"version"`
	Overridden  bool   `json:"overridden"`
}

// WorkloadOutput represents a workload
type WorkloadOutput struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Kind      string `json:"kind"`
	Container string `json:"container"`
}

// ContainerOutput represents all the data we need for a single container image
type ContainerOutput struct {
	Name               string           `json:"name"`
	CurrentVersion     string           `json:"current_version"`
	LatestVersion      string           `json:"latest_version"`
	LatestMinorVersion string           `json:"latest_minor_version"`
	LatestPatchVersion string           `json:"latest_patch_version"`
	IsOld              bool             `json:"outdated"`
	AffectedWorkloads  []WorkloadOutput `json:"affectedWorkloads"`
}

// VersionInfo contains both a chart version and an app version
type VersionInfo struct {
	Version     string `json:"version"`
	AppVersion  string `json:"appVersion"`
	KubeVersion string `json:"kubeVersion"`
}

// NewOutputWithHelmReleases creates a new output object with the given helm releases pre-populated with the installed version
func NewOutputWithHelmReleases(helmReleases []*release.Release) Output {
	var output Output
	for _, helmRelease := range helmReleases {
		var release ReleaseOutput
		release.ChartName = helmRelease.Chart.Metadata.Name
		release.ReleaseName = helmRelease.Name
		release.Namespace = helmRelease.Namespace
		release.Description = helmRelease.Chart.Metadata.Description
		release.Home = helmRelease.Chart.Metadata.Home
		release.Icon = helmRelease.Chart.Metadata.Icon
		release.Installed = VersionInfo{
			Version:     helmRelease.Chart.Metadata.Version,
			AppVersion:  helmRelease.Chart.Metadata.AppVersion,
			KubeVersion: helmRelease.Chart.Metadata.KubeVersion,
		}
		release.HelmVersion = HelmVersion(helmRelease, "3")
		release.Source = Source(helmRelease)
		release.Version = SourceVersion(helmRelease, "3")
		output.HelmReleases = append(output.HelmReleases, release)
	}
	return output
}

// ToFile dispatches a message to file
func (output Output) ToFile(filename string) error {
	extension := path.Ext(filename)
	switch extension {
	case ".json":
		data, err := marshalWithoutHTMLEscaping(output)
		if err != nil {
			klog.Errorf("Error marshaling json: %v", err)
			return err
		}

		err = os.WriteFile(filename, data, 0644)
		if err != nil {
			klog.Errorf("Error writing to file %s: %v", filename, err)
		}
	case ".csv":
		file, err := os.Create(filename)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		w := csv.NewWriter(file)
		header := []string{"Release Name", "Chart Name", "Namespace", "HelmVersion", "Source", "Version", "Installed", "Latest", "Old", "Deprecated"}
		var data [][]string
		data = append(data, header)
		for _, rl := range output.HelmReleases {
			row := []string{rl.ReleaseName, rl.ChartName, rl.Namespace, rl.HelmVersion, rl.Source, rl.Version, rl.Installed.Version, rl.Latest.Version, strconv.FormatBool(rl.IsOld), strconv.FormatBool(rl.Deprecated)}
			data = append(data, row)
		}
		if err := w.WriteAll(data); err != nil {
			return err
		}
	default:
		return errors.New("file format is not supported. The supported file format are json and csv only")
	}
	return nil
}

// Print sends the output to STDOUT
func (output Output) Print(format string, wide, showOld bool) {
	if len(output.HelmReleases) == 0 {
		fmt.Println("No releases found")
		return
	}
	switch format {
	case JSONFormat:
		data, _ := marshalWithoutHTMLEscaping(output.HelmReleases)
		_, _ = fmt.Fprintln(os.Stdout, string(data))
	case TableFormat:
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 4, ' ', 0)
		header := "Release Name\t"
		if wide {
			header += "Chart Name\tNamespace\tHelmVersion\t"
		}
		header += "Installed\tLatest\tOld\tDeprecated\tSource\tVersion"
		_, _ = fmt.Fprintln(w, header)
		separator := "============\t"
		if wide {
			separator += "==========\t=========\t===========\t"
		}
		separator += "=========\t======\t===\t==========\t======\t======="
		_, _ = fmt.Fprintln(w, separator)

		for _, release := range output.HelmReleases {
			if (!output.IncludeAll && release.Latest.Version == "") || (showOld && !release.IsOld) {
				continue
			}
			line := release.ReleaseName + "\t"
			if wide {
				line += release.ChartName + "\t"
				line += release.Namespace + "\t"
				line += release.HelmVersion + "\t"
			}
			line += release.Installed.Version + "\t"
			line += release.Latest.Version + "\t"
			line += fmt.Sprintf("%t", release.IsOld) + "\t"
			line += fmt.Sprintf("%t", release.Deprecated) + "\t"
			line += release.Source + "\t"
			line += release.Version + "\t"
			_, _ = fmt.Fprintln(w, line)
		}
		_ = w.Flush()
	default:
		klog.Errorf("Output format is not supported. The supported formats are json and table only")
	}
}

// Dedupe will remove duplicate releases from the output if both artifacthub and a custom URL to a helm repository find matches.
// this will always override any found by artifacthub with the version from a custom helm repo url because those are found last and
// will therefore always be at the end of the output.HelmReleases array.
func (output *Output) Dedupe() {
	var unique []ReleaseOutput
	type key struct{ releaseName, chartName, namespace string }
	tracker := make(map[key]int)
	for _, release := range output.HelmReleases {
		k := key{release.ReleaseName, release.ChartName, release.Namespace}
		if i, ok := tracker[k]; ok {
			klog.V(8).Infof("found duplicate release output, deduping: '%s', chart: '%s', namespace: '%s'", release.ReleaseName, release.ChartName, release.Namespace)
			unique[i] = release
		} else {
			tracker[k] = len(unique)
			unique = append(unique, release)
		}
	}
	output.HelmReleases = unique
}

// NewContainersOutput creates a new ContainersOutput object ready to be printed
func NewContainersOutput(containers []*containers.Image, errImages []*containers.ErroredImage, showNonSemver, showErrored, includeAll bool) *ContainersOutput {
	var output ContainersOutput
	output.IncludeAll = includeAll
	for _, container := range containers {
		if container == nil {
			continue
		}
		if !showNonSemver && !container.StrictSemver {
			continue
		}
		var containerOutput ContainerOutput
		prefix := container.Prefix
		containerOutput.Name = container.Name
		containerOutput.CurrentVersion = prefix + container.Current.Value
		containerOutput.LatestVersion = prefix + container.Current.Value
		containerOutput.LatestMinorVersion = prefix + container.Current.Value
		containerOutput.LatestPatchVersion = prefix + container.Current.Value
		containerOutput.IsOld = false
		if container.Newest != nil {
			containerOutput.LatestVersion = prefix + container.Newest.Value
			containerOutput.IsOld = true
		}
		if container.NewestMinor != nil {
			containerOutput.LatestMinorVersion = prefix + container.NewestMinor.Value
		}
		if container.NewestPatch != nil {
			containerOutput.LatestPatchVersion = prefix + container.NewestPatch.Value
		}
		if containerOutput.CurrentVersion == "latest" {
			output.LatestStringFound = true
		}
		var affectedWorkloads = make([]WorkloadOutput, len(container.WorkLoads))
		for i, w := range container.WorkLoads {
			affectedWorkloads[i] = WorkloadOutput{
				Name:      w.Name,
				Namespace: w.Namespace,
				Kind:      w.Kind,
				Container: w.Container,
			}
		}
		containerOutput.AffectedWorkloads = affectedWorkloads
		output.ContainerImages = append(output.ContainerImages, containerOutput)
	}
	if showErrored {
		output.ErrImages = errImages
	}
	return &output
}

// Print prints the ContainersOutput to STDOUT
func (output ContainersOutput) Print(format string) {
	if len(output.ContainerImages) == 0 && len(output.ErrImages) == 0 {
		fmt.Println("No images found")
		return
	}
	switch format {
	case JSONFormat:
		data, _ := marshalWithoutHTMLEscaping(output)
		_, _ = fmt.Fprintln(os.Stdout, string(data))
	case TableFormat:
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 4, ' ', 0)
		if len(output.ContainerImages) != 0 {
			header := "Container Name\tCurrent Version\tOld\tLatest\tLatest Minor\tLatest Patch"
			_, _ = fmt.Fprintln(w, header)
			separator := "==============\t===============\t===\t======\t=============\t============="
			_, _ = fmt.Fprintln(w, separator)

			for _, c := range output.ContainerImages {
				if !output.IncludeAll && c.LatestVersion == c.CurrentVersion {
					continue
				}
				line := c.Name + "\t"
				line += c.CurrentVersion + "\t"
				line += fmt.Sprintf("%t", c.IsOld) + "\t"
				line += c.LatestVersion + "\t"
				line += c.LatestMinorVersion + "\t"
				line += c.LatestPatchVersion + "\t"
				_, _ = fmt.Fprintln(w, line)
			}
		}

		if len(output.ErrImages) == 0 {
			_ = w.Flush()
			return
		}
		_, _ = fmt.Fprintln(w, "\n\nErrors:")
		errHeader := "Container Name\tError"
		_, _ = fmt.Fprintln(w, errHeader)
		errSeparator := "==============\t====="
		_, _ = fmt.Fprintln(w, errSeparator)
		for _, e := range output.ErrImages {
			line := e.Image + "\t"
			line += e.Err + "\t"
			_, _ = fmt.Fprintln(w, line)
		}
		_ = w.Flush()
		if output.LatestStringFound {
			fmt.Printf("Found a container utilizing the 'latest' tag. This is bad practice and should be avoided.\n\n")
		}
	default:
		klog.Errorf("Output format is not supported. The supported formats are json and table only")
	}
}

// CombinedOutputFormat has both helm releases and containers info in a backwards compatible way
type CombinedOutputFormat struct {
	Helm       []ReleaseOutput `json:"helm"`
	IncludeAll bool            `json:"include_all"`
	Container  struct {
		ContainerImages   []ContainerOutput          `json:"container_images"`
		ErrImages         []*containers.ErroredImage `json:"err_images"`
		LatestStringFound bool                       `json:"latest_string_found"`
	} `json:"container"`
}

// NewHelmAndContainersOutput creates a new HelmAndContainersOutput object ready to be printed
func NewHelmAndContainersOutput(helm Output, container ContainersOutput) *HelmAndContainersOutput {
	return &HelmAndContainersOutput{
		Helm:      helm,
		Container: container,
	}
}

// Print prints the HelmAndContainersOutput to STDOUT
func (output HelmAndContainersOutput) Print(format string, wide, showOld bool) {
	switch format {
	case TableFormat:
		output.Helm.Print(format, wide, showOld)
		fmt.Println("")
		output.Container.Print(format)
	case JSONFormat:
		outputFormat := CombinedOutputFormat{
			Helm: output.Helm.HelmReleases,
			Container: struct {
				ContainerImages   []ContainerOutput          `json:"container_images"`
				ErrImages         []*containers.ErroredImage `json:"err_images"`
				LatestStringFound bool                       `json:"latest_string_found"`
			}{
				ContainerImages:   output.Container.ContainerImages,
				ErrImages:         output.Container.ErrImages,
				LatestStringFound: output.Container.LatestStringFound,
			},
			IncludeAll: output.Helm.IncludeAll,
		}
		data, _ := marshalWithoutHTMLEscaping(outputFormat)
		_, _ = fmt.Fprintln(os.Stdout, string(data))
	}
}

// ToFile writes the output to a file
func (output HelmAndContainersOutput) ToFile(filename string) error {
	extension := path.Ext(filename)
	switch extension {
	case ".json":
		outputFormat := CombinedOutputFormat{
			Helm: output.Helm.HelmReleases,
			Container: struct {
				ContainerImages   []ContainerOutput          `json:"container_images"`
				ErrImages         []*containers.ErroredImage `json:"err_images"`
				LatestStringFound bool                       `json:"latest_string_found"`
			}{
				ContainerImages:   output.Container.ContainerImages,
				ErrImages:         output.Container.ErrImages,
				LatestStringFound: output.Container.LatestStringFound,
			},
			IncludeAll: output.Helm.IncludeAll,
		}
		data, err := marshalWithoutHTMLEscaping(outputFormat)
		if err != nil {
			klog.Errorf("Error marshaling json: %v", err)
			return err
		}
		err = os.WriteFile(filename, data, 0644)
		if err != nil {
			klog.Errorf("Error writing to file %s: %v", filename, err)
		}
	default:
		return errors.New("file format is not supported. The supported file format is json only")
	}
	return nil
}

// marshalWithoutHTMLEscaping encodes v to JSON without escaping HTML characters.
func marshalWithoutHTMLEscaping(v any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(v)
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
