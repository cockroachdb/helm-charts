package infra

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/helm-charts/tests/e2e/operator"
	"github.com/gruntwork-io/terratest/modules/k8s"
	"github.com/gruntwork-io/terratest/modules/shell"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	envOpenShiftOperatorBundleImage     = "OPENSHIFT_OPERATOR_BUNDLE_IMAGE"
	envOpenShiftOperatorFromOperatorHub = "OPENSHIFT_OPERATOR_FROM_OPERATORHUB"
	openShiftOperatorPackage            = "cockroachdb-operator-v2"
)

// openShiftOperatorBundleImage returns the operator bundle to test, if any.
func openShiftOperatorBundleImage() string {
	return strings.TrimSpace(os.Getenv(envOpenShiftOperatorBundleImage))
}

// OpenShiftOperatorFromOLM is true if the operator comes from its OLM bundle, and
// false if it comes from the Helm chart.
func OpenShiftOperatorFromOLM() bool {
	return openShiftOperatorBundleImage() != "" || parseBoolEnv(envOpenShiftOperatorFromOperatorHub)
}

// InstallOLMOperator installs the operator through OLM. A bundle image is used
// directly, so a bundle can be tested before it is in OperatorHub.
func InstallOLMOperator(t *testing.T, kubectlOptions *k8s.KubectlOptions) {
	t.Helper()
	if image := openShiftOperatorBundleImage(); image != "" {
		require.NoError(t, runOperatorSDK(t, kubectlOptions, "run", "bundle", image,
			"--security-context-config=restricted", "--timeout=10m"))
	} else {
		InstallFromOperatorHub(t, kubectlOptions, openShiftOperatorPackage)
	}
	operator.WaitForCockroachDBOperator(t, kubectlOptions)
}

// UninstallOLMOperatorE removes the operator and its CRDs. OLM doesn't know the
// webhooks that the operator creates itself, so delete them too.
func UninstallOLMOperatorE(t *testing.T, kubectlOptions *k8s.KubectlOptions) error {
	t.Helper()
	var err error
	if openShiftOperatorBundleImage() != "" {
		err = runOperatorSDK(t, kubectlOptions, "cleanup", openShiftOperatorPackage, "--timeout=5m")
	} else {
		// operator-sdk would also delete the catalog that comes with OpenShift.
		err = UninstallFromOperatorHubE(t, kubectlOptions, openShiftOperatorPackage, true)
	}
	return errors.Join(err, DeleteOperatorWebhooksE(t, kubectlOptions, ""))
}

// DeleteOperatorWebhooksE deletes the webhooks an uninstalled operator leaves
// behind. The suffix is "-<namespace>" for an operator with watchNamespaces.
func DeleteOperatorWebhooksE(t *testing.T, kubectlOptions *k8s.KubectlOptions, suffix string) error {
	t.Helper()
	return k8s.RunKubectlE(t, kubectlOptions, "delete", "--ignore-not-found=true", "--timeout=5m",
		"validatingwebhookconfiguration/cockroach-webhook-config"+suffix,
		"mutatingwebhookconfiguration/cockroach-mutating-webhook-config"+suffix)
}

// runOperatorSDK runs operator-sdk against the context of kubectlOptions. The
// tool has no context flag, so give it a kubeconfig with that context selected.
func runOperatorSDK(t *testing.T, kubectlOptions *k8s.KubectlOptions, args ...string) error {
	t.Helper()
	config, err := clientcmd.LoadFromFile(kubectlOptions.ConfigPath)
	if err != nil {
		return err
	}
	config.CurrentContext = kubectlOptions.ContextName
	kubeConfigPath := filepath.Join(t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(*config, kubeConfigPath); err != nil {
		return err
	}
	return shell.RunCommandE(t, shell.Command{
		Command: "operator-sdk",
		Args:    append(args, "--kubeconfig="+kubeConfigPath, "--namespace="+kubectlOptions.Namespace),
	})
}
