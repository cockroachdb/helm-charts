package operator

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/helm-charts/tests/e2e/coredns"
	"github.com/cockroachdb/helm-charts/tests/e2e/operator/encryption"
	"github.com/cockroachdb/helm-charts/tests/testutil"
	"github.com/gruntwork-io/terratest/modules/helm"
	"github.com/gruntwork-io/terratest/modules/k8s"
	"github.com/gruntwork-io/terratest/modules/random"
	"github.com/gruntwork-io/terratest/modules/retry"
	"github.com/gruntwork-io/terratest/modules/shell"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

const (
	TestDBName            = "testdb"
	Namespace             = "cockroach-ns"
	LabelSelector         = "app=cockroachdb"
	OperatorLabelSelector = "app=cockroach-operator"
	testOperatorRegistry  = "us-docker.pkg.dev/releases-prod/self-hosted"
	testOperatorRepo      = "cockroachdb-operator"
	testInitContainerRepo = "init-container"
	testInotifywaitRepo   = "inotifywait"
)

var (
	Clusters      = []string{"chart-testing-cluster-0", "chart-testing-cluster-1"}
	CustomDomains = map[int]string{
		0: "cluster1.local",
		1: "cluster2.local",
	}

	operatorReleaseName    = "cockroachdb-operator"
	customCASecret         = "cockroachdb-ca-secret"
	ReleaseName            = "cockroachdb"
	CockroachContainerName = "cockroachdb"

	helmExtraArgs = map[string][]string{
		"install": {
			"--wait",
			"--debug",
		},
	}

	transientHelmErrorMarkers = []string{
		"Bad Gateway",
		"Client.Timeout",
		"EOF",
		"retry helm install after cleaning up existing release",
		"IncompleteCertChain",
		"SSL_INCOMPLETE_CHAIN",
		"TLS handshake timeout",
		"connection reset",
		"context deadline exceeded",
		"could not get apiVersions",
		"i/o timeout",
		"server was unable to return a response",
		"unexpected EOF",
	}
)

type Region struct {
	// IsCertManager is true if the cockroachdb cluster is using cert-manager.
	IsCertManager bool
	// NodeCount is the desired CockroachDB nodes in the region.
	NodeCount int
	// Namespace stores mapping between cluster name and namespace.
	Namespace    map[string]string
	ReusingInfra bool
	// Clients store the k8s client for each cluster
	// needed for performing k8s operations on k8s objects.
	Clients               map[string]client.Client
	Clusters              []string
	CorednsClusterOptions map[string]coredns.CoreDNSClusterOption
	Provider              string
	RegionCodes           []string

	VirtualClusterModeStandby bool
	IsOperatorInstalled       bool

	// OperatorNamespace tracks the namespace in which the operator was installed,
	// keyed by cluster name.
	OperatorNamespace map[string]string

	encryptionProvider    encryption.Provider
	encryptionInfraSetup  bool
	encryptionCleanupFunc func()
	providerRuntime       ProviderRuntime
}

func (r *Region) SetEncryptionProvider(p encryption.Provider) {
	r.encryptionProvider = p
}

func (r *Region) SetProviderRuntime(runtime ProviderRuntime) {
	r.providerRuntime = runtime
}

func (r *Region) CleanupEncryptionInfra() {
	if r.encryptionCleanupFunc != nil {
		r.encryptionCleanupFunc()
		r.encryptionCleanupFunc = nil
		r.encryptionInfraSetup = false
	}
}

func (r *Region) EncryptionOverridesFromProvider() map[string]interface{} {
	if r.encryptionProvider == nil {
		return map[string]interface{}{}
	}
	cfg := r.encryptionProvider.GetEncryptionPlatformConfig()
	overrides := map[string]interface{}{"platform": cfg.Platform}
	if cfg.RequiresCredentialsSecret {
		overrides["cmekCredentialsSecretName"] = cfg.DefaultCredentialsSecretName
	}
	return overrides
}

// InstallCharts Installs both Operator and CockroachDB charts by providing custom CA secret
// which is generated through cockroach binary, It also
// verifies whether relevant services are up and running.
func (r *Region) InstallCharts(t *testing.T, cluster string, index int) {
	var crdbOp map[string]string
	// Get the current context name.
	kubeConfig, rawConfig := r.GetCurrentContext(t)

	// Get helm chart paths.
	helmChartPath, _ := HelmChartPaths()

	// Verify if a cluster exists in the contexts.
	if _, ok := rawConfig.Contexts[cluster]; !ok {
		t.Fatal()
	}
	rawConfig.CurrentContext = cluster

	// Setup kubectl options for this cluster.
	kubectlOptions := k8s.NewKubectlOptions(cluster, kubeConfig, r.Namespace[cluster])
	certManagerK8sOptions := k8s.NewKubectlOptions(cluster, kubeConfig, testutil.CertManagerNamespace)

	// Create a namespace.
	r.prepareNamespace(t, kubectlOptions, r.Namespace[cluster])

	if r.IsCertManager {
		testutil.InstallCertManager(t, certManagerK8sOptions)
		testutil.InstallTrustManager(t, certManagerK8sOptions, r.Namespace[cluster])
		testutil.CreateSelfSignedIssuer(t, kubectlOptions, r.Namespace[cluster])
		testutil.CreateSelfSignedCertificate(t, kubectlOptions, r.Namespace[cluster])
		testutil.CreateCAIssuer(t, kubectlOptions, r.Namespace[cluster])
		testutil.CreateBundle(t, kubectlOptions, testutil.CASecretName, testutil.CAConfigMapName)
	} else {
		// create CA Secret.
		err := k8s.RunKubectlE(t, kubectlOptions, "create", "secret", "generic", customCASecret, "--from-file=ca.crt",
			"--from-file=ca.key")
		require.NoError(t, err)
	}

	// Setup kubectl options for this cluster.
	kubectlOptions = k8s.NewKubectlOptions(cluster, kubeConfig, r.Namespace[cluster])
	if !r.IsOperatorInstalled {
		r.runtime().InstallOperator(t, kubectlOptions, r.RegionCodes[index])
	}

	if r.IsCertManager {
		crdbOp = r.CockroachDBHelmValues(index, map[string]string{
			"cockroachdb.tls.enabled":                 "true",
			"cockroachdb.tls.selfSigner.enabled":      "false",
			"cockroachdb.tls.certManager.enabled":     "true",
			"cockroachdb.tls.certManager.issuer.name": testutil.CAIssuerName,
			"cockroachdb.tls.certManager.caConfigMap": testutil.CAConfigMapName,
		})
	} else {
		crdbOp = r.CockroachDBHelmValues(index, map[string]string{
			"cockroachdb.tls.enabled":               "true",
			"cockroachdb.tls.selfSigner.caProvided": "true",
			"cockroachdb.tls.selfSigner.caSecret":   customCASecret,
		})
	}
	// E2E tests still wait for pod readiness and replication health before the
	// next restart, so the inter-node pause can be kept short.
	crdbOp["cockroachdb.crdbCluster.rollingRestartDelay"] = "10s"

	jsonValues := map[string]string{
		"cockroachdb.crdbCluster.regions": MustMarshalJSON(r.OperatorRegions(index, r.NodeCount)),
	}

	// Helm install cockroach CR with operator region config.
	crdbOptions := &helm.Options{
		KubectlOptions: kubectlOptions,
		SetValues:      crdbOp,
		SetJsonValues:  jsonValues,
		ExtraArgs:      helmExtraArgs,
	}

	HelmInstallWithRetry(t, crdbOptions, helmChartPath, ReleaseName)

	serviceName := "cockroachdb-public"
	k8s.WaitUntilServiceAvailable(t, kubectlOptions, serviceName, 30, 5*time.Second)
}

// ValidateCRDB validates the CockroachDB cluster by performing basic operations on db.
func (r *Region) ValidateCRDB(t *testing.T, cluster string) {
	cfg, err := config.GetConfigWithContext(cluster)
	require.NoError(t, err)
	// Get current context name.
	kubeConfig, rawConfig := r.GetCurrentContext(t)
	rawConfig.CurrentContext = cluster
	// Setup kubectl options for this cluster.
	namespaceName := r.Namespace[cluster]
	kubectlOptions := k8s.NewKubectlOptions(cluster, kubeConfig, namespaceName)
	crdbCluster := testutil.CockroachCluster{
		Cfg:              cfg,
		K8sClient:        r.Clients[cluster],
		StatefulSetName:  "cockroachdb",
		Namespace:        namespaceName,
		ClientSecret:     "cockroachdb-client-secret",
		NodeSecret:       "cockroachdb-node-secret",
		CaSecret:         customCASecret,
		IsCaUserProvided: true,
		DesiredNodes:     r.NodeCount,
		Context:          cluster,
	}

	if r.IsCertManager {
		crdbCluster.CaSecret = testutil.CASecretName
		crdbCluster.NodeSecret = "cockroachdb-node"
		crdbCluster.ClientSecret = "cockroachdb-root"
	}

	if !r.IsCertManager {
		testutil.RequireCertificatesToBeValid(t, crdbCluster)
	}
	testutil.RequireCRDBClusterToBeReadyEventuallyTimeout(t, kubectlOptions, crdbCluster, 900*time.Second)
	r.runtime().RequirePodSecurity(t, kubectlOptions)

	pods := testutil.ListPodsWithRetry(t, kubectlOptions, metav1.ListOptions{
		LabelSelector: LabelSelector,
	})
	require.True(t, len(pods) > 0)
	podName := fmt.Sprintf("%s.cockroachdb.%s", pods[0].Name, r.Namespace[cluster])

	// In Virtual Cluster, the standby cluster does not serve SQL traffic until you promote it.
	// Hence we are not testing database functions on it.
	if !r.VirtualClusterModeStandby {
		testutil.RequireCRDBClusterToFunction(t, crdbCluster, false, podName)
		testutil.RequireCRDBDatabaseToFunction(t, crdbCluster, TestDBName, podName)
	}
}

