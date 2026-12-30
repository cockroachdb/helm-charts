package infra

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gruntwork-io/terratest/modules/k8s"
	"github.com/stretchr/testify/require"
)

// fakeKubectl logs each call and prints the output of the first pattern in the
// arguments. Calls that contain a failing pattern exit with an error. It returns a
// function that reads the deleted resources.
func fakeKubectl(t *testing.T, outputs map[string]string, failing ...string) func() []string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "commands")
	script := "#!/bin/sh\necho \"$*\" >> '" + log + "'\ncase \"$*\" in\n"
	for _, pattern := range failing {
		script += "*'" + pattern + "'*) exit 1;;\n"
	}
	for pattern, output := range outputs {
		script += "*'" + pattern + "'*) printf '" + output + "';;\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script+"esac\n"), 0755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() []string {
		commands, err := os.ReadFile(log)
		require.NoError(t, err)
		var deleted []string
		for line := range strings.Lines(string(commands)) {
			if _, target, ok := strings.Cut(strings.TrimSpace(line), "--timeout=5m "); ok {
				deleted = append(deleted, target)
			}
		}
		return deleted
	}
}

func TestOpenShiftOperatorFromOLM(t *testing.T) {
	for _, tc := range []struct {
		name, bundleImage, fromOperatorHub string
		want                               bool
	}{
		{name: "Helm chart by default"},
		{name: "Helm chart if turned off", fromOperatorHub: "false"},
		{name: "bundle image", bundleImage: "example.com/bundle:v1", want: true},
		{name: "OperatorHub", fromOperatorHub: "true", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envOpenShiftOperatorBundleImage, tc.bundleImage)
			t.Setenv(envOpenShiftOperatorFromOperatorHub, tc.fromOperatorHub)
			require.Equal(t, tc.want, OpenShiftOperatorFromOLM())
		})
	}
}

func TestUninstallFromOperatorHub(t *testing.T) {
	const name = openShiftOperatorPackage
	installed := map[string]string{
		"{.status.installedCSV}":                          "operator.v1",
		"{.spec.customresourcedefinitions.owned[*].name}": "clusters.example.com nodes.example.com",
	}
	for _, tc := range []struct {
		name       string
		outputs    map[string]string
		deleteCRDs bool
		want       []string
	}{
		{
			name: "keeps CRDs", outputs: installed,
			want: []string{subscriptionResource + " " + name, csvResource + " operator.v1",
				"operatorgroups.operators.coreos.com " + name},
		},
		{
			name: "deletes CRDs before the operator", outputs: installed, deleteCRDs: true,
			want: []string{subscriptionResource + " " + name, "crd clusters.example.com nodes.example.com",
				csvResource + " operator.v1", "operatorgroups.operators.coreos.com " + name},
		},
		{
			name: "nothing installed", deleteCRDs: true,
			want: []string{subscriptionResource + " " + name, "operatorgroups.operators.coreos.com " + name},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deleted := fakeKubectl(t, tc.outputs)
			require.NoError(t, UninstallFromOperatorHubE(t, k8s.NewKubectlOptions("", "", "default"), name, tc.deleteCRDs))
			require.Equal(t, tc.want, deleted())
		})
	}
}

// TestUninstallOLMOperatorContinuesAfterError checks that a stuck CRD doesn't leave the
// operator or its webhooks behind. They reject every change and break the next test.
func TestUninstallOLMOperatorContinuesAfterError(t *testing.T) {
	t.Setenv(envOpenShiftOperatorBundleImage, "")
	deleted := fakeKubectl(t, map[string]string{
		"{.status.installedCSV}":                          "operator.v1",
		"{.spec.customresourcedefinitions.owned[*].name}": "clusters.example.com",
	}, "crd clusters.example.com")

	require.Error(t, UninstallOLMOperatorE(t, k8s.NewKubectlOptions("", "", "default")))
	require.Equal(t, []string{
		subscriptionResource + " " + openShiftOperatorPackage,
		"crd clusters.example.com",
		csvResource + " operator.v1",
		"operatorgroups.operators.coreos.com " + openShiftOperatorPackage,
		"validatingwebhookconfiguration/cockroach-webhook-config mutatingwebhookconfiguration/cockroach-mutating-webhook-config",
	}, deleted())
}
