package migrate

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/helm-charts/tests/e2e/operator"
	"github.com/cockroachdb/helm-charts/tests/e2e/operator/infra"
	"github.com/cockroachdb/helm-charts/tests/testutil"
	"github.com/cockroachdb/helm-charts/tests/testutil/migration"
	"github.com/gruntwork-io/terratest/modules/helm"
	"github.com/gruntwork-io/terratest/modules/k8s"
	"github.com/gruntwork-io/terratest/modules/random"
	"github.com/gruntwork-io/terratest/modules/retry"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sretry "k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	legacyOperatorPackage = "cockroachdb-certified"
	bundleNamespace       = "cockroachdb-operator-v2"
)

// TestOpenShiftBundleMigration moves OpenShift users of the legacy operator and
// of the legacy chart to the operator bundle. The first case needs an OpenShift
// version that has the legacy operator in OperatorHub.
func TestOpenShiftBundleMigration(t *testing.T) {
	if !infra.OpenShiftOperatorFromOLM() {
		t.Skip("set OPENSHIFT_OPERATOR_BUNDLE_IMAGE or OPENSHIFT_OPERATOR_FROM_OPERATORHUB to run the OpenShift bundle migration")
	}
	setUpOpenShiftMigrationEnv(t)

	t.Run("legacy operator", testLegacyOperatorToBundle)
	t.Run("legacy chart", testLegacyChartToBundle)
}