// VerifyHelmUpgrade waits till all the pods are restarted after the
// helm upgrade is completed, it verifies with initialTimestamp which is the timestamp
// of the pods before recreation and returns the pod name.
func (r *Region) VerifyHelmUpgrade(
	t *testing.T, initialTimestamp time.Time, kubectlOptions *k8s.KubectlOptions,
) error {
	// Wait for the pods to be recreated with a new timestamp after the upgrade.
	_, err := retry.DoWithRetryE(t, "waiting for pods to be recreated with new timestamp",
		60, 10*time.Second,
		func() (string, error) {
			// List the pods for the deployment.
			var pods []corev1.Pod
			if r.shouldRetryKubernetesAction(kubectlOptions) {
				var err error
				pods, err = k8s.ListPodsE(t, kubectlOptions, metav1.ListOptions{
					LabelSelector: LabelSelector,
				})
				if err != nil {
					return "", err
				}
			} else {
				pods = k8s.ListPods(t, kubectlOptions, metav1.ListOptions{
					LabelSelector: LabelSelector,
				})
			}

			// Check if any pods exist.
			if len(pods) == 0 {
				return "", fmt.Errorf("no pods found for deployment")
			}

			// Check if any pod has a creation timestamp greater than the initial timestamp.
			// We are waiting for all pods to complete the Helm upgrade,
			// as verifying just one pod and cleaning up the resources via Helm delete may cause issues
			// because the pods might still be in the upgrade process.
			for _, pod := range pods {
				if !pod.CreationTimestamp.After(initialTimestamp) {
					return "", fmt.Errorf("pod %s has not been recreated with a new timestamp yet", pod.Name)
				}

				if pod.Status.Phase != corev1.PodRunning {
					return "", fmt.Errorf("pod %s is not in running phase", pod.Name)
				}

				containerStatus := pod.Status.ContainerStatuses
				for _, container := range containerStatus {
					if container.State.Running == nil {
						return "", fmt.Errorf("container %s is not in running state", container.Name)
					}
				}
			}

			return "", nil
		})
	return err
}

// ValidateMultiRegionSetup validates the multi-region setup.
func (r *Region) ValidateMultiRegionSetup(t *testing.T) {
	// Validate multi-region setup.
	for _, cluster := range r.Clusters {
		// Get the current context name.
		kubeConfig, rawConfig := r.GetCurrentContext(t)
		rawConfig.CurrentContext = cluster
		kubectlOptions := k8s.NewKubectlOptions(cluster, kubeConfig, r.Namespace[cluster])

		// Use retry for ListPods to handle transient API server connectivity issues
		// (e.g., TLS handshake timeouts) common with cloud providers.
		var pods []corev1.Pod
		_, err := retry.DoWithRetryE(t, fmt.Sprintf("listing pods in cluster %s", cluster),
			6, 10*time.Second,
			func() (string, error) {
				var listErr error
				pods, listErr = k8s.ListPodsE(t, kubectlOptions, metav1.ListOptions{
					LabelSelector: LabelSelector,
				})
				if listErr != nil {
					return "", listErr
				}
				if len(pods) == 0 {
					return "", fmt.Errorf("no pods found with label %s", LabelSelector)
				}
				return "", nil
			})
		require.NoError(t, err, "failed to list pods in cluster %s", cluster)

		// Execute SQL query to verify regions.
		stdout, err := execSQL(t, kubectlOptions, pods[0].Name, "SHOW REGIONS FROM CLUSTER")
		require.NoError(t, err)

		// Verify regions output
		for _, clusterRegion := range r.RegionCodes {
			// For multi-region validation, check for cloud provider prefixed region names
			expectedRegion := fmt.Sprintf("%s-%s", r.chartCloudProvider(), clusterRegion)
			require.Contains(t, stdout, expectedRegion, "Expected region %s to be present in cluster output", expectedRegion)
		}

		// Execute node status command and verify node properties.
		nodeStatus, err := execInCockroachdbContainer(t, kubectlOptions, pods[0].Name,
			"/cockroach/cockroach", "node", "status", "--format=json", "--certs-dir=/cockroach/cockroach-certs")
		require.NoError(t, err)

		var nodes []struct {
			Address     string `json:"address"`
			Build       string `json:"build"`
			ID          string `json:"id"`
			IsAvailable string `json:"is_available"`
			IsLive      string `json:"is_live"`
			Locality    string `json:"locality"`
			SQLAddress  string `json:"sql_address"`
			StartedAt   string `json:"started_at"`
			UpdatedAt   string `json:"updated_at"`
		}
		err = json.Unmarshal([]byte(nodeStatus), &nodes)
		require.NoError(t, err)

		// Count nodes per region.
		nodesPerRegion := make(map[string]int)
		for _, node := range nodes {
			// Extract region from locality.
			for _, part := range strings.Split(node.Locality, ",") {
				if strings.HasPrefix(part, "region=") {
					region := strings.TrimPrefix(part, "region=")
					nodesPerRegion[region]++
				}
			}
			// Verify node is available and live.
			require.Equal(t, "true", node.IsAvailable, "Node %s is not available", node.ID)
			require.Equal(t, "true", node.IsLive, "Node %s is not live", node.ID)
		}

		// Verify node count per region matches desired nodes.
		for _, region := range r.RegionCodes {
			region = fmt.Sprintf("%s-%s", r.chartCloudProvider(), region)
			require.Equal(t, r.NodeCount, nodesPerRegion[region],
				"Region %s has %d nodes, expected %d",
				region, nodesPerRegion[region], r.NodeCount)
		}
	}
}

func (r *Region) ValidateCRDBContainerResources(t *testing.T, kubectlOptions *k8s.KubectlOptions) {
	expectedCPU := resource.MustParse("100m")

	// Wait for resource specifications to be applied
	_, err := retry.DoWithRetryE(t, "waiting for container resources to be updated",
		30, 5*time.Second,
		func() (string, error) {
			var pods []corev1.Pod
			if r.shouldRetryKubernetesAction(kubectlOptions) {
				var err error
				pods, err = k8s.ListPodsE(t, kubectlOptions, metav1.ListOptions{
					LabelSelector: LabelSelector,
				})
				if err != nil {
					return "", err
				}
			} else {
				pods = k8s.ListPods(t, kubectlOptions, metav1.ListOptions{
					LabelSelector: LabelSelector,
				})
			}

			for _, pod := range pods {
				containers := pod.Spec.Containers
				for _, container := range containers {
					if container.Name == CockroachContainerName {
						if container.Resources.Requests == nil {
							return "", fmt.Errorf("container %s resource requests not yet updated", container.Name)
						}
						quantity, ok := container.Resources.Requests[corev1.ResourceCPU]
						if !ok || quantity.Cmp(expectedCPU) != 0 {
							return "", fmt.Errorf("container %s CPU request is %s, expected %s", container.Name, quantity.String(), expectedCPU.String())
						}
					}
				}
			}
			return "", nil
		})
	require.NoError(t, err)
}

// CreateCACertificate creates CA cert and key at the same path.
func (r *Region) CreateCACertificate(t *testing.T) error {
	r.CleanUpCACertificate(t)

	// Create CA secret in all regions.
	cmd := shell.Command{
		Command:    "cockroach",
		Args:       []string{"cert", "create-ca", "--certs-dir=.", "--ca-key=ca.key"},
		WorkingDir: ".",
		Env:        nil,
		Logger:     nil,
	}

	certOutput, err := shell.RunCommandAndGetOutputE(t, cmd)
	t.Log(certOutput)
	return err
}

func (r *Region) CleanUpCACertificate(t *testing.T) {
	cmd := shell.Command{
		Command:    "rm",
		Args:       []string{"-rf", "ca.crt", "ca.key"},
		WorkingDir: ".",
	}

	shell.RunCommand(t, cmd)
}

// GetCurrentContext gets the current cluster context from KubeConfig.
func (r *Region) GetCurrentContext(t *testing.T) (string, api.Config) {
	// Try to get kubeconfig path using the standard method
	kubeConfig, err := k8s.GetKubeConfigPathE(t)
	require.NoError(t, err)
	_, err = r.EnsureKubeConfigPath()
	require.NoError(t, err)
	config := k8s.LoadConfigFromPath(kubeConfig)
	rawConfig, err := config.RawConfig()
	require.NoError(t, err)
	return kubeConfig, rawConfig
}

// EnsureKubeConfigPath ensures that the kubeconfig file exists and returns its path.
func (r *Region) EnsureKubeConfigPath() (string, error) {
	if kubeConfigPath := strings.TrimSpace(os.Getenv("KUBECONFIG")); kubeConfigPath != "" {
		if strings.ContainsRune(kubeConfigPath, os.PathListSeparator) {
			return kubeConfigPath, nil
		}
		if err := ensureKubeConfigFile(kubeConfigPath); err != nil {
			return "", err
		}
		return kubeConfigPath, nil
	}

	kubeConfigPath, err := k8s.KubeConfigPathFromHomeDirE()
	if err != nil {
		return "", fmt.Errorf("failed to get kubeconfig path: %w", err)
	}
	if err := ensureKubeConfigFile(kubeConfigPath); err != nil {
		return "", err
	}
	return kubeConfigPath, nil
}

func ensureKubeConfigFile(kubeConfigPath string) error {
	kubeConfigDir := filepath.Dir(kubeConfigPath)

	// Check if a directory exists, create if not.
	if _, err := os.Stat(kubeConfigDir); os.IsNotExist(err) {
		if err := os.MkdirAll(kubeConfigDir, 0755); err != nil {
			return fmt.Errorf("failed to create .kube directory: %w", err)
		}
	}

	// Check if a file exists, create an empty one if not.
	if _, err := os.Stat(kubeConfigPath); os.IsNotExist(err) {
		// Create an empty kubeconfig file.
		emptyConfig := []byte("apiVersion: v1\nkind: Config\nclusters: []\ncontexts: []\nusers: []\n")
		if err := os.WriteFile(kubeConfigPath, emptyConfig, 0644); err != nil {
			return fmt.Errorf("failed to create empty kubeconfig file: %w", err)
		}
	}
	return nil
}

