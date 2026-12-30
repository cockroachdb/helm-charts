package infra

import "github.com/cockroachdb/helm-charts/tests/e2e/operator"

const azureDefaultClusterDomain = "cluster.local"

type azureRuntime struct {
	operator.DefaultProviderRuntime
}

func (azureRuntime) ClusterDomain(_ *operator.Region, index int) string {
	if domain, ok := operator.CustomDomains[index]; ok {
		return domain
	}
	return azureDefaultClusterDomain
}

func (azureRuntime) PatchHelmValues(values map[string]string) map[string]string {
	if values == nil {
		values = make(map[string]string)
	}
	values["cockroachdb.crdbCluster.podTemplate.spec.terminationGracePeriodSeconds"] = "30"
	return values
}

var _ operator.ProviderRuntime = azureRuntime{}