// testLegacyOperatorToBundle migrates a cluster with the operator chart, removes
// the legacy operator, and then replaces the operator chart with the bundle. The
// bundle can't migrate this cluster itself.
func testLegacyOperatorToBundle(t *testing.T) {
	ns := "cockroach" + strings.ToLower(random.UniqueId())
	kubectlOptions := migrationKubectlOptions(ns)
	bundleOptions := migrationKubectlOptions(bundleNamespace)
	defer cleanUpOpenShiftBundleMigration(t, kubectlOptions, bundleOptions)

	// The legacy operator runs the source cluster.
	legacyOptions := migrationKubectlOptions(migration.OperatorNamespace)
	k8s.CreateNamespace(t, legacyOptions, migration.OperatorNamespace)
	infra.InstallFromOperatorHub(t, legacyOptions, legacyOperatorPackage)
	source := newPublicOperatorSource(t, kubectlOptions, ns)
	source.CreateCluster(t)
	name, crdbCluster := source.CrdbCluster.StatefulSetName, source.CrdbCluster
	testutil.RequireClusterToBeReadyEventuallyTimeout(t, crdbCluster, 600*time.Second)
	testutil.RequireCRDBToFunction(t, crdbCluster, false)
	originalPVCs := snapshotMigrationPVCs(t, kubectlOptions)

	// Migrate with the operator chart, in the order of the migration guide.
	k8s.RunKubectl(t, kubectlOptions, "label", v1alpha1CrdbClusterResource, name, "crdb.io/skip-reconcile=true")
	k8s.RunKubectl(t, kubectlOptions, "annotate", v1alpha1CrdbClusterResource, name,
		"crdb.cockroachlabs.com/cloudProvider="+cloudProvider, "crdb.cockroachlabs.com/regionCode="+cloudRegion)
	patchOperatorHubWebhooksForCoexistence(t)
	installMigrationOperatorWithValues(t, kubectlOptions, ns, map[string]string{"openshiftSCCCompatibility": "true"})
	k8s.RunKubectl(t, kubectlOptions, "label", v1beta1CrdbClusterResource, name, "crdb.io/migrate=start")
	waitForMigrationPhase(t, kubectlOptions, name, phasePodMigration, 10*time.Minute)
	waitForCrdbNodeCount(t, kubectlOptions, name, crdbCluster.DesiredNodes, 30*time.Minute)
	// Finalization waits for matchPolicy: Exact, and OLM can reset the webhooks at any time.
	retry.DoWithRetry(t, "wait for finalization", 90, 10*time.Second, func() (string, error) {
		patchOperatorHubWebhooksForCoexistence(t)
		phase, err := k8s.RunKubectlAndGetOutputE(t, kubectlOptions, "get", v1beta1CrdbClusterResource, name,
			"-o", "jsonpath={.status.migration.settledPhase}")
		if err == nil && phase != phaseFinalization {
			err = fmt.Errorf("settled phase is %q", phase)
		}
		if current, _ := k8s.RunKubectlAndGetOutputE(t, kubectlOptions, "get", v1beta1CrdbClusterResource, name,
			"-o", "jsonpath={.status.migration.phase}"); current == phaseStopped {
			logMigrationResources(t, kubectlOptions, name)
			logMigrationEvents(t, kubectlOptions, name)
			return "", retry.FatalError{Underlying: fmt.Errorf("migration stopped before finalization")}
		}
		return phase, err
	})
	waitForSettledFinalization(t, kubectlOptions, name)
	infra.RequireOpenShiftPodSecurity(t, kubectlOptions)

	// OLM can reset the webhooks, so the guide checks them again before handoff.
	patchOperatorHubWebhooksForCoexistence(t)
	deleteStatefulSetAndWaitGone(t, kubectlOptions, name, 3*time.Minute)
	waitForMigrationPhase(t, kubectlOptions, name, phaseComplete, 3*time.Minute)
	requireMigrationComplete(t, kubectlOptions, name)
	crdbCluster.ClientSecret = name + "-client-secret"
	crdbCluster.NodeSecret = name + "-node-secret"
	requireMigratedOpenShiftCluster := func() {
		testutil.RequireCRDBClusterToBeReadyEventuallyTimeout(t, kubectlOptions, crdbCluster, 600*time.Second)
		infra.RequireOpenShiftPodSecurity(t, kubectlOptions)
		requireMigrationPVCsPreserved(t, kubectlOptions, originalPVCs)
		testutil.RequireCRDBToFunction(t, crdbCluster, true)
	}
	requireMigratedOpenShiftCluster()

	// Remove the legacy operator.
	require.NoError(t, infra.UninstallFromOperatorHubE(t, legacyOptions, legacyOperatorPackage, false))
	k8s.RunKubectl(t, legacyOptions, "wait", "deployment/"+migration.OperatorDeploymentName, "--for=delete", "--timeout=3m")
	removeCoexistenceMetadata(t, kubectlOptions, name)
	pruneStoredVersions(t, kubectlOptions, name)
	disableMigrationMode(t, kubectlOptions)
	requireMigratedOpenShiftCluster()

	// Move to the bundle. The databases must not notice.
	podsBefore := cockroachPodUIDs(t, kubectlOptions)
	helm.Delete(t, &helm.Options{KubectlOptions: kubectlOptions}, autoMigrationOperatorRelease, true)
	require.NoError(t, infra.DeleteOperatorWebhooksE(t, kubectlOptions, "-"+ns))
	k8s.CreateNamespace(t, bundleOptions, bundleNamespace)
	infra.InstallOLMOperator(t, bundleOptions)
	for range 12 {
		require.Equal(t, podsBefore, cockroachPodUIDs(t, kubectlOptions), "moving to the bundle restarted CockroachDB pods")
		time.Sleep(15 * time.Second)
	}
	requireMigratedOpenShiftCluster()

	// The bundle has to manage the cluster, so let it roll the pods once.
	k8s.RunKubectl(t, kubectlOptions, "patch", v1beta1CrdbClusterResource, name, "--type=merge",
		"-p", `{"spec":{"template":{"spec":{"podTemplate":{"metadata":{"annotations":{"e2e/rolled-by":"bundle"}}}}}}}`)
	retry.DoWithRetry(t, "wait for the bundle to roll "+name, 90, 10*time.Second, func() (string, error) {
		pods := cockroachPodUIDs(t, kubectlOptions)
		replaced := !slices.ContainsFunc(pods, func(uid string) bool { return slices.Contains(podsBefore, uid) })
		if len(pods) != crdbCluster.DesiredNodes || !replaced {
			return "", fmt.Errorf("pods are still rolling: before %v, now %v", podsBefore, pods)
		}
		return "rolled", nil
	})
	requireMigratedOpenShiftCluster()
}

