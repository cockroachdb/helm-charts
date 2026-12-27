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
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	subscriptionResource = "subscriptions.operators.coreos.com"
	csvResource          = "clusterserviceversions.operators.coreos.com"

	legacySubscription = "cockroachdb-certified"
	bundleNamespace    = "cockroachdb-operator-v2"

	// Manual approval keeps OLM from upgrading the legacy operator during migration.
	legacySubscriptionManifest = `apiVersion: v1
kind: Namespace
metadata:
  name: %[1]s
---
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: %[2]s
  namespace: %[1]s
spec: {}
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: %[2]s
  namespace: %[1]s
spec:
  channel: stable
  name: cockroachdb-certified
  source: certified-operators
  sourceNamespace: openshift-marketplace
  installPlanApproval: Manual
`
)

// TestOpenShiftBundleMigration moves OpenShift users of the legacy operator and
// of the legacy chart to the operator bundle. The certified catalog of the
// OpenShift version must have the legacy operator.
func TestOpenShiftBundleMigration(t *testing.T) {
	bundleImage := infra.OpenShiftOperatorBundleImage()
	if bundleImage == "" {
		t.Skip("set OPENSHIFT_OPERATOR_BUNDLE_IMAGE to run the OpenShift bundle migration")
	}
	setUpOpenShiftMigrationEnv(t)

	t.Run("legacy operator from OperatorHub", func(t *testing.T) {
		testLegacyOperatorToBundle(t, bundleImage)
	})
	t.Run("legacy chart", func(t *testing.T) {
		testLegacyChartToBundle(t, bundleImage)
	})
}

// testLegacyOperatorToBundle migrates a cluster with the operator chart, removes
// the legacy operator, and then replaces the operator chart with the bundle. The
// bundle can't migrate this cluster itself.
func testLegacyOperatorToBundle(t *testing.T, bundleImage string) {
	ns := "cockroach" + strings.ToLower(random.UniqueId())
	kubectlOptions := migrationKubectlOptions(ns)
	bundleOptions := migrationKubectlOptions(bundleNamespace)
	defer cleanUpOpenShiftBundleMigration(t, kubectlOptions, bundleOptions)

	// The legacy operator runs the source cluster.
	installLegacyOperatorFromOperatorHub(t)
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
	uninstallLegacyOperatorFromOperatorHub(t)
	removeCoexistenceMetadata(t, kubectlOptions, name)
	pruneStoredVersions(t, kubectlOptions, name)
	disableMigrationMode(t, kubectlOptions)
	requireMigratedOpenShiftCluster()

	// Move to the bundle. The databases must not notice.
	podsBefore := cockroachPodUIDs(t, kubectlOptions)
	helm.Delete(t, &helm.Options{KubectlOptions: kubectlOptions}, autoMigrationOperatorRelease, true)
	require.NoError(t, infra.DeleteOperatorWebhooksE(t, kubectlOptions, "-"+ns))
	k8s.CreateNamespace(t, bundleOptions, bundleNamespace)
	infra.InstallOperatorBundle(t, bundleOptions, bundleImage)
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
func testLegacyChartToBundle(t *testing.T, bundleImage string) {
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
	infra.InstallOperatorBundle(t, bundleOptions, bundleImage)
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

func installLegacyOperatorFromOperatorHub(t *testing.T) {
	t.Helper()
	options := migrationKubectlOptions(migration.OperatorNamespace)
	k8s.KubectlApplyFromString(t, options,
		fmt.Sprintf(legacySubscriptionManifest, migration.OperatorNamespace, legacySubscription))

	installPlan := waitForLegacySubscription(t, options, "{.status.installPlanRef.name}")
	k8s.RunKubectl(t, options, "patch", "installplans.operators.coreos.com", installPlan,
		"--type=merge", "-p", `{"spec":{"approved":true}}`)
	csv := waitForLegacySubscription(t, options, "{.status.installedCSV}")
	k8s.RunKubectl(t, options, "wait", csvResource+"/"+csv,
		"--for=jsonpath={.status.phase}=Succeeded", "--timeout=10m")
}

func waitForLegacySubscription(t *testing.T, options *k8s.KubectlOptions, path string) string {
	t.Helper()
	return retry.DoWithRetry(t, "wait for "+path+" of the legacy Subscription", 60, 5*time.Second, func() (string, error) {
		value, err := k8s.RunKubectlAndGetOutputE(t, options, "get", subscriptionResource, legacySubscription,
			"-o", "jsonpath="+path)
		if err == nil && value == "" {
			err = fmt.Errorf("%s is not set yet", path)
		}
		return value, err
	})
}

func uninstallLegacyOperatorFromOperatorHub(t *testing.T) {
	t.Helper()
	options := migrationKubectlOptions(migration.OperatorNamespace)
	csv := waitForLegacySubscription(t, options, "{.status.installedCSV}")
	k8s.RunKubectl(t, options, "delete", subscriptionResource, legacySubscription)
	k8s.RunKubectl(t, options, "delete", csvResource, csv)
	k8s.RunKubectl(t, options, "wait", "deployment/"+migration.OperatorDeploymentName, "--for=delete", "--timeout=3m")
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

	validatingCount, mutatingCount := 0, 0
	var validating admissionregistrationv1.ValidatingWebhookConfigurationList
	require.NoError(t, k8sClient.List(ctx, &validating))
	for _, config := range validating.Items {
		for i := range config.Webhooks {
			if isLegacy(config.Webhooks[i].Rules) {
				config.Webhooks[i].MatchPolicy = &exact
				require.NoError(t, k8sClient.Update(ctx, &config))
				validatingCount++
			}
		}
	}
	var mutating admissionregistrationv1.MutatingWebhookConfigurationList
	require.NoError(t, k8sClient.List(ctx, &mutating))
	for _, config := range mutating.Items {
		for i := range config.Webhooks {
			if isLegacy(config.Webhooks[i].Rules) {
				config.Webhooks[i].MatchPolicy = &exact
				require.NoError(t, k8sClient.Update(ctx, &config))
				mutatingCount++
			}
		}
	}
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
	_ = k8s.RunKubectlE(t, legacyOptions, "delete", subscriptionResource, "--all", "--ignore-not-found=true")
	_ = k8s.RunKubectlE(t, legacyOptions, "delete", csvResource, "--all", "--ignore-not-found=true")
	if _, err := k8s.GetNamespaceE(t, bundleOptions, bundleNamespace); err == nil {
		_ = infra.UninstallOperatorBundleE(t, bundleOptions)
	}
	uninstallMigrationOperator(t, kubectlOptions)
	k8s.RunKubectl(t, kubectlOptions, "delete", "priorityclass", "operator-critical", "--ignore-not-found")
	for _, namespace := range []string{kubectlOptions.Namespace, bundleNamespace, migration.OperatorNamespace} {
		k8s.RunKubectl(t, legacyOptions, "delete", "namespace", namespace, "--ignore-not-found=true")
	}
}