// CleanupResources will clean the resources installed by Operator, CockroachDB charts and deletes the namespace.
// Any failure in doing so might cause issues in other tests as some of the
// cluster resources are tied to the namespace.
func (r *Region) CleanupResources(t *testing.T) {
	r.CaptureFailureArtifacts(t)
	kubeConfig, _ := r.GetCurrentContext(t)
	for cluster, namespace := range r.Namespace {
		kubectlOptions := k8s.NewKubectlOptions(cluster, kubeConfig, namespace)
		certManagerK8sOptions := k8s.NewKubectlOptions(cluster, kubeConfig, testutil.CertManagerNamespace)
		clusterOptions := k8s.NewKubectlOptions(cluster, kubeConfig, "")

		deleteFlags := r.helmDeleteArgs(
			"--wait",
			"--debug",
		)
		extraArgs := map[string][]string{
			"delete": deleteFlags,
		}
		helmOptions := &helm.Options{
			KubectlOptions: kubectlOptions,
			ExtraArgs:      extraArgs,
		}
		if err := HelmDeleteWithRetryE(t, helmOptions, ReleaseName, true); err != nil {
			t.Logf("Warning: helm delete %s failed (may not exist): %v", ReleaseName, err)
		}
		if err := r.runtime().UninstallOperator(t, helmOptions); err != nil {
			t.Logf("Warning: uninstalling the operator failed (may not exist): %v", err)
		}
		r.cleanupNamespace(t, clusterOptions, namespace)

		if r.IsCertManager {
			testutil.DeleteBundle(t, kubectlOptions)
			testutil.DeleteCAIssuer(t, kubectlOptions, namespace)
			testutil.DeleteSelfSignedCertificate(t, kubectlOptions, namespace)
			testutil.DeleteSelfSignedIssuer(t, kubectlOptions, namespace)
			testutil.DeleteTrustManager(t, certManagerK8sOptions)
			testutil.DeleteCertManager(t, certManagerK8sOptions)
		}
		if err := k8s.DeleteNamespaceE(t, kubectlOptions, namespace); err != nil {
			t.Logf("Warning: failed to delete namespace %s (cluster may be unreachable): %v", namespace, err)
		}
	}

	// Release any encryption infrastructure (KMS keys, IAM bindings, etc.)
	// that was provisioned during InstallChartsWithAdvancedConfig.
	r.CleanupEncryptionInfra()
}

// CaptureFailureArtifacts snapshots every region before cleanup removes resources.
func (r *Region) CaptureFailureArtifacts(t *testing.T) {
	if !t.Failed() || os.Getenv("ARTIFACT_DIR") == "" {
		return
	}
	kubeConfig, err := k8s.GetKubeConfigPathE(t)
	if err != nil {
		t.Logf("Cannot locate kubeconfig for artifact collection: %v", err)
		return
	}
	for _, cluster := range r.Clusters {
		testutil.CaptureFailureArtifacts(t, k8s.NewKubectlOptions(cluster, kubeConfig, ""))
	}
}

// OperatorRegions returns the regions config based on the index
// which is referring to cluster index.
func (r *Region) OperatorRegions(index int, nodes int) []map[string]interface{} {
	return r.createOperatorRegions(index, nodes, CustomDomains)
}

func HelmChartPaths() (helmChartPath string, operatorChartPath string) {
	rootPath := testutil.GetGitRoot()
	helmChartPath = filepath.Join(rootPath, "cockroachdb-operator/charts/cockroachdb")
	operatorChartPath = filepath.Join(rootPath, "cockroachdb-operator/charts/operator")

	return helmChartPath, operatorChartPath
}

func HelmInstallWithRetry(t *testing.T, options *helm.Options, chart, releaseName string) {
	t.Helper()
	if !shouldRetryHelmAction(options) {
		helm.Install(t, options, chart, releaseName)
		return
	}

	err := runHelmActionWithRetry(t, fmt.Sprintf("helm install %s", releaseName), func() error {
		err := helm.InstallE(t, options, chart, releaseName)
		if isHelmInstallAlreadyExists(err) {
			t.Logf("helm install %s found an existing release; deleting it before retrying install", releaseName)
			if deleteErr := HelmDeleteWithRetryE(t, options, releaseName, true); deleteErr != nil {
				return fmt.Errorf("delete existing helm release %s before retrying install: %w", releaseName, deleteErr)
			}
			return fmt.Errorf("retry helm install after cleaning up existing release: %w", err)
		}
		return err
	})
	require.NoError(t, err)
}

func HelmUpgradeWithRetry(t *testing.T, options *helm.Options, chart, releaseName string) {
	t.Helper()
	if !shouldRetryHelmAction(options) {
		helm.Upgrade(t, options, chart, releaseName)
		return
	}

	err := runHelmActionWithRetry(t, fmt.Sprintf("helm upgrade %s", releaseName), func() error {
		return helm.UpgradeE(t, options, chart, releaseName)
	})
	require.NoError(t, err)
}

func HelmDeleteWithRetryE(
	t *testing.T, options *helm.Options, releaseName string, purge bool,
) error {
	t.Helper()
	if !shouldRetryHelmAction(options) {
		return helm.DeleteE(t, options, releaseName, purge)
	}

	return runHelmActionWithRetry(t, fmt.Sprintf("helm delete %s", releaseName), func() error {
		err := helm.DeleteE(t, options, releaseName, purge)
		if isHelmReleaseNotFound(err) {
			return nil
		}
		return err
	})
}

func shouldRetryHelmAction(options *helm.Options) bool {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("PROVIDER")), "azure") {
		return true
	}
	if options == nil || options.KubectlOptions == nil {
		return false
	}
	return strings.HasPrefix(options.KubectlOptions.ContextName, "azure-")
}

func runHelmActionWithRetry(t *testing.T, description string, action func() error) error {
	t.Helper()

	const attempts = 5
	var err error
	for attempt := 1; attempt <= attempts; attempt++ {
		err = action()
		if err == nil {
			return nil
		}
		if !isTransientHelmError(err) {
			return err
		}
		if attempt == attempts {
			break
		}
		t.Logf("%s failed with a transient Kubernetes API error on attempt %d/%d: %v", description, attempt, attempts, err)
		time.Sleep(20 * time.Second)
	}
	return err
}

func isHelmInstallAlreadyExists(err error) bool {
	if err == nil {
		return false
	}
	errText := err.Error()
	return strings.Contains(errText, "cannot re-use a name that is still in use") ||
		strings.Contains(errText, "release: already exists")
}

func isHelmReleaseNotFound(err error) bool {
	if err == nil {
		return false
	}
	errText := err.Error()
	return strings.Contains(errText, "Release not loaded") ||
		strings.Contains(errText, "release: not found")
}

func isTransientHelmError(err error) bool {
	if err == nil {
		return false
	}
	errText := err.Error()
	for _, marker := range transientHelmErrorMarkers {
		if strings.Contains(errText, marker) {
			return true
		}
	}
	return false
}

// createOperatorRegions returns the appropriate regions config
// required while installing CockroachDb charts.
// Other clusters' regions are listed first so their join addresses are tried
// before the current cluster's, allowing it to join the existing cluster immediately.
func (r *Region) createOperatorRegions(
	index int, nodes int, customDomains map[int]string,
) []map[string]interface{} {
	buildRegion := func(i int) map[string]interface{} {
		region := map[string]interface{}{
			"code":          r.RegionCodes[i],
			"cloudProvider": r.chartCloudProvider(),
			"nodes":         nodes,
			"namespace":     r.Namespace[r.Clusters[i]],
		}
		if len(r.Clusters) > i && r.Clusters[i] != "" {
			if _, ok := customDomains[i]; ok {
				region["domain"] = r.clusterDomain(i)
			}
		}
		return region
	}

	regions := make([]map[string]interface{}, 0, index+1)

	// Add all preceding regions first so their join addresses are tried first.
	for i := 0; i < index; i++ {
		regions = append(regions, buildRegion(i))
	}

	// Add the current cluster's region last.
	regions = append(regions, buildRegion(index))

	return regions
}

// VerifyInitCommandInOperatorLogs verifies that the operator logs contain the expected init command.
func VerifyInitCommandInOperatorLogs(
	t *testing.T, kubectlOptions *k8s.KubectlOptions, expected string,
) {
	// Get operator pods
	pods := testutil.ListPodsWithRetry(t, kubectlOptions, metav1.ListOptions{
		LabelSelector: OperatorLabelSelector,
	})
	require.NotEmpty(t, pods, "no operator pods found")

	// Get logs from the first operator pod (adjust if multiple replicas)
	logs, err := k8s.RunKubectlAndGetOutputE(t, kubectlOptions,
		"logs", pods[0].Name, "-n", kubectlOptions.Namespace)
	require.NoError(t, err)

	// Verify expected command is present in logs
	require.Contains(t, logs, expected, "operator logs did not contain expected init command")
}

// InstallCockroachDBOperator installs the operator chart scoped to its own
// namespace. extraValues are added to the chart values.
func InstallCockroachDBOperator(
	t *testing.T, kubectlOptions *k8s.KubectlOptions, cloudRegion string, extraValues map[string]string,
) {
	overrides := map[string]string{
		"cloudRegion":     cloudRegion,
		"watchNamespaces": kubectlOptions.Namespace,
	}
	for key, value := range extraValues {
		overrides[key] = value
	}
	installCockroachDBOperator(t, kubectlOptions, overrides)
}

func InstallCockroachDBOperatorScoped(
	t *testing.T, kubectlOptions *k8s.KubectlOptions, watchNamespaces, cloudRegion string,
) {
	installCockroachDBOperator(t, kubectlOptions, map[string]string{
		"watchNamespaces": watchNamespaces,
		"cloudRegion":     cloudRegion,
	})
}

func InstallCockroachDBOperatorScopedForMigration(
	t *testing.T, kubectlOptions *k8s.KubectlOptions, watchNamespaces, cloudRegion string,
) {
	installCockroachDBOperator(t, kubectlOptions, map[string]string{
		"watchNamespaces":   watchNamespaces,
		"migration.enabled": "true",
		"cloudRegion":       cloudRegion,
	})
}