// testLegacyChartToBundle lets the bundle migrate a StatefulSet of the legacy
// chart. The pods keep the user of the StatefulSet, so they keep its SCC too.
func testLegacyChartToBundle(t *testing.T) {
	ns := "cockroach" + strings.ToLower(random.UniqueId())
	kubectlOptions := migrationKubectlOptions(ns)
	bundleOptions := migrationKubectlOptions(bundleNamespace)
	defer cleanUpOpenShiftBundleMigration(t, kubectlOptions, bundleOptions)

	// The legacy chart sets a fixed user, which its users have to allow themselves.
	k8s.CreateNamespace(t, kubectlOptions, ns)
	k8s.RunKubectl(t, kubectlOptions, "create", "rolebinding", "legacy-chart-anyuid",
		"--clusterrole=system:openshift:scc:anyuid", "--group=system:serviceaccounts:"+ns)
	name, crdbCluster := installHelmSourceCluster(t, kubectlOptions, ns)
	testutil.RequireCRDBClusterToBeReadyEventuallyTimeout(t, kubectlOptions, crdbCluster, 600*time.Second)
	testutil.RequireCRDBToFunction(t, crdbCluster, false)
	sourceIdentity := snapshotSourceIdentity(t, kubectlOptions, name)
	originalPVCs := snapshotMigrationPVCs(t, kubectlOptions)

	k8s.CreateNamespace(t, bundleOptions, bundleNamespace)
	infra.InstallOLMOperator(t, bundleOptions)
	k8s.RunKubectl(t, kubectlOptions, "label", "sts", name, "crdb.io/migrate=start")
	waitForMigrationPhase(t, kubectlOptions, name, phasePodMigration, 10*time.Minute)
	waitForCrdbNodeCount(t, kubectlOptions, name, crdbCluster.DesiredNodes, 30*time.Minute)
	waitForSettledFinalization(t, kubectlOptions, name)
	deleteStatefulSetAndWaitGone(t, kubectlOptions, name, 3*time.Minute)
	waitForMigrationPhase(t, kubectlOptions, name, phaseComplete, 3*time.Minute)

	requireMigrationComplete(t, kubectlOptions, name)
	requireSourceIdentity(t, kubectlOptions, name, sourceIdentity)
	infra.RequireOpenShiftPodSecurity(t, kubectlOptions)
	requireMigrationPVCsPreserved(t, kubectlOptions, originalPVCs)
	crdbCluster.ClientSecret = name + "-client-secret"
	crdbCluster.NodeSecret = name + "-node-secret"
	testutil.RequireCRDBToFunction(t, crdbCluster, true)
}

// setUpOpenShiftMigrationEnv creates an OpenShift cluster, or reuses one, and
// points the helpers of this package at it instead of the k3d cluster.
func setUpOpenShiftMigrationEnv(t *testing.T) {
	t.Helper()
	region := &operator.Region{
		NodeCount: 3,
		Provider:  infra.ProviderOpenShift,
		Clients:   map[string]client.Client{},
		Namespace: map[string]string{},
		Clusters: []string{fmt.Sprintf("%s-%s-%s",
			infra.ProviderOpenShift, operator.Clusters[0], strings.ToLower(random.UniqueId()))},
	}
	provider := infra.ProviderFactory(infra.ProviderOpenShift, region)
	t.Cleanup(func() { provider.TeardownInfra(t) })
	provider.SetUpInfra(t)

	migrationKubeConfig, _ = region.GetCurrentContext(t)
	k3dClusterName = region.Clusters[0]
	cloudProvider, cloudRegion = infra.ProviderGCP, region.RegionCodes[0]
	require.NoError(t, initMigrationClient())
}

