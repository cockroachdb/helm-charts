package operator

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gruntwork-io/terratest/modules/helm"
	"github.com/gruntwork-io/terratest/modules/k8s"
	"github.com/gruntwork-io/terratest/modules/retry"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

const defaultClusterDomain = "cluster.local"

// ProviderRuntime lets a provider adjust chart install and cleanup behavior
// without leaking provider-specific rules into the shared Region workflow.
type ProviderRuntime interface {
	ChartCloudProvider(provider string) string
	ClusterDomain(region *Region, index int) string
	PatchHelmValues(values map[string]string) map[string]string
	ConfigureNamespace(t *testing.T, kubectlOptions *k8s.KubectlOptions, namespace string)
	HelmDeleteArgs(args []string) []string
	CleanupNamespace(t *testing.T, kubectlOptions *k8s.KubectlOptions, namespace string)
	InstallOperator(t *testing.T, kubectlOptions *k8s.KubectlOptions, cloudRegion string)
	UninstallOperator(t *testing.T, helmOptions *helm.Options) error
	// WatchesAllNamespaces is true if the installed operator can't be scoped.
	WatchesAllNamespaces() bool
	// RequirePodSecurity checks the identity of the CockroachDB pods.
	RequirePodSecurity(t *testing.T, kubectlOptions *k8s.KubectlOptions)
}

// DefaultProviderRuntime installs the charts unchanged. Providers embed it and
// override what differs.
type DefaultProviderRuntime struct{}

func (DefaultProviderRuntime) ChartCloudProvider(provider string) string {
	return provider
}

func (DefaultProviderRuntime) ClusterDomain(_ *Region, index int) string {
	if domain, ok := CustomDomains[index]; ok {
		return domain
	}
	return defaultClusterDomain
}

func (DefaultProviderRuntime) PatchHelmValues(values map[string]string) map[string]string {
	return values
}

func (DefaultProviderRuntime) ConfigureNamespace(_ *testing.T, _ *k8s.KubectlOptions, _ string) {
}

func (DefaultProviderRuntime) HelmDeleteArgs(args []string) []string {
	return args
}

func (DefaultProviderRuntime) CleanupNamespace(_ *testing.T, _ *k8s.KubectlOptions, _ string) {
}

func (DefaultProviderRuntime) InstallOperator(
	t *testing.T, kubectlOptions *k8s.KubectlOptions, cloudRegion string,
) {
	InstallCockroachDBOperator(t, kubectlOptions, cloudRegion, nil)
}

func (DefaultProviderRuntime) UninstallOperator(t *testing.T, helmOptions *helm.Options) error {
	return HelmDeleteWithRetryE(t, helmOptions, operatorReleaseName, true)
}

func (DefaultProviderRuntime) WatchesAllNamespaces() bool {
	return false
}

func (DefaultProviderRuntime) RequirePodSecurity(_ *testing.T, _ *k8s.KubectlOptions) {
}

func (r *Region) runtime() ProviderRuntime {
	if r.providerRuntime != nil {
		return r.providerRuntime
	}
	return DefaultProviderRuntime{}
}

func (r *Region) chartCloudProvider() string {
	return r.runtime().ChartCloudProvider(r.Provider)
}

func (r *Region) clusterDomain(index int) string {
	return r.runtime().ClusterDomain(r, index)
}

func (r *Region) prepareNamespace(t *testing.T, kubectlOptions *k8s.KubectlOptions, namespace string) {
	if !r.shouldRetryKubernetesAction(kubectlOptions) {
		k8s.CreateNamespace(t, kubectlOptions, namespace)
		r.runtime().ConfigureNamespace(t, kubectlOptions, namespace)
		return
	}

	_, err := retry.DoWithRetryE(t, "create namespace "+namespace, 12, 5*time.Second, func() (string, error) {
		err := k8s.CreateNamespaceE(t, kubectlOptions, namespace)
		if apierrors.IsAlreadyExists(err) {
			return "", nil
		}
		return "", err
	})
	require.NoError(t, err)
	r.runtime().ConfigureNamespace(t, kubectlOptions, namespace)
}

func (r *Region) shouldRetryKubernetesAction(opts *k8s.KubectlOptions) bool {
	if strings.EqualFold(strings.TrimSpace(r.Provider), "azure") {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("PROVIDER")), "azure") {
		return true
	}
	return opts != nil && strings.HasPrefix(opts.ContextName, "azure-")
}

func (r *Region) CockroachDBHelmValues(index int, values map[string]string) map[string]string {
	if values == nil {
		values = make(map[string]string)
	}
	if _, ok := values["cockroachdb.clusterDomain"]; !ok {
		values["cockroachdb.clusterDomain"] = r.clusterDomain(index)
	}
	return r.runtime().PatchHelmValues(PatchHelmValues(values))
}

func (r *Region) helmDeleteArgs(args ...string) []string {
	return r.runtime().HelmDeleteArgs(args)
}

func (r *Region) cleanupNamespace(t *testing.T, kubectlOptions *k8s.KubectlOptions, namespace string) {
	r.runtime().CleanupNamespace(t, kubectlOptions, namespace)
}