func installCockroachDBOperator(
	t *testing.T, kubectlOptions *k8s.KubectlOptions, overrides map[string]string,
) {
	_, operatorChartPath := HelmChartPaths()

	setValues := TestOperatorHelmValues()
	for key, value := range overrides {
		setValues[key] = value
	}

	InstallCockroachDBOperatorChart(t, kubectlOptions, operatorChartPath, "", setValues)
}

func TestOperatorHelmValues() map[string]string {
	return map[string]string{
		"numReplicas":                            "1",
		"image.registry":                         testOperatorRegistry,
		"image.repository":                       testOperatorRepo,
		"relatedImages.initContainer.registry":   testOperatorRegistry,
		"relatedImages.initContainer.repository": testInitContainerRepo,
		"relatedImages.inotifywait.registry":     testOperatorRegistry,
		"relatedImages.inotifywait.repository":   testInotifywaitRepo,
	}
}

func InstallCockroachDBOperatorChart(
	t *testing.T,
	kubectlOptions *k8s.KubectlOptions,
	chart, version string,
	setValues map[string]string,
) {
	operatorOpts := operatorHelmOptions(kubectlOptions, version, setValues)
	HelmInstallWithRetry(t, operatorOpts, chart, operatorReleaseName)
	WaitForCockroachDBOperator(t, kubectlOptions)
}

func UpgradeCockroachDBOperatorChart(
	t *testing.T, kubectlOptions *k8s.KubectlOptions, chart string, setValues map[string]string,
) {
	operatorOpts := operatorHelmOptions(kubectlOptions, "", setValues)
	operatorOpts.ExtraArgs = map[string][]string{
		"upgrade": {
			"--reuse-values",
			"--wait",
			"--debug",
		},
	}
	HelmUpgradeWithRetry(t, operatorOpts, chart, operatorReleaseName)
	WaitForCockroachDBOperator(t, kubectlOptions)
}

func operatorHelmOptions(
	kubectlOptions *k8s.KubectlOptions, version string, setValues map[string]string,
) *helm.Options {
	return &helm.Options{
		KubectlOptions: kubectlOptions,
		SetValues:      setValues,
		Version:        version,
		ExtraArgs:      helmExtraArgs,
	}
}

// WaitForCockroachDBOperator waits until an installed operator is ready to
// reconcile clusters and serve its webhooks.
func WaitForCockroachDBOperator(t *testing.T, kubectlOptions *k8s.KubectlOptions) {
	// Wait for all operator CRDs required by migration flows to be installed.
	for _, crd := range []string{
		"crdbclusters.crdb.cockroachlabs.com",
		"crdbnodes.crdb.cockroachlabs.com",
		"crdbtenants.crdb.cockroachlabs.com",
	} {
		_, err := retry.DoWithRetryE(t, "wait-for-crd", 60, time.Second*5, func() (string, error) {
			return k8s.RunKubectlAndGetOutputE(t, kubectlOptions, "get", "crd", crd)
		})
		require.NoError(t, err)
	}

	k8s.RunKubectl(t, kubectlOptions, "rollout", "status", "deployment/cockroach-operator", "--timeout=300s")

	k8s.WaitUntilServiceAvailable(t, kubectlOptions, "cockroach-operator", 30, 5*time.Second)
	k8s.WaitUntilServiceAvailable(t, kubectlOptions, "cockroach-webhook-service", 30, 5*time.Second)
	testutil.RequireServiceEndpointsAvailable(t, kubectlOptions, "cockroach-webhook-service", 2*time.Minute)

	pods := testutil.ListPodsWithRetry(t, kubectlOptions, metav1.ListOptions{
		LabelSelector: OperatorLabelSelector,
	})
	for i := range pods {
		testutil.RequirePodToBeCreatedAndReady(t, kubectlOptions, pods[i].Name, 300*time.Second)
	}
}

// ExtendOperatorWatchNamespace patches the operator deployment in operatorNamespace to also
// watch newNamespace.
func (r *Region) ExtendOperatorWatchNamespace(
	t *testing.T, cluster, operatorNamespace, newNamespace string,
) {
	kubeConfig, _ := r.GetCurrentContext(t)
	operatorKubectlOptions := k8s.NewKubectlOptions(cluster, kubeConfig, operatorNamespace)

	updatedWatchNS := fmt.Sprintf("%s,%s", operatorNamespace, newNamespace)
	t.Logf("Extending operator WATCH_NAMESPACE to %q", updatedWatchNS)
	k8s.RunKubectl(t, operatorKubectlOptions, "set", "env", "deployment/cockroach-operator",
		fmt.Sprintf("WATCH_NAMESPACE=%s", updatedWatchNS))
	k8s.RunKubectl(t, operatorKubectlOptions, "rollout", "status", "deployment/cockroach-operator",
		"--timeout=120s")

	// Wait for the operator pod to be ready after rollout.
	pods := testutil.ListPodsWithRetry(t, operatorKubectlOptions, metav1.ListOptions{
		LabelSelector: OperatorLabelSelector,
	})
	for i := range pods {
		testutil.RequirePodToBeCreatedAndReady(t, operatorKubectlOptions, pods[i].Name, 300*time.Second)
	}
}

func UninstallCockroachDBOperator(t *testing.T, kubectlOptions *k8s.KubectlOptions) {
	operatorOpts := &helm.Options{
		KubectlOptions: kubectlOptions,
	}
	require.NoError(t, HelmDeleteWithRetryE(t, operatorOpts, operatorReleaseName, true))
	// Delete the operator's PriorityClass (cluster-scoped resource)
	k8s.RunKubectl(t, kubectlOptions, "delete", "priorityclass", "cockroach-operator", "--ignore-not-found=true")
	k8s.DeleteNamespace(t, kubectlOptions, kubectlOptions.Namespace)
}

func MustMarshalJSON(value interface{}) string {
	bytes, err := json.Marshal(value)
	if err != nil {
		panic(fmt.Sprintf("Failed to marshal JSON: %v", err))
	}
	return string(bytes)
}

// PatchHelmValues adds and overrides few default values for the helm charts for testing purposes.
// It sets the persistent storage size to 1Gi, terminationGracePeriod to 30s and rolling restart delay to 30s.
func PatchHelmValues(inputValues map[string]string) map[string]string {
	overrides := map[string]string{
		// Override the persistent storage size to 1Gi so that we do not run out of space.
		"cockroachdb.crdbCluster.dataStore.volumeClaimTemplate.spec.resources.requests.storage": "1Gi",
		// Keep self-signer e2e tests aligned with the image built by the Makefile.
		"cockroachdb.tls.selfSigner.image.registry":   testutil.TestSelfSignerImageRegistry,
		"cockroachdb.tls.selfSigner.image.repository": testutil.TestSelfSignerImageRepository,
		// Override the terminationGracePeriodSeconds from 300s to 30 as it makes pod delete take longer.
		"cockroachdb.crdbCluster.terminationGracePeriod": "30s",
		// Override the rolling restart delay 30s as few times cockroachdb takes few seconds to come up.
		"cockroachdb.crdbCluster.rollingRestartDelay": "30s",
	}

	for k, v := range overrides {
		inputValues[k] = v
	}

	return inputValues
}

const (
	defaultWALFailoverPath         = "/cockroach/cockroach-wal-failover"
	DefaultEncryptionSecret        = "cmek-key-secret"
	DefaultRotatedEncryptionSecret = "cmek-key-secret-new"

	// PCR user credentials used when setting up Physical Cluster Replication.
	pcrSourceUser     = "pcr_source"
	pcrSourcePassword = "repl_password_123"
	pcrAdminUser      = "pcr_admin"
	pcrAdminPassword  = "admin_password_123"

	// PCR SQL commands used in ValidatePCR.
	sqlEnableRangefeed              = "SET CLUSTER SETTING kv.rangefeed.enabled = true"
	sqlShowVirtualClusters          = "SHOW VIRTUAL CLUSTERS"
	sqlStartMainServiceShared       = "ALTER VIRTUAL CLUSTER main START SERVICE SHARED"
	sqlGrantAdminToPCRSource        = "GRANT admin TO " + pcrSourceUser
	sqlGrantAdminToPCRAdmin         = "GRANT admin TO " + pcrAdminUser
	sqlCreateReplicationStream      = "CREATE VIRTUAL CLUSTER main FROM REPLICATION OF main ON 'external://primary_replication'"
	sqlStartMainReaderServiceShared = `ALTER VIRTUAL CLUSTER "main-reader" START SERVICE SHARED`
	sqlCreateReaderVC               = `CREATE VIRTUAL CLUSTER "main-reader" FROM REPLICATION OF main ON 'external://primary_replication' WITH READ VIRTUAL CLUSTER`
	sqlStopMainService              = "ALTER VIRTUAL CLUSTER main STOP SERVICE"
	sqlCompleteReplicationToLatest  = "ALTER VIRTUAL CLUSTER main COMPLETE REPLICATION TO LATEST"

	// Targeted queries for the main VC only, to avoid false positives from
	// reader VCs (e.g. main-reader-readonly) that have their own service_mode
	// and data_state columns in SHOW VIRTUAL CLUSTERS output.
	sqlShowMainVCServiceMode = `SELECT service_mode FROM [SHOW VIRTUAL CLUSTERS] WHERE name = 'main'`
	sqlShowMainVCDataState   = `SELECT data_state FROM [SHOW VIRTUAL CLUSTERS] WHERE name = 'main'`
)

// AdvancedValidationConfig aggregates validation knobs for advanced feature assertions.
type AdvancedValidationConfig struct {
	WALFailover      WALFailoverValidation
	EncryptionAtRest EncryptionAtRestValidation
	PCR              PCRValidation
}

// WALFailoverValidation captures WAL failover expectations.
type WALFailoverValidation struct {
	CustomPath string
}

// EncryptionAtRestValidation captures encryption validation expectations.
type EncryptionAtRestValidation struct {
	SecretName string
	// OldKeyExpected is the substring expected in the --enterprise-encryption old-key field.
	// Defaults to "old-key=plain" (initial encryption setup). For key rotation use "old-key=/etc/cockroach-key/".
	OldKeyExpected string
}