// OLM generates the names of the legacy webhooks, so find them by API version.
func patchOperatorHubWebhooksForCoexistence(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	exact := admissionregistrationv1.Exact
	isLegacy := func(rules []admissionregistrationv1.RuleWithOperations) bool {
		return slices.ContainsFunc(rules, func(rule admissionregistrationv1.RuleWithOperations) bool {
			return slices.Contains(rule.APIGroups, "crdb.cockroachlabs.com") &&
				slices.Equal(rule.APIVersions, []string{"v1alpha1"})
		})
	}

	setExact := func(webhookPolicy **admissionregistrationv1.MatchPolicyType, config client.Object) error {
		if *webhookPolicy != nil && **webhookPolicy == exact {
			return nil
		}
		*webhookPolicy = &exact
		return k8sClient.Update(ctx, config)
	}

	// Retry, because OLM also writes these objects.
	var validatingCount, mutatingCount int
	require.NoError(t, k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		validatingCount, mutatingCount = 0, 0
		var validating admissionregistrationv1.ValidatingWebhookConfigurationList
		if err := k8sClient.List(ctx, &validating); err != nil {
			return err
		}
		for _, config := range validating.Items {
			for i := range config.Webhooks {
				if isLegacy(config.Webhooks[i].Rules) {
					validatingCount++
					if err := setExact(&config.Webhooks[i].MatchPolicy, &config); err != nil {
						return err
					}
				}
			}
		}
		var mutating admissionregistrationv1.MutatingWebhookConfigurationList
		if err := k8sClient.List(ctx, &mutating); err != nil {
			return err
		}
		for _, config := range mutating.Items {
			for i := range config.Webhooks {
				if isLegacy(config.Webhooks[i].Rules) {
					mutatingCount++
					if err := setExact(&config.Webhooks[i].MatchPolicy, &config); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}))
	require.Equal(t, 1, validatingCount, "validating webhooks of the legacy operator")
	require.Equal(t, 1, mutatingCount, "mutating webhooks of the legacy operator")
}

func cockroachPodUIDs(t *testing.T, options *k8s.KubectlOptions) []string {
	var uids []string
	for _, pod := range testutil.ListPodsWithRetry(t, options, metav1.ListOptions{LabelSelector: operator.LabelSelector}) {
		uids = append(uids, string(pod.UID))
	}
	slices.Sort(uids)
	return uids
}

// cleanUpOpenShiftBundleMigration works from any step of the test, so it ignores
// what is already gone.
func cleanUpOpenShiftBundleMigration(t *testing.T, kubectlOptions, bundleOptions *k8s.KubectlOptions) {
	testutil.CaptureFailureArtifacts(t, kubectlOptions)
	legacyOptions := migrationKubectlOptions(migration.OperatorNamespace)
	_ = helm.DeleteE(t, &helm.Options{KubectlOptions: kubectlOptions}, releaseName, true)
	_ = k8s.RunKubectlE(t, kubectlOptions, "delete", "crdbclusters.crdb.cockroachlabs.com", "--all",
		"--ignore-not-found=true", "--timeout=2m")
	waitForClusterResourcesGone(t, kubectlOptions)
	if _, err := k8s.GetNamespaceE(t, legacyOptions, migration.OperatorNamespace); err == nil {
		_ = infra.UninstallFromOperatorHubE(t, legacyOptions, legacyOperatorPackage, false)
	}
	if _, err := k8s.GetNamespaceE(t, bundleOptions, bundleNamespace); err == nil {
		_ = infra.UninstallOLMOperatorE(t, bundleOptions)
	}
	uninstallMigrationOperator(t, kubectlOptions)
	k8s.RunKubectl(t, kubectlOptions, "delete", "priorityclass", "operator-critical", "--ignore-not-found")
	for _, namespace := range []string{kubectlOptions.Namespace, bundleNamespace, migration.OperatorNamespace} {
		// Without an operator, finalizers can block this forever. Teardown has to run after it.
		if err := k8s.RunKubectlE(t, legacyOptions, "delete", "namespace", namespace,
			"--ignore-not-found=true", "--timeout=3m"); err != nil {
			t.Errorf("deleting namespace %s: %v", namespace, err)
		}
	}
}
