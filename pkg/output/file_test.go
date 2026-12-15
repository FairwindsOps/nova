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
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	release "helm.sh/helm/v4/pkg/release/v1"
)

func TestFileOutput_Send(t *testing.T) {
	path := "/tmp/output.json"
	pathcsv := "/tmp/output.csv"

	out := Output{
		HelmReleases: []ReleaseOutput{
			{
				ReleaseName: "foo",
				Namespace:   "foo",
				Installed: VersionInfo{
					Version:     "1.0",
					AppVersion:  "2.0.0",
					KubeVersion: ">= 1.27.0",
				},
				Latest: VersionInfo{
					Version:     "1.0",
					AppVersion:  "2.0.0",
					KubeVersion: ">= 1.27.0",
				},
				HelmVersion: "v3",
				Home:        "https://wiki.example.com",
				Deprecated:  false,
				Description: "Test description for foo chart",
				Icon:        "https://wiki.example.com/logo.png",
				IsOld:       false,
			},
		},
	}

	err := out.ToFile(path)
	assert.Nil(t, err)

	err = out.ToFile(pathcsv)
	assert.Nil(t, err)

	_, existsErr := os.Stat(path)
	assert.Nil(t, existsErr)

	if existsErr == nil {
		_ = os.Remove(path)
	}

	_, existsCSVErr := os.Stat(pathcsv)
	assert.Nil(t, existsCSVErr)

	if existsErr == nil {
		_ = os.Remove(pathcsv)
	}

}

func TestArgoCDOutputFormats(t *testing.T) {
	helmRel := &release.Release{
		Name:      "helm-rel",
		Namespace: "default",
		Chart:     &chart.Chart{Metadata: &chart.Metadata{Name: "nginx", Version: "1.0.0"}},
	}
	argoRel := &release.Release{
		Name:      "argo-rel",
		Namespace: "apps",
		Chart: &chart.Chart{Metadata: &chart.Metadata{
			Name:        "cert-manager",
			Version:     "1.12.0",
			Annotations: map[string]string{ArgoCDManagedAnnotation: "true"},
		}},
	}

	argoV2Rel := &release.Release{
		Name:      "argo-v2",
		Namespace: "apps",
		Chart: &chart.Chart{Metadata: &chart.Metadata{
			Name:    "legacy",
			Version: "1.0.0",
			Annotations: map[string]string{
				ArgoCDManagedAnnotation:     "true",
				ArgoCDHelmVersionAnnotation: "v2",
				ArgoCDVersionAnnotation:     "v2.11.0",
			},
		}},
	}
	argoV3Rel := &release.Release{
		Name:      "argo-v3",
		Namespace: "apps",
		Chart: &chart.Chart{Metadata: &chart.Metadata{
			Name:    "modern",
			Version: "2.0.0",
			Annotations: map[string]string{
				ArgoCDManagedAnnotation:     "true",
				ArgoCDHelmVersionAnnotation: "v3",
				ArgoCDVersionAnnotation:     "v2.11.0",
			},
		}},
	}

	out := NewOutputWithHelmReleases([]*release.Release{helmRel, argoRel, argoV2Rel, argoV3Rel})
	out.IncludeAll = true
	require.Len(t, out.HelmReleases, 4)
	assert.Equal(t, SourceHelm, out.HelmReleases[0].Source)
	assert.Equal(t, "3", out.HelmReleases[0].Version)
	assert.Equal(t, "3", out.HelmReleases[0].HelmVersion)
	assert.Equal(t, SourceArgoCD, out.HelmReleases[1].Source)
	assert.Equal(t, "unknown", out.HelmReleases[1].Version)
	assert.Equal(t, "unknown", out.HelmReleases[1].HelmVersion)
	assert.Equal(t, SourceArgoCD, out.HelmReleases[2].Source)
	assert.Equal(t, "v2.11.0", out.HelmReleases[2].Version)
	assert.Equal(t, "2", out.HelmReleases[2].HelmVersion)
	assert.Equal(t, SourceArgoCD, out.HelmReleases[3].Source)
	assert.Equal(t, "v2.11.0", out.HelmReleases[3].Version)
	assert.Equal(t, "3", out.HelmReleases[3].HelmVersion)

	// JSON file
	jsonPath := t.TempDir() + "/out.json"
	require.NoError(t, out.ToFile(jsonPath))
	rawJSON, err := os.ReadFile(jsonPath)
	require.NoError(t, err)
	var decoded Output
	require.NoError(t, json.Unmarshal(rawJSON, &decoded))
	assert.Equal(t, SourceHelm, decoded.HelmReleases[0].Source)
	assert.Equal(t, "3", decoded.HelmReleases[0].Version)
	assert.Equal(t, SourceArgoCD, decoded.HelmReleases[1].Source)
	assert.Equal(t, "unknown", decoded.HelmReleases[1].Version)
	assert.Equal(t, SourceArgoCD, decoded.HelmReleases[2].Source)
	assert.Equal(t, "v2.11.0", decoded.HelmReleases[2].Version)

	// CSV file
	csvPath := t.TempDir() + "/out.csv"
	require.NoError(t, out.ToFile(csvPath))
	f, err := os.Open(csvPath)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	rows, err := csv.NewReader(f).ReadAll()
	require.NoError(t, err)
	require.Len(t, rows, 5)
	assert.Equal(t, []string{"HelmVersion", "Source", "Version"}, rows[0][3:6])
	assert.Equal(t, []string{"3", "helm", "3"}, rows[1][3:6])
	assert.Equal(t, []string{"unknown", "argoCD", "unknown"}, rows[2][3:6])
	assert.Equal(t, []string{"2", "argoCD", "v2.11.0"}, rows[3][3:6])
	assert.Equal(t, []string{"3", "argoCD", "v2.11.0"}, rows[4][3:6])

	// Table stdout
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	out.Print(TableFormat, true, false)
	_ = w.Close()
	os.Stdout = origStdout
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	tableOut := buf.String()
	assert.Contains(t, tableOut, "Source")
	assert.Contains(t, tableOut, "Version")
	assert.Contains(t, tableOut, "argoCD")
	assert.Contains(t, tableOut, "v2.11.0")
}