// PCRValidation captures virtual cluster replication validation inputs.
type PCRValidation struct {
	Cluster          string
	PrimaryNamespace string
	StandbyNamespace string
	// PrimaryClusterDomain overrides the cluster domain for the primary connection URI.
	PrimaryClusterDomain string
}

// DefaultAdvancedValidationConfig returns default validation values used when a test does not override them.
func DefaultAdvancedValidationConfig() AdvancedValidationConfig {
	return AdvancedValidationConfig{
		WALFailover: WALFailoverValidation{
			CustomPath: defaultWALFailoverPath,
		},
		EncryptionAtRest: EncryptionAtRestValidation{
			SecretName:     DefaultEncryptionSecret,
			OldKeyExpected: "old-key=plain",
		},
	}
}

func mergeValidationConfig(cfg *AdvancedValidationConfig) AdvancedValidationConfig {
	merged := DefaultAdvancedValidationConfig()
	if cfg == nil {
		return merged
	}

	if cfg.WALFailover.CustomPath != "" {
		merged.WALFailover = cfg.WALFailover
	}
	if cfg.EncryptionAtRest.SecretName != "" {
		merged.EncryptionAtRest.SecretName = cfg.EncryptionAtRest.SecretName
	}
	if cfg.EncryptionAtRest.OldKeyExpected != "" {
		merged.EncryptionAtRest.OldKeyExpected = cfg.EncryptionAtRest.OldKeyExpected
	}
	if cfg.PCR.Cluster != "" || cfg.PCR.PrimaryNamespace != "" || cfg.PCR.StandbyNamespace != "" {
		merged.PCR = cfg.PCR
	}

	return merged
}

// AssignRandomNamespace assigns a randomized namespace for the given cluster using the default prefix.
func (r *Region) AssignRandomNamespace(cluster string) string {
	return r.AssignRandomNamespaceWithPrefix(cluster, Namespace)
}

// AssignRandomNamespaceWithPrefix assigns a randomized namespace for the given cluster using the provided prefix.
func (r *Region) AssignRandomNamespaceWithPrefix(cluster string, prefix string) string {
	if prefix == "" {
		prefix = Namespace
	}
	if r.Namespace == nil {
		r.Namespace = make(map[string]string)
	}
	name := fmt.Sprintf("%s-%s", prefix, strings.ToLower(random.UniqueId()))
	r.Namespace[cluster] = name
	return name
}

// AssignRandomNamespacesWithPrefix assigns randomized namespaces for all tracked clusters.
func (r *Region) AssignRandomNamespacesWithPrefix(prefix string) {
	for _, cluster := range r.Clusters {
		r.AssignRandomNamespaceWithPrefix(cluster, prefix)
	}
}

// RequireCACertificate creates a CA certificate for the current test and returns a cleanup closure.
// It cleans up any stale CA files from previous runs before creating new ones.
func (r *Region) RequireCACertificate(t *testing.T) func() {
	r.CleanUpCACertificate(t)
	err := r.CreateCACertificate(t)
	require.NoError(t, err)
	return func() {
		r.CleanUpCACertificate(t)
	}
}

// SetupSingleClusterWithCA prepares a single cluster for advanced tests and returns a cleanup closure.
func (r *Region) SetupSingleClusterWithCA(t *testing.T, cluster string) func() {
	r.AssignRandomNamespace(cluster)
	cleanupCA := r.RequireCACertificate(t)
	return func() {
		r.CleanupEncryptionInfra()
		r.CleanupResources(t)
		cleanupCA()
	}
}

// SetupMultiClusterWithCA prepares all clusters for advanced tests and returns a cleanup closure.
func (r *Region) SetupMultiClusterWithCA(t *testing.T) func() {
	r.AssignRandomNamespacesWithPrefix(Namespace)
	cleanupCA := r.RequireCACertificate(t)
	return func() {
		r.CleanupEncryptionInfra()
		r.CleanupResources(t)
		cleanupCA()
	}
}

// BaseRegionConfig returns a baseline region configuration map for the provided cluster and index.
func (r *Region) BaseRegionConfig(cluster string, index int) map[string]interface{} {
	code := fmt.Sprintf("region-%d", index)
	if len(r.RegionCodes) > index {
		code = r.RegionCodes[index]
	}
	region := map[string]interface{}{
		"code":          code,
		"cloudProvider": r.chartCloudProvider(),
		"nodes":         r.NodeCount,
		"namespace":     r.Namespace[cluster],
	}
	if _, ok := CustomDomains[index]; ok {
		region["domain"] = r.clusterDomain(index)
	}
	return region
}

// EncryptionAtRestConfig returns a reusable encryption configuration map with optional overrides.
// When an override value is nil or empty string, the key is omitted from the config entirely.
// This matters because the operator uses *string with omitempty — a nil/absent keySecretName
// is interpreted as "plain" (unencrypted), while an empty string is not the same as nil.
func (r *Region) EncryptionAtRestConfig(
	secretName string, overrides map[string]interface{},
) map[string]interface{} {
	if secretName == "" {
		secretName = DefaultEncryptionSecret
	}
	config := map[string]interface{}{
		"platform":      "UNKNOWN_KEY_TYPE",
		"keySecretName": secretName,
	}
	for k, v := range overrides {
		if v == nil || v == "" {
			// Delete the key so it is omitted from JSON (nil pointer in operator = "plain").
			delete(config, k)
		} else {
			config[k] = v
		}
	}
	return config
}

// BuildEncryptionRegions creates a slice containing a single region entry with encryption settings applied.
func (r *Region) BuildEncryptionRegions(
	cluster string, index int, encryptionOverrides map[string]interface{},
) []map[string]interface{} {
	region := r.BaseRegionConfig(cluster, index)
	region["encryptionAtRest"] = r.EncryptionAtRestConfig("", encryptionOverrides)
	return []map[string]interface{}{region}
}

// AdvancedInstallConfig holds configuration for advanced feature installations.
type AdvancedInstallConfig struct {
	// WAL Failover configuration
	WALFailoverEnabled bool
	WALFailoverSize    string

	EncryptionEnabled bool

	// Virtual Cluster configuration (for PCR)
	VirtualClusterMode string // "primary", "standby", or ""

	// Custom helm values to merge
	CustomValues map[string]string

	// Custom regions configuration (for encryption)
	CustomRegions []map[string]interface{}

	// Skip operator installation (for second virtual cluster)
	SkipOperatorInstall bool
}

// InstallChartsWithAdvancedConfig installs CockroachDB with advanced features configuration
func (r *Region) InstallChartsWithAdvancedConfig(
	t *testing.T, cluster string, index int, config AdvancedInstallConfig,
) {
	// Get the current context name.
	kubeConfig, rawConfig := r.GetCurrentContext(t)

	// Get helm chart paths.
	helmChartPath, _ := HelmChartPaths()

	// Verify if a cluster exists in the contexts.
	if _, ok := rawConfig.Contexts[cluster]; !ok {
		t.Fatal()
	}

	// Setup kubectl options for this cluster.
	kubectlOptions := k8s.NewKubectlOptions(cluster, kubeConfig, r.Namespace[cluster])

	// Create a namespace.
	r.prepareNamespace(t, kubectlOptions, r.Namespace[cluster])

	// create CA Secret.
	err := k8s.RunKubectlE(t, kubectlOptions, "create", "secret", "generic", customCASecret, "--from-file=ca.crt",
		"--from-file=ca.key")
	require.NoError(t, err)

	if config.EncryptionEnabled && r.encryptionProvider != nil {
		if !r.encryptionInfraSetup {
			t.Log("Setting up encryption infrastructure")
			cleanup, err := r.encryptionProvider.SetupEncryptionInfrastructure(t)
			require.NoError(t, err, "Failed to setup encryption infrastructure")
			r.encryptionCleanupFunc = cleanup
			r.encryptionInfraSetup = true
			t.Log("Encryption infrastructure setup complete")
		}

		err = encryption.SetupEncryptionSecretsWithName(t, r.encryptionProvider, kubectlOptions, r.RegionCodes[index], DefaultEncryptionSecret)
		require.NoError(t, err, "Failed to setup encryption secrets")
	}

	// Install the operator when it is not skipped and not already marked as installed.
	if !config.SkipOperatorInstall && !r.IsOperatorInstalled {
		r.runtime().InstallOperator(t, kubectlOptions, r.RegionCodes[index])
		if r.OperatorNamespace == nil {
			r.OperatorNamespace = make(map[string]string)
		}
		r.OperatorNamespace[cluster] = r.Namespace[cluster]
	} else if config.SkipOperatorInstall {
		// When the operator is already installed in another namespace (PCR standby scenario),
		// extend its WATCH_NAMESPACE to include the current namespace so it reconciles the
		// standby CRDBCluster.
		if operatorNS, ok := r.OperatorNamespace[cluster]; ok && operatorNS != "" && operatorNS != r.Namespace[cluster] &&
			!r.runtime().WatchesAllNamespaces() {
			r.ExtendOperatorWatchNamespace(t, cluster, operatorNS, r.Namespace[cluster])
		}
	}

	// Build helm values
	helmValues := r.CockroachDBHelmValues(index, map[string]string{
		"cockroachdb.tls.selfSigner.caProvided": "true",
		"cockroachdb.tls.selfSigner.caSecret":   customCASecret,
	})

	// Add WAL failover configuration
	if config.WALFailoverEnabled {
		helmValues["cockroachdb.crdbCluster.walFailoverSpec.status"] = "enable"
		helmValues["cockroachdb.crdbCluster.walFailoverSpec.size"] = config.WALFailoverSize
		helmValues["cockroachdb.crdbCluster.walFailoverSpec.name"] = "datadir-wal-failover"
		helmValues["cockroachdb.crdbCluster.walFailoverSpec.path"] = "/cockroach/cockroach-wal-failover"
	}

	// Add virtual cluster configuration. The operator translates virtualCluster.mode
	// into --virtualized / --virtualized-empty for cockroach init automatically.
	if config.VirtualClusterMode != "" {
		helmValues["cockroachdb.crdbCluster.virtualCluster.mode"] = config.VirtualClusterMode
	}

	// Merge custom values
	for k, v := range config.CustomValues {
		helmValues[k] = v
	}

	// Determine which regions configuration to use
	var regionsConfig interface{}
	if config.CustomRegions != nil {
		regionsConfig = config.CustomRegions
	} else {
		regionsConfig = r.OperatorRegions(index, r.NodeCount)
	}

	// Build JSON values – always include regions.
	// Note: --virtualized / --virtualized-empty are init flags, not start flags.
	// The operator translates virtualCluster.mode into the cockroach init command
	// automatically, so no startFlags injection is needed here.
	jsonValues := map[string]string{
		"cockroachdb.crdbCluster.regions": MustMarshalJSON(regionsConfig),
	}

	// Helm install cockroach CR with configuration
	crdbOptions := &helm.Options{
		KubectlOptions: kubectlOptions,
		SetValues:      helmValues,
		SetJsonValues:  jsonValues,
		ExtraArgs:      helmExtraArgs,
	}

	HelmInstallWithRetry(t, crdbOptions, helmChartPath, ReleaseName)

	serviceName := "cockroachdb-public"
	k8s.WaitUntilServiceAvailable(t, kubectlOptions, serviceName, 30, 5*time.Second)
}

