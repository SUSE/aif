/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package builtinchart holds the charts the operator carries itself, so a
// Blueprint component can use one without any registry publishing them. Today
// that is aif-overlay: a chart that renders nothing, which lets a component
// consist only of its Kustomize overlay.
package builtinchart

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	// Repo is the reserved chartRepo of built-in charts. It is not a ClusterRepo.
	Repo = "aif-builtin"
	// Overlay is the chart that renders nothing.
	Overlay = "aif-overlay"
)

// charts maps chart name -> version -> Chart.yaml. A version's content must
// never change once released: bump the version instead (the unit test pins it).
var charts = map[string]map[string]string{
	Overlay: {
		"1.0.0": `apiVersion: v2
name: aif-overlay
version: 1.0.0
description: Built into the AI Factory operator. Renders nothing, so a Blueprint component can consist only of its Kustomize overlay.
type: application
`,
	},
}

// IsRepo reports whether name is the reserved built-in repository.
func IsRepo(name string) bool { return name == Repo }

// Versions lists the available versions of a built-in chart, sorted.
func Versions(chart string) []string {
	out := make([]string, 0, len(charts[chart]))
	for v := range charts[chart] {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// Validate checks that chart and version exist in this operator.
func Validate(chart, version string) error {
	versions, ok := charts[chart]
	if !ok {
		names := make([]string, 0, len(charts))
		for n := range charts {
			names = append(names, n)
		}
		sort.Strings(names)
		return fmt.Errorf("repository %q has no chart %q (available: %s)", Repo, chart, strings.Join(names, ", "))
	}
	if _, ok := versions[version]; !ok {
		return fmt.Errorf("repository %q chart %q has no version %q in this operator (available: %s); upgrade the operator or use one of them",
			Repo, chart, version, strings.Join(Versions(chart), ", "))
	}
	return nil
}

// CheckNoValues rejects Helm values for a built-in chart. It renders nothing, so
// values or a valuesFrom source would be ignored without a word.
func CheckNoValues(chart string, hasValues, hasValuesFrom bool) error {
	var what string
	switch {
	case hasValues && hasValuesFrom:
		what = "values and valuesFrom"
	case hasValues:
		what = "values"
	case hasValuesFrom:
		what = "valuesFrom"
	default:
		return nil
	}
	return fmt.Errorf("chart %q renders nothing, so its Helm %s would be ignored; configure the component through its Kustomize overlay instead", chart, what)
}

// Revision identifies a built-in chart's content for fingerprints: the content
// is fixed per name and version.
func Revision(chart, version string) string {
	return Repo + "/" + chart + "@" + version
}

// Archive returns the chart as a .tgz. It is byte-for-byte reproducible, so a
// fingerprint over it does not change between reconciles.
func Archive(chart, version string) ([]byte, error) {
	if err := Validate(chart, version); err != nil {
		return nil, err
	}
	content := charts[chart][version]

	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name:     chart + "/Chart.yaml",
		Typeflag: tar.TypeReg,
		Mode:     0o644,
		Size:     int64(len(content)),
		ModTime:  time.Unix(0, 0),
		Format:   tar.FormatUSTAR,
	}); err != nil {
		return nil, err
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
