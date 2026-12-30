package infra

import (
	"testing"

	"github.com/cockroachdb/helm-charts/tests/e2e/operator"
	"github.com/gruntwork-io/terratest/modules/helm"
	"github.com/gruntwork-io/terratest/modules/k8s"
)

const (
	openShiftChartCloudProvider   = ProviderGCP
	openShiftDefaultClusterDomain = "cluster.local"
)

type openShiftRuntime struct {
	operator.DefaultProviderRuntime
}

func (openShiftRuntime) ChartCloudProvider(_ string) string {
	return openShiftChartCloudProvider
}

func (openShiftRuntime) ClusterDomain(region *operator.Region, index int) string {
	if region != nil && len(region.Clusters) > 1 {
		if domain, ok := operator.CustomDomains[index]; ok {
			return domain
		}
	}
	return openShiftDefaultClusterDomain
}

func (openShiftRuntime) PatchHelmValues(values map[string]string) map[string]string {
	if values == nil {
		values = make(map[string]string)
	}
	values["cockroachdb.crdbCluster.dataStore.volumeClaimTemplate.spec.storageClassName"] = openShiftStorageClassName()
	return values
}

// InstallOperator installs the operator like an OpenShift user does, from its
// OLM bundle if the test asks for it, and from the Helm chart otherwise.
func (openShiftRuntime) InstallOperator(
	t *testing.T, kubectlOptions *k8s.KubectlOptions, cloudRegion string,
) {
	if OpenShiftOperatorFromOLM() {
		InstallOLMOperator(t, kubectlOptions)
		return
	}
	operator.InstallCockroachDBOperator(t, kubectlOptions, cloudRegion, map[string]string{
		"openshiftSCCCompatibility": "true",
	})
}

func (r openShiftRuntime) UninstallOperator(t *testing.T, helmOptions *helm.Options) error {
	if OpenShiftOperatorFromOLM() {
		err := UninstallOLMOperatorE(t, helmOptions.KubectlOptions)
		if err != nil {
			// Callers only log the error, but leftovers break the next test.
			t.Errorf("uninstalling the OLM operator: %v", err)
		}
		return err
	}
	return r.DefaultProviderRuntime.UninstallOperator(t, helmOptions)
}

func (openShiftRuntime) WatchesAllNamespaces() bool {
	return OpenShiftOperatorFromOLM()
}

func (openShiftRuntime) RequirePodSecurity(t *testing.T, kubectlOptions *k8s.KubectlOptions) {
	RequireOpenShiftPodSecurity(t, kubectlOptions)
}

func (openShiftRuntime) HelmDeleteArgs(args []string) []string {
	deleteArgs := append([]string{}, args...)
	return append(deleteArgs, "--no-hooks")
}

var _ operator.ProviderRuntime = openShiftRuntime{}