// ValidateWALFailover verifies that WAL failover is properly configured by checking the --wal-failover flag and PVC.
// Pass nil config to rely on defaults or provide a pointer with overrides through AdvancedValidationConfig.WALFailover.
func (r *Region) ValidateWALFailover(t *testing.T, cluster string, cfg *AdvancedValidationConfig) {
	validationConfig := mergeValidationConfig(cfg)
	expectedPath := validationConfig.WALFailover.CustomPath
	if expectedPath == "" {
		expectedPath = defaultWALFailoverPath
	}

	kubeConfig, _ := r.GetCurrentContext(t)
	kubectlOptions := k8s.NewKubectlOptions(cluster, kubeConfig, r.Namespace[cluster])

	// Get CockroachDB pods
	pods := testutil.ListPodsWithRetry(t, kubectlOptions, metav1.ListOptions{
		LabelSelector: LabelSelector,
	})
	require.True(t, len(pods) > 0, "No CockroachDB pods found")

	podName := pods[0].Name

	// 1. Verify cockroach start command contains --wal-failover flag with custom path
	t.Logf("Verifying cockroach start command contains --wal-failover flag with path %s", expectedPath)
	podCommand, err := k8s.RunKubectlAndGetOutputE(t, kubectlOptions,
		"get", "pod", podName, "-o", "jsonpath={.spec.containers[?(@.name=='cockroachdb')].command}")
	require.NoError(t, err)
	expectedFlag := fmt.Sprintf("--wal-failover=path=%s", expectedPath)
	require.Contains(t, podCommand, expectedFlag,
		"Pod command should contain %s", expectedFlag)
	t.Logf("Cockroach start command contains --wal-failover flag with path %s", expectedPath)

	// 2. Verify WAL failover PVC exists with correct naming convention
	t.Log("Verifying WAL failover PVC exists")
	pvcs, err := k8s.RunKubectlAndGetOutputE(t, kubectlOptions,
		"get", "pvc", "-o", "jsonpath={.items[*].metadata.name}")
	require.NoError(t, err)
	t.Logf("Found PVCs: %s", pvcs)
	// PVC should follow the pattern: datadir-wal-failover-cockroachdb-{index}
	// The name prefix comes from walFailoverSpec.name which we set to "datadir-wal-failover"
	require.Contains(t, pvcs, "datadir-wal-failover", "WAL failover PVC should exist with correct naming")
	t.Log("WAL failover PVC exists with correct naming convention")

	// 3. Verify WAL failover volume is mounted in the pod
	t.Log("Verifying WAL failover volume is mounted")
	volumes, err := k8s.RunKubectlAndGetOutputE(t, kubectlOptions,
		"get", "pod", podName, "-o", "jsonpath={.spec.volumes[*].name}")
	require.NoError(t, err)
	require.Contains(t, volumes, "wal-failover", "WAL failover volume should be mounted")

	// 4. Verify the custom WAL failover path exists in the container
	t.Logf("Verifying custom WAL failover path %s exists in container", expectedPath)
	_, err = execInCockroachdbContainer(t, kubectlOptions, podName, "ls", "-la", expectedPath)
	require.NoError(t, err)
	t.Logf("Custom WAL failover path %s exists in container", expectedPath)

	t.Log("WAL failover validation completed successfully")
}

func (r *Region) CreateEncryptionKeySecret(
	t *testing.T, kubectlOptions *k8s.KubectlOptions, secretName string, clusterRegion string,
) error {
	if r.encryptionProvider == nil {
		return fmt.Errorf("no encryption provider configured")
	}
	return encryption.SetupEncryptionSecretsWithName(t, r.encryptionProvider, kubectlOptions, clusterRegion, secretName)
}

// ValidateEncryptionAtRest verifies that encryption at rest is properly configured by checking flags and encryption status.
// Pass nil config to rely on defaults or provide overrides via AdvancedValidationConfig.EncryptionAtRest.
func (r *Region) ValidateEncryptionAtRest(
	t *testing.T, cluster string, cfg *AdvancedValidationConfig,
) {
	kubeConfig, _ := r.GetCurrentContext(t)
	kubectlOptions := k8s.NewKubectlOptions(cluster, kubeConfig, r.Namespace[cluster])

	// Get CockroachDB pods
	pods := testutil.ListPodsWithRetry(t, kubectlOptions, metav1.ListOptions{
		LabelSelector: LabelSelector,
	})
	require.True(t, len(pods) > 0, "No CockroachDB pods found")

	podName := pods[0].Name

	validationConfig := mergeValidationConfig(cfg)
	secretName := validationConfig.EncryptionAtRest.SecretName
	if secretName == "" {
		secretName = DefaultEncryptionSecret
	}

	// 1. Assert CR spec has encryptionAtRest set, which means --enterprise-encryption
	// must be present in the pod start command.
	t.Log("Verifying encryptionAtRest is set in the CrdbCluster CR spec")
	crEncryption, err := k8s.RunKubectlAndGetOutputE(t, kubectlOptions,
		"get", "crdbcluster", "cockroachdb",
		"-o", "jsonpath={.spec.regions[*].encryptionAtRest.keySecretName}")
	require.NoError(t, err)
	require.NotEmpty(t, crEncryption, "CrdbCluster CR spec should have encryptionAtRest.keySecretName set")
	t.Logf("CrdbCluster CR spec has encryptionAtRest set with keySecretName: %s", crEncryption)

	// 2. Verify the encryption key secret exists and has data
	t.Logf("Verifying encryption key secret %s", secretName)
	secretData, err := k8s.RunKubectlAndGetOutputE(t, kubectlOptions,
		"get", "secret", secretName,
		"-o", "jsonpath={.data.StoreKeyData}")
	require.NoError(t, err)
	require.True(t, len(secretData) > 0, "Secret StoreKeyData should not be empty")

	// 3. Verify cockroach start command contains encryption flags
	t.Log("Verifying cockroach start command contains encryption flags")
	podSpec, err := k8s.RunKubectlAndGetOutputE(t, kubectlOptions,
		"get", "pod", podName, "-o", "jsonpath={.spec.containers[?(@.name=='cockroachdb')].command}")
	require.NoError(t, err)
	require.Contains(t, podSpec, "--enterprise-encryption", "Pod command should contain --enterprise-encryption flag")
	t.Log("Cockroach start command contains encryption flags")

	// 4. Verify all required fields of the --enterprise-encryption flag are present.
	// Required fields per CockroachDB docs: path, key, old-key.
	require.Contains(t, podSpec, "path=cockroach-data", "Encryption flag should contain path=cockroach-data")
	require.Contains(t, podSpec, "key=/etc/cockroach-key/", "Encryption flag should contain key path")
	oldKeyExpected := validationConfig.EncryptionAtRest.OldKeyExpected
	require.Contains(t, podSpec, oldKeyExpected, "Encryption flag should contain %s", oldKeyExpected)
	t.Log("Encryption flag verified: path, key, and old-key are all present")

	// 5. Verify encryption algorithm via node metrics.
	// TODO(CC-35895): investigate why "cockroach debug encryption-active-key" does not work in
	// the test environment. It would be a more direct validation than relying on rocksdb metrics.
	// TODO(CC-35895): rocksdb.encryption.algorithm is a legacy metric name. Evaluate whether a
	// pebble-native metric is available in newer CRDB versions.
	// rocksdb.encryption.algorithm: 0=Plaintext, 1=AES-128-CTR, 2=AES-192-CTR, 3=AES-256-CTR
	t.Log("Verifying encryption algorithm via node metrics")
	encAlgorithm, err := execSQL(t, kubectlOptions, podName,
		"SET allow_unsafe_internals = true; SELECT value FROM crdb_internal.node_metrics WHERE name = 'rocksdb.encryption.algorithm';")
	require.NoError(t, err)
	require.Contains(t, encAlgorithm, "3", "rocksdb.encryption.algorithm should be 3 (AES-256-CTR)")
	t.Logf("Encryption algorithm verified: AES-256-CTR (value=3)")
	t.Log("Encryption at rest validation completed successfully")
}

// generateLocalTenantURI creates local connection URI for connecting to same cluster's tenants
// Returns: postgresql://root:root@localhost:26257?options=-ccluster%3D<cluster>
func generateLocalTenantURI(cluster string) string {
	return fmt.Sprintf("postgresql://root:root@localhost:26257?options=-ccluster%%3D%s", cluster)
}

