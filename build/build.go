/*
Copyright 2021 The Cockroach Authors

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

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"
	"time"

	"github.com/Masterminds/semver/v3"
	"gopkg.in/yaml.v3"
)

const usage = `Usage:
- go run build/build.go bump <crdbversion>                      Bump CRDB version (cockroachdb + legacy charts)
- go run build/build.go bump --chart cockroachdb <crdbversion>  Bump cockroachdb chart for new CRDB version
- go run build/build.go bump --chart cockroachdb helm           Cockroachdb chart-only fix (patch bump, appVersion unchanged)
- go run build/build.go bump --chart operator <version>         Bump operator chart version (version + appVersion)
- go run build/build.go bump helm                               Chart-only fix (patch bump, no appVersion change)
- go run build/build.go generate                                Regenerate files from templates
`

type chartKind int

const (
	chartKindLegacy      chartKind = iota // cockroachdb-legacy/
	chartKindCockroachDB                  // cockroachdb-operator/charts/cockroachdb/
	chartKindOperator                     // cockroachdb-operator/charts/operator/
	chartKindParent                       // cockroachdb-operator/
)

func (k chartKind) String() string {
	return [...]string{"legacy", "cockroachdb", "operator", "parent"}[k]
}

type parsedVersion struct {
	*semver.Version
}
type versions struct {
	Version    parsedVersion `yaml:"version"`
	AppVersion parsedVersion `yaml:"appVersion"`
}

type templateArgs struct {
	Version              string
	AppVersion           string
	OperatorVersion      string
	OperatorImageVersion string
	CockroachDBVersion   string
}

type crdbReleaseMetadata struct {
	PreviousVersion         string
	Version                 string
	Date                    string
	LegacyChartVersion      string
	CockroachDBChartVersion string
	UpdateLegacy            bool
}

// operatorImages are the images in images.txt that share the operator's version.
var operatorImages = []string{"cockroachdb-operator-v2", "cockroachdb-init-container", "cockroachdb-cert-reloader"}

var crdbImageReference = regexp.MustCompile(`cockroachdb/cockroach:v[0-9A-Za-z][0-9A-Za-z.+-]*`)

// UnmarshalYAML implements the Unmarshaller interface for the version fields
func (v *parsedVersion) UnmarshalYAML(value *yaml.Node) error {
	version, err := semver.NewVersion(value.Value)
	if err != nil {
		return fmt.Errorf("cannot parse version %s: %w", value.Value, err)
	}
	v.Version = version
	return err
}

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(1)
	}

	switch os.Args[1] {
	case "bump":
		if len(os.Args) < 3 {
			fmt.Print(usage)
			os.Exit(1)
		}

		chartTarget := ""
		version := ""

		if os.Args[2] == "--chart" {
			if len(os.Args) < 5 {
				fmt.Print(usage)
				os.Exit(1)
			}
			chartTarget = os.Args[3]
			version = os.Args[4]
		} else {
			version = os.Args[2]
		}

		if err := validateChartTarget(chartTarget); err != nil {
			fmt.Fprintf(os.Stderr, "%s\n", err)
			os.Exit(1)
		}

		if err := generate(chartTarget, version); err != nil {
			fmt.Fprintf(os.Stderr, "cannot run: %s", err)
			os.Exit(1)
		}
	case "generate":
		if err := generate("", ""); err != nil {
			fmt.Fprintf(os.Stderr, "cannot run: %s", err)
			os.Exit(1)
		}
	default:
		fmt.Print(usage)
		os.Exit(1)
	}
}

var chartPaths = map[chartKind]string{
	chartKindLegacy:      "cockroachdb-legacy/Chart.yaml",
	chartKindCockroachDB: "cockroachdb-operator/charts/cockroachdb/Chart.yaml",
	chartKindOperator:    "cockroachdb-operator/charts/operator/Chart.yaml",
	chartKindParent:      "cockroachdb-operator/Chart.yaml",
}

func validateChartTarget(target string) error {
	switch target {
	case "", "cockroachdb", "operator":
		return nil
	default:
		return fmt.Errorf("unknown chart target %q, must be 'cockroachdb' or 'operator'", target)
	}
}

func validateNoDowngrade(current, proposed *semver.Version, component string) error {
	if proposed.LessThan(current) {
		return fmt.Errorf("cannot downgrade %s from %s to %s", component, current, proposed)
	}
	return nil
}

func chartKindFromPath(relPath string) chartKind {
	normalized := filepath.ToSlash(relPath)
	switch {
	case strings.HasPrefix(normalized, "cockroachdb-operator/charts/operator"):
		return chartKindOperator
	case strings.HasPrefix(normalized, "cockroachdb-operator/charts/cockroachdb"):
		return chartKindCockroachDB
	case strings.HasPrefix(normalized, "cockroachdb-operator"):
		return chartKindParent
	default:
		return chartKindLegacy
	}
}

func generate(chartTarget, version string) error {
	const templatesDir = "build/templates"
	const outputDir = "."

	dirInfo, err := os.Stat(templatesDir)
	if err != nil {
		return fmt.Errorf("cannot stat templates directory: %w", err)
	}
	if !dirInfo.IsDir() {
		return fmt.Errorf("%s is not a directory", templatesDir)
	}
	previousCockroachDBChart, err := getVersions(chartPaths[chartKindCockroachDB])
	if err != nil {
		return fmt.Errorf("cannot read current cockroachdb chart: %w", err)
	}

	allArgs, err := computeAllArgs(chartTarget, version)
	if err != nil {
		return fmt.Errorf("cannot compute chart versions: %w", err)
	}

	if err := filepath.Walk(templatesDir, func(filePath string, fileInfo os.FileInfo, e error) error {
		if e != nil {
			return e
		}
		if !fileInfo.Mode().IsRegular() {
			return nil
		}

		dir := filepath.Dir(filePath)
		fileName := filepath.Base(filePath)
		relDir, err := filepath.Rel(templatesDir, dir)
		if err != nil {
			return err
		}
		destDir := filepath.Join(outputDir, relDir)
		destFile := filepath.Join(destDir, fileInfo.Name())

		kind := chartKindFromPath(relDir)
		args := allArgs[kind]

		doNotEditStatement := fmt.Sprintf("# Generated file, DO NOT EDIT. Source: %s\n", filePath)
		if fileName == "README.md" {
			doNotEditStatement = fmt.Sprintf("<!--- Generated file, DO NOT EDIT. Source: %s --->\n", filePath)
		}
		if err := processTemplate(
			filePath,
			destFile,
			args,
			doNotEditStatement,
		); err != nil {
			return fmt.Errorf("cannot process %s -> %s: %w", filePath, destFile, err)
		}

		return nil
	}); err != nil {
		return err
	}

	if err := updateOperatorImageReferences(outputDir, allArgs[chartKindOperator].OperatorImageVersion); err != nil {
		return err
	}

	newCRDBVersion := allArgs[chartKindCockroachDB].AppVersion
	if version == "" || version == "helm" || chartTarget == "operator" ||
		newCRDBVersion == previousCockroachDBChart.AppVersion.Original() {
		return nil
	}

	releaseDate, err := resolveReleaseDate(os.Getenv("CRDB_RELEASE_DATE"), time.Now())
	if err != nil {
		return err
	}
	return updateCRDBReleaseMetadata(outputDir, crdbReleaseMetadata{
		PreviousVersion:         previousCockroachDBChart.AppVersion.Original(),
		Version:                 newCRDBVersion,
		Date:                    releaseDate,
		LegacyChartVersion:      allArgs[chartKindLegacy].Version,
		CockroachDBChartVersion: allArgs[chartKindCockroachDB].Version,
		UpdateLegacy:            chartTarget == "",
	})
}

func resolveReleaseDate(value string, now time.Time) (string, error) {
	if value == "" {
		return now.UTC().Format(time.DateOnly), nil
	}
	if _, err := time.Parse(time.DateOnly, value); err != nil {
		return "", fmt.Errorf("invalid CRDB_RELEASE_DATE %q, expected YYYY-MM-DD: %w", value, err)
	}
	return value, nil
}

func updateCRDBReleaseMetadata(root string, release crdbReleaseMetadata) error {
	v2Entry := fmt.Sprintf(
		"## [%s] — %s\n### Changed\n- Updated the default CockroachDB image version from `%s` to `%s`.\n",
		release.CockroachDBChartVersion, release.Date,
		"v"+release.PreviousVersion, "v"+release.Version,
	)
	if err := prependChangelogEntry(
		filepath.Join(root, "cockroachdb-operator/charts/cockroachdb/CHANGELOG.md"),
		fmt.Sprintf("## [%s] — %s", release.CockroachDBChartVersion, release.Date),
		v2Entry,
	); err != nil {
		return err
	}

	if release.UpdateLegacy {
		legacyEntry := fmt.Sprintf(
			"## [%s] %s\n### Changed\n  - Updated the default CockroachDB image version from `%s` to `%s`.\n",
			release.LegacyChartVersion, release.Date,
			"v"+release.PreviousVersion, "v"+release.Version,
		)
		if err := prependChangelogEntry(
			filepath.Join(root, "cockroachdb-legacy/CHANGELOG.md"),
			fmt.Sprintf("## [%s] %s", release.LegacyChartVersion, release.Date),
			legacyEntry,
		); err != nil {
			return err
		}
	}

	return updateCRDBImageReferences(root, release.Version)
}

func prependChangelogEntry(path, heading, entry string) error {
	contents, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("cannot read changelog %s: %w", path, err)
	}
	if strings.Contains(string(contents), heading+"\n") {
		return nil
	}

	marker := []byte("\n## [")
	entryIndex := bytes.Index(contents, marker)
	var updated []byte
	if entryIndex == -1 {
		updated = append(bytes.TrimRight(contents, "\n"), '\n', '\n')
		updated = append(updated, entry...)
	} else {
		entryIndex++
		updated = append(updated, contents[:entryIndex]...)
		updated = append(updated, entry...)
		updated = append(updated, '\n')
		updated = append(updated, contents[entryIndex:]...)
	}

	fileInfo, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("cannot stat changelog %s: %w", path, err)
	}
	if err := os.WriteFile(path, updated, fileInfo.Mode()); err != nil {
		return fmt.Errorf("cannot write changelog %s: %w", path, err)
	}
	return nil
}

func updateCRDBImageReferences(root, version string) error {
	paths := []string{filepath.Join(root, "cockroachdb-operator/images.txt")}
	examplePaths, err := filepath.Glob(filepath.Join(
		root, "cockroachdb-operator/charts/operator/manifests/examples/crdb/*.yaml",
	))
	if err != nil {
		return fmt.Errorf("cannot list CockroachDB example manifests: %w", err)
	}
	paths = append(paths, examplePaths...)

	replacement := []byte("cockroachdb/cockroach:v" + version)
	updatedReferences := 0
	for _, path := range paths {
		contents, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("cannot read CockroachDB image reference file %s: %w", path, err)
		}
		matches := crdbImageReference.FindAllIndex(contents, -1)
		if len(matches) == 0 {
			continue
		}
		updatedReferences += len(matches)
		updated := crdbImageReference.ReplaceAll(contents, replacement)
		fileInfo, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("cannot stat CockroachDB image reference file %s: %w", path, err)
		}
		if err := os.WriteFile(path, updated, fileInfo.Mode()); err != nil {
			return fmt.Errorf("cannot write CockroachDB image reference file %s: %w", path, err)
		}
	}
	if updatedReferences == 0 {
		return fmt.Errorf("no release-owned CockroachDB image references found")
	}
	return nil
}

// updateOperatorImageReferences sets the version of the operator images in images.txt,
// which has no template.
func updateOperatorImageReferences(root, version string) error {
	path := filepath.Join(root, "cockroachdb-operator/images.txt")
	contents, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("cannot read image list %s: %w", path, err)
	}
	updated := contents
	for _, image := range operatorImages {
		reference := regexp.MustCompile(`cockroachdb/` + image + `:v[0-9A-Za-z.+-]+`)
		if !reference.Match(updated) {
			return fmt.Errorf("image list %s has no %s image", path, image)
		}
		updated = reference.ReplaceAll(updated, []byte("cockroachdb/"+image+":v"+version))
	}
	if bytes.Equal(updated, contents) {
		return nil
	}
	fileInfo, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("cannot stat image list %s: %w", path, err)
	}
	if err := os.WriteFile(path, updated, fileInfo.Mode()); err != nil {
		return fmt.Errorf("cannot write image list %s: %w", path, err)
	}
	return nil
}

func computeAllArgs(chartTarget, version string) (map[chartKind]templateArgs, error) {
	result := make(map[chartKind]templateArgs)

	legacyChart, err := getVersions(chartPaths[chartKindLegacy])
	if err != nil {
		return nil, fmt.Errorf("cannot read legacy chart: %w", err)
	}
	cockroachdbChart, err := getVersions(chartPaths[chartKindCockroachDB])
	if err != nil {
		return nil, fmt.Errorf("cannot read cockroachdb chart: %w", err)
	}
	operatorChart, err := getVersions(chartPaths[chartKindOperator])
	if err != nil {
		return nil, fmt.Errorf("cannot read operator chart: %w", err)
	}

	if version == "" {
		result[chartKindLegacy] = templateArgs{
			Version:    legacyChart.Version.String(),
			AppVersion: legacyChart.AppVersion.String(),
		}
		result[chartKindCockroachDB] = templateArgs{
			Version:    cockroachdbChart.Version.String(),
			AppVersion: cockroachdbChart.AppVersion.String(),
		}
		result[chartKindOperator] = templateArgs{
			Version:    operatorChart.Version.String(),
			AppVersion: operatorChart.AppVersion.String(),
		}
	} else if chartTarget == "operator" {
		newVersion := strings.TrimPrefix(version, "v")
		newVer, err := semver.NewVersion(newVersion)
		if err != nil {
			return nil, fmt.Errorf("cannot parse operator version %s: %w", version, err)
		}
		if err := validateNoDowngrade(operatorChart.Version.Version, newVer, "operator chart"); err != nil {
			return nil, err
		}
		result[chartKindOperator] = templateArgs{
			Version:    newVersion,
			AppVersion: newVersion,
		}
		result[chartKindCockroachDB] = templateArgs{
			Version:    cockroachdbChart.Version.String(),
			AppVersion: cockroachdbChart.AppVersion.String(),
		}
		result[chartKindLegacy] = templateArgs{
			Version:    legacyChart.Version.String(),
			AppVersion: legacyChart.AppVersion.String(),
		}
	} else {
		crdbVersion := cockroachdbChart.AppVersion.Version
		if version != "helm" {
			crdbVersion, err = semver.NewVersion(strings.TrimPrefix(version, "v"))
			if err != nil {
				return nil, fmt.Errorf("cannot parse CRDB version %s: %w", version, err)
			}
			if err := validateNoDowngrade(cockroachdbChart.AppVersion.Version, crdbVersion, "CRDB version"); err != nil {
				return nil, err
			}
		}

		newCockroachDBVersion, err := bumpCockroachDBChart(cockroachdbChart, crdbVersion)
		if err != nil {
			return nil, fmt.Errorf("cannot bump cockroachdb chart: %w", err)
		}
		result[chartKindCockroachDB] = templateArgs{
			Version:    newCockroachDBVersion,
			AppVersion: crdbVersion.Original(),
		}

		// Legacy chart only bumps in compat mode (no --chart flag).
		if chartTarget == "" {
			newLegacyVersion, err := bumpLegacyChart(legacyChart, crdbVersion)
			if err != nil {
				return nil, fmt.Errorf("cannot bump legacy chart: %w", err)
			}
			result[chartKindLegacy] = templateArgs{
				Version:    newLegacyVersion,
				AppVersion: crdbVersion.Original(),
			}
		} else {
			result[chartKindLegacy] = templateArgs{
				Version:    legacyChart.Version.String(),
				AppVersion: legacyChart.AppVersion.String(),
			}
		}

		result[chartKindOperator] = templateArgs{
			Version:    operatorChart.Version.String(),
			AppVersion: operatorChart.AppVersion.String(),
		}
	}

	operatorImageVersion := result[chartKindOperator].AppVersion
	for kind, args := range result {
		args.OperatorImageVersion = operatorImageVersion
		result[kind] = args
	}

	result[chartKindParent] = templateArgs{
		Version:              result[chartKindCockroachDB].Version,
		AppVersion:           result[chartKindCockroachDB].AppVersion,
		OperatorVersion:      result[chartKindOperator].Version,
		OperatorImageVersion: operatorImageVersion,
		CockroachDBVersion:   result[chartKindCockroachDB].Version,
	}

	return result, nil
}

func processTemplate(
	templateFile string, outputFile string, args templateArgs, header string,
) error {
	t, err := template.ParseFiles(templateFile)
	if err != nil {
		return fmt.Errorf("failed to parse template %s: %w", templateFile, err)
	}
	var buf bytes.Buffer
	err = t.Execute(&buf, args)
	if err != nil {
		return fmt.Errorf("cannot execute template: %w", err)
	}
	fileInfo, err := os.Stat(templateFile)
	if err != nil {
		return fmt.Errorf("cannot stat %s: %w", templateFile, err)
	}
	if err := os.WriteFile(outputFile, []byte(header+buf.String()), fileInfo.Mode()); err != nil {
		return fmt.Errorf("cannot write file: %w", err)
	}
	return nil
}

// Locked major.minor: chart major.minor follows CRDB, patch increments independently.
func bumpCockroachDBChart(chart versions, newCRDBVersion *semver.Version) (string, error) {
	if chart.AppVersion.Major() != newCRDBVersion.Major() || chart.AppVersion.Minor() != newCRDBVersion.Minor() {
		return fmt.Sprintf("%d.%d.0", newCRDBVersion.Major(), newCRDBVersion.Minor()), nil
	}
	nextPatch := chart.Version.IncPatch()
	return nextPatch.Original(), nil
}

// Preserves old statefulset chart behavior: major bump on CRDB major.minor change.
func bumpLegacyChart(chart versions, newCRDBVersion *semver.Version) (string, error) {
	if chart.AppVersion.Major() != newCRDBVersion.Major() || chart.AppVersion.Minor() != newCRDBVersion.Minor() {
		nextMajor := chart.Version.IncMajor()
		return fmt.Sprintf("%d.0.0", nextMajor.Major()), nil
	}
	nextPatch := chart.Version.IncPatch()
	return nextPatch.Original(), nil
}

func getVersions(chartPath string) (versions, error) {
	chartContents, err := os.ReadFile(chartPath)
	if err != nil {
		return versions{}, fmt.Errorf("cannot open chart file %s: %w", chartPath, err)
	}
	var chart versions
	if err := yaml.Unmarshal(chartContents, &chart); err != nil {
		return versions{}, fmt.Errorf("cannot unmarshal %s: %w", chartPath, err)
	}
	return chart, nil
}