// TODO(CC-35895): once all supported CRDB versions ship convert-url, drop the encode-uri fallback.
func generateExternalConnectionURI(
	t *testing.T, kubectlOpts *k8s.KubectlOptions, pod string, connString string,
) string {
	versionOutput, err := execInCockroachdbContainer(t, kubectlOpts, pod,
		"/cockroach/cockroach", "version", "--build-tag")
	require.NoError(t, err, "failed to get CRDB version from pod")
	version := strings.TrimSpace(versionOutput)

	if crdbVersionAtLeast(version, 26, 2) {
		output, err := execInCockroachdbContainer(t, kubectlOpts, pod,
			"/cockroach/cockroach", "convert-url",
			"--url", connString,
			"--ca-cert=/cockroach/cockroach-certs/ca.crt",
			"--inline")
		require.NoError(t, err, "failed to run cockroach convert-url")
		return strings.TrimSpace(output)
	}

	output, err := execInCockroachdbContainer(t, kubectlOpts, pod,
		"/cockroach/cockroach", "encode-uri",
		connString,
		"--ca-cert=/cockroach/cockroach-certs/ca.crt",
		"--inline")
	require.NoError(t, err, "failed to run cockroach encode-uri")
	return strings.TrimSpace(output)
}

// crdbVersionAtLeast reports whether a CRDB version string (e.g. "v26.1.3") is >= major.minor.
func crdbVersionAtLeast(version string, major, minor int) bool {
	v := strings.TrimPrefix(version, "v")
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return false
	}
	maj, err := strconv.Atoi(parts[0])
	if err != nil {
		return false
	}
	min, err := strconv.Atoi(parts[1])
	if err != nil {
		return false
	}
	if maj != major {
		return maj > major
	}
	return min >= minor
}

// execInCockroachdbContainer runs any command inside the cockroachdb container of a pod.
// This is the base helper used by execSQL and execSQLOnVC.
func execInCockroachdbContainer(
	t *testing.T, kubectlOpts *k8s.KubectlOptions, pod string, cmd ...string,
) (string, error) {
	args := append([]string{"exec", pod, "-c", "cockroachdb", "--"}, cmd...)
	return k8s.RunKubectlAndGetOutputE(t, kubectlOpts, args...)
}

// execSQL runs a SQL statement in the cockroachdb container using certs-dir authentication.
func execSQL(
	t *testing.T, kubectlOpts *k8s.KubectlOptions, pod string, sql string,
) (string, error) {
	return execInCockroachdbContainer(t, kubectlOpts, pod,
		"/cockroach/cockroach", "sql",
		"--certs-dir=/cockroach/cockroach-certs",
		"--host=localhost:26257",
		"-e", sql)
}

// ExecSQL runs a SQL statement in the cockroachdb container using certs-dir authentication.
func ExecSQL(
	t *testing.T, kubectlOpts *k8s.KubectlOptions, pod string, sql string,
) (string, error) {
	return execSQL(t, kubectlOpts, pod, sql)
}

// execSQLOnVC runs a SQL statement in the cockroachdb container against a specific virtual cluster URL.
func execSQLOnVC(
	t *testing.T,
	kubectlOpts *k8s.KubectlOptions,
	pod string,
	vcURI string,
	database string,
	sql string,
) (string, error) {
	cmd := []string{
		"/cockroach/cockroach", "sql",
		"--certs-dir=/cockroach/cockroach-certs",
		"--url", vcURI,
	}
	if database != "" {
		cmd = append(cmd, "--database="+database)
	}
	cmd = append(cmd, "-e", sql)
	return execInCockroachdbContainer(t, kubectlOpts, pod, cmd...)
}

// ValidatePCR validates PCR by verifying virtual cluster configuration and testing failover/failback connections.
// Provide the cluster and namespaces through AdvancedValidationConfig.PCR.
func (r *Region) ValidatePCR(t *testing.T, cfg *AdvancedValidationConfig) {
	validationConfig := mergeValidationConfig(cfg)
	cluster := validationConfig.PCR.Cluster
	primaryNamespace := validationConfig.PCR.PrimaryNamespace
	standbyNamespace := validationConfig.PCR.StandbyNamespace

	require.NotEmpty(t, cluster, "PCR validation requires a cluster context")
	require.NotEmpty(t, primaryNamespace, "PCR validation requires a primary namespace")
	require.NotEmpty(t, standbyNamespace, "PCR validation requires a standby namespace")

	kubeConfig, _ := r.GetCurrentContext(t)

	// Get primary and standby pods
	primaryKubectlOptions := k8s.NewKubectlOptions(cluster, kubeConfig, primaryNamespace)
	standbyKubectlOptions := k8s.NewKubectlOptions(cluster, kubeConfig, standbyNamespace)

	primaryPods := testutil.ListPodsWithRetry(t, primaryKubectlOptions, metav1.ListOptions{
		LabelSelector: LabelSelector,
	})
	require.True(t, len(primaryPods) > 0, "No primary pods found")

	standbyPods := testutil.ListPodsWithRetry(t, standbyKubectlOptions, metav1.ListOptions{
		LabelSelector: LabelSelector,
	})
	require.True(t, len(standbyPods) > 0, "No standby pods found")

	primaryPod := primaryPods[0].Name
	standbyPod := standbyPods[0].Name

	// Step 1: Setup primary cluster for PCR
	t.Log("Step 1: Setting up primary cluster for Physical Cluster Replication")

	// Generate local connection URIs for primary
	primarySystemURI := generateLocalTenantURI("system")
	t.Logf("Connecting to primary system tenant at: %s", primarySystemURI)

	// Enable rangefeed for PCR (required for replication)
	t.Log("Enabling rangefeed on primary cluster (required for PCR)")
	_, err := execSQLOnVC(t, primaryKubectlOptions, primaryPod, primarySystemURI, "", sqlEnableRangefeed)
	require.NoError(t, err)
	t.Log("Rangefeed enabled on primary cluster")

	// Verify primary CrdbCluster CR has virtualCluster.mode set to "primary"
	t.Log("Verifying primary CrdbCluster CR virtualCluster.mode is set to primary")
	primaryVCMode, err := k8s.RunKubectlAndGetOutputE(t, primaryKubectlOptions,
		"get", "crdbcluster", ReleaseName,
		"-o", "jsonpath={.spec.template.spec.virtualCluster.mode}")
	require.NoError(t, err)
	require.Equal(t, "primary", primaryVCMode,
		"Primary CrdbCluster virtualCluster.mode should be primary")
	t.Log("Primary CrdbCluster CR virtualCluster.mode is primary")

	// Verify operator logs show cockroach init was called with --virtualized
	t.Log("Verifying operator logs contain cockroach init --virtualized")
	VerifyInitCommandInOperatorLogs(t, primaryKubectlOptions, "/cockroach/cockroach init --host :26258 --virtualized")
	t.Log("Operator ran cockroach init --virtualized for primary cluster")

	// With --virtualized flag, the 'main' virtual cluster is created automatically
	// We just need to verify it exists and ensure it's in SHARED mode
	t.Log("Verifying main virtual cluster exists on primary (automatically created with --virtualized flag)")
	primaryVCs, err := execSQLOnVC(t, primaryKubectlOptions, primaryPod, primarySystemURI, "", sqlShowVirtualClusters)
	require.NoError(t, err)
	require.Contains(t, primaryVCs, "main", "Primary should have main virtual cluster")
	t.Logf("Main virtual cluster exists on primary\n%s", primaryVCs)

	// Ensure the service is started in SHARED mode
	t.Log("Ensuring main virtual cluster service is in SHARED mode")
	_, err = execSQLOnVC(t, primaryKubectlOptions, primaryPod, primarySystemURI, "", sqlStartMainServiceShared)
	if err != nil && !strings.Contains(err.Error(), "already") {
		t.Logf("Service start returned: %v", err)
	}
	t.Log("Main virtual cluster service is running in SHARED mode")

	// Wait for main virtual cluster service to be ready in SHARED mode
	t.Log("Waiting for main virtual cluster service readiness on primary")
	_, err = retry.DoWithRetryE(t, "wait for main virtual cluster service to be ready in SHARED mode",
		24, 5*time.Second,
		func() (string, error) {
			out, execErr := execSQLOnVC(t, primaryKubectlOptions, primaryPod, primarySystemURI, "", sqlShowVirtualClusters)
			if execErr != nil {
				return "", execErr
			}
			if !strings.Contains(out, "shared") {
				return "", fmt.Errorf("main virtual cluster service not yet in SHARED mode: %s", out)
			}
			return out, nil
		})
	require.NoError(t, err, "main virtual cluster service did not reach SHARED mode")
	t.Log("Main virtual cluster service is ready in SHARED mode")

	// Create replication user on primary with required permissions
	t.Log("Creating replication user on primary cluster")
	createUserSQL := fmt.Sprintf("CREATE USER IF NOT EXISTS %s WITH PASSWORD '%s'", pcrSourceUser, pcrSourcePassword)
	_, err = execSQLOnVC(t, primaryKubectlOptions, primaryPod, primarySystemURI, "", createUserSQL)
	require.NoError(t, err)
	t.Log("Created user: pcr_source")

	t.Log("Granting admin privileges to pcr_source")
	_, err = execSQLOnVC(t, primaryKubectlOptions, primaryPod, primarySystemURI, "", sqlGrantAdminToPCRSource)
	require.NoError(t, err)
	t.Log("Granted admin privileges to pcr_source")

	t.Log("Primary cluster setup complete")

	// Step 2: Setup standby cluster
	t.Log("Step 2: Setting up standby cluster")

	// Generate local connection URI for standby
	standbySystemURI := generateLocalTenantURI("system")
	t.Logf("Connecting to standby system tenant at: %s", standbySystemURI)

	// Enable rangefeed on standby cluster
	t.Log("Enabling rangefeed on standby cluster")
	_, err = execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", sqlEnableRangefeed)
	require.NoError(t, err)
	t.Log("Rangefeed enabled on standby cluster")

	// Verify standby CrdbCluster CR has virtualCluster.mode set to "standby"
	t.Log("Verifying standby CrdbCluster CR virtualCluster.mode is set to standby")
	standbyVCMode, err := k8s.RunKubectlAndGetOutputE(t, standbyKubectlOptions,
		"get", "crdbcluster", ReleaseName,
		"-o", "jsonpath={.spec.template.spec.virtualCluster.mode}")
	require.NoError(t, err)
	require.Equal(t, "standby", standbyVCMode,
		"Standby CrdbCluster virtualCluster.mode should be standby")
	t.Log("Standby CrdbCluster CR virtualCluster.mode is standby")

	// Verify operator logs show cockroach init was called with --virtualized-empty.
	// The operator is installed in the primary namespace and manages both clusters.
	t.Log("Verifying operator logs contain cockroach init --virtualized-empty")
	VerifyInitCommandInOperatorLogs(t, primaryKubectlOptions, "/cockroach/cockroach init --host :26258 --virtualized-empty")
	t.Log("Operator ran cockroach init --virtualized-empty for standby cluster")

	// Verify standby was initialized with --virtualized-empty (no main VC yet)
	t.Log("Verifying standby cluster state (should have no main virtual cluster yet)")
	standbyVCsInitial, err := execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", sqlShowVirtualClusters)
	require.NoError(t, err)
	t.Logf("Standby virtual clusters before replication:\n%s", standbyVCsInitial)
	t.Log("Standby initialized with --virtualized-empty (no main tenant yet)")

	// Create admin user on standby
	t.Log("Creating admin user on standby cluster")
	createAdminSQL := fmt.Sprintf("CREATE USER IF NOT EXISTS %s WITH PASSWORD '%s'", pcrAdminUser, pcrAdminPassword)
	_, err = execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", createAdminSQL)
	require.NoError(t, err)
	_, err = execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", sqlGrantAdminToPCRAdmin)
	require.NoError(t, err)
	t.Log("Created user pcr_admin with admin privileges")
	t.Log("Standby cluster setup complete")

	// Step 3: Set up replication stream from standby to primary
	t.Log("Step 3: Creating replication stream from primary to standby")

	// Step 4a: Generate external connection URI for replication
	// Following: https://www.cockroachlabs.com/docs/stable/set-up-physical-cluster-replication#step-4-start-replication
	t.Log("Generating connection URI for primary cluster using cockroach convert-url")
	primaryClusterDomain := validationConfig.PCR.PrimaryClusterDomain
	if primaryClusterDomain == "" {
		primaryClusterDomain = r.clusterDomain(0)
	}
	primaryHost := fmt.Sprintf("cockroachdb-public.%s.svc.%s:26257", primaryNamespace, primaryClusterDomain)
	primaryConnString := fmt.Sprintf("postgresql://%s:%s@%s?options=-ccluster%%3Dsystem", pcrSourceUser, pcrSourcePassword, primaryHost)
	t.Logf("Primary connection string format: postgresql://pcr_source:***@%s?options=-ccluster%%3Dsystem", primaryHost)

	// Use convert-url to generate the proper connection string with certificates
	encodedPrimaryURI := generateExternalConnectionURI(t, standbyKubectlOptions, standbyPod, primaryConnString)
	t.Logf("Generated encoded connection URI for replication")

	// Step 4b: Create external connection on standby (as per documentation)
	t.Log("Creating external connection on standby cluster")
	createExternalConnSQL := fmt.Sprintf("CREATE EXTERNAL CONNECTION IF NOT EXISTS primary_replication AS '%s'", encodedPrimaryURI)
	_, err = execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", createExternalConnSQL)
	require.NoError(t, err)
	t.Log("External connection 'primary_replication' created on standby")

	// Step 4c: Create the replication stream using the external connection name
	t.Log("Creating replication stream on standby cluster using external connection")
	t.Log("This will create the main virtual cluster on standby and start replicating data from primary")
	createReplicationCmd := sqlCreateReplicationStream
	t.Logf("Executing: %s", createReplicationCmd)

	output, err := execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", createReplicationCmd)
	if err != nil && !strings.Contains(err.Error(), "already exists") && !strings.Contains(output, "already exists") {
		t.Logf("Replication stream creation failed: %v", err)
		t.Logf("Output: %s", output)
		// Debug: Check what tenants exist on primary
		t.Log("Debugging: Checking virtual clusters on primary")
		tenantsOutput, _ := execSQLOnVC(t, primaryKubectlOptions, primaryPod, primarySystemURI, "", sqlShowVirtualClusters)
		t.Logf("Virtual clusters on primary:\n%s", tenantsOutput)
		require.NoError(t, err, "Failed to create replication stream")
	} else {
		t.Log("Replication stream created successfully")
		t.Log("Main virtual cluster now exists on standby and is replicating from primary")
	}

	// Wait for replication stream to be active on standby
	t.Log("Waiting for initial replication stream to become active on standby")
	_, err = retry.DoWithRetryE(t, "wait for replication stream to become active on standby",
		36, 10*time.Second,
		func() (string, error) {
			out, execErr := execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", sqlShowVirtualClusters)
			if execErr != nil {
				return "", execErr
			}
			if !strings.Contains(out, "replicat") {
				return "", fmt.Errorf("replication stream not yet active: %s", out)
			}
			return out, nil
		})
	require.NoError(t, err, "replication stream did not become active on standby")
	t.Log("Initial replication sync complete")

	// Step 4: Verify replication status
	t.Log("Step 4: Verifying replication status")

	t.Log("Checking virtual clusters on standby (should now include main)")
	standbyVCsStatus, err := execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", sqlShowVirtualClusters)
	require.NoError(t, err)
	require.Contains(t, standbyVCsStatus, "main", "Standby should now have main virtual cluster after replication setup")
	t.Logf("Virtual clusters on standby:\n%s", standbyVCsStatus)
	t.Log("Main virtual cluster exists on standby with replication status")

	t.Log("Replication verification complete")

	// Step 5: Test read-only access on standby using a separate reader virtual cluster
	// Following: https://www.cockroachlabs.com/docs/stable/read-from-standby
	t.Log("Step 5: Testing read-only access on standby cluster")

	// Step 6a: Create a reader virtual cluster for read-only access
	// This is the recommended approach per documentation
	t.Log("Creating a reader virtual cluster on standby for read-only access")
	t.Log("This allows read queries without affecting the replication stream")
	_, err = execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", sqlCreateReaderVC)
	if err != nil && !strings.Contains(err.Error(), "already exists") {
		t.Logf("Reader VC creation returned: %v", err)
	}
	t.Log("Reader virtual cluster 'main-reader' created")

	// Step 6b: Start the reader service in SHARED mode
	t.Log("Starting reader virtual cluster service in SHARED mode")
	_, err = execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", sqlStartMainReaderServiceShared)
	if err != nil && !strings.Contains(err.Error(), "already") {
		t.Logf("Service start returned: %v (may already be started)", err)
	}
	t.Log("Reader service started in SHARED mode")

	// Wait for reader virtual cluster service to be ready in SHARED mode
	t.Log("Waiting for reader virtual cluster service to be ready in SHARED mode")
	_, err = retry.DoWithRetryE(t, "wait for main-reader virtual cluster service to be ready in SHARED mode",
		36, 10*time.Second,
		func() (string, error) {
			out, execErr := execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", sqlShowVirtualClusters)
			if execErr != nil {
				return "", execErr
			}
			if !strings.Contains(out, "main-reader") || !strings.Contains(out, "shared") {
				return "", fmt.Errorf("main-reader service not yet in SHARED mode: %s", out)
			}
			return out, nil
		})
	require.NoError(t, err, "main-reader virtual cluster service did not reach SHARED mode")

	// Step 6c: Verify reader virtual cluster exists
	t.Log("Verifying reader virtual cluster status")
	readerVCsStatus, err := execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", sqlShowVirtualClusters)
	require.NoError(t, err)
	require.Contains(t, readerVCsStatus, "main-reader", "Standby should have main-reader virtual cluster")
	t.Logf("Virtual clusters on standby:\n%s", readerVCsStatus)
	t.Log("Reader virtual cluster is ready")

	t.Log("Read-only access test complete")

	// Step 6: Test failover (cutover)
	t.Log("Step 6: Testing failover (promoting standby to primary)")

	// Stop the service first (if running in SHARED mode)
	t.Log("Stopping main virtual cluster service on standby before cutover")
	_, _ = execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", sqlStopMainService)
	t.Log("Service stopped")

	// Wait for the service to fully stop before issuing cutover.
	// Query only the main VC's service_mode to avoid a false positive from
	// main-reader-readonly, which retains SHARED service even after main stops.
	_, err = retry.DoWithRetryE(t, "wait for main virtual cluster service to stop on standby",
		24, 5*time.Second,
		func() (string, error) {
			out, execErr := execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", sqlShowMainVCServiceMode)
			if execErr != nil {
				return "", execErr
			}
			if strings.Contains(out, "shared") {
				return "", fmt.Errorf("main virtual cluster service not yet stopped on standby: %s", out)
			}
			return out, nil
		})
	require.NoError(t, err, "main virtual cluster service did not stop on standby")
	t.Log("Main virtual cluster service fully stopped on standby")

	// Complete replication to latest - this makes the standby writable
	t.Log("Completing replication to latest (this promotes standby to be writable)")
	_, err = execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", sqlCompleteReplicationToLatest)
	if err != nil {
		t.Logf("Cutover command returned: %v", err)
	}
	t.Log("Replication completed to latest")

	t.Log("Waiting for cutover to complete")
	_, err = retry.DoWithRetryE(t, "wait for cutover to complete on standby",
		36, 5*time.Second,
		func() (string, error) {
			out, execErr := execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", sqlShowMainVCDataState)
			if execErr != nil {
				return "", execErr
			}
			if strings.Contains(out, "replicat") {
				return "", fmt.Errorf("cutover not yet complete, still replicating: %s", out)
			}
			return out, nil
		})
	require.NoError(t, err, "cutover did not complete on standby")

	// Step 7: Start the service after cutover
	t.Log("Step 7: Starting service on promoted standby")

	t.Log("Starting main virtual cluster service after cutover")
	_, err = execSQLOnVC(t, standbyKubectlOptions, standbyPod, standbySystemURI, "", sqlStartMainServiceShared)
	if err != nil {
		t.Logf("Service start returned: %v (may already be started)", err)
	}
	t.Log("Service started, standby is now the primary and can accept writes")
}
