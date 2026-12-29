package infra

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gruntwork-io/terratest/modules/k8s"
	"github.com/gruntwork-io/terratest/modules/retry"
)

const (
	catalogNamespace     = "openshift-marketplace"
	certifiedCatalog     = "certified-operators"
	catalogResource      = "catalogsources.operators.coreos.com"
	packageResource      = "packagemanifests.packages.operators.coreos.com"
	subscriptionResource = "subscriptions.operators.coreos.com"
	csvResource          = "clusterserviceversions.operators.coreos.com"

	// Manual approval keeps OLM from updating the operator during a test.
	operatorHubManifest = `apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: %[1]s
spec: {}
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: %[1]s
spec:
  channel: stable
  name: %[1]s
  source: certified-operators
  sourceNamespace: openshift-marketplace
  installPlanApproval: Manual
`
)

// OperatorHubHasPackage reports whether the certified catalog of this OpenShift
// version has the package. A new cluster needs some time to load the catalog.
func OperatorHubHasPackage(t *testing.T, kubectlOptions *k8s.KubectlOptions, packageName string) bool {
	t.Helper()
	options := *kubectlOptions
	options.Namespace = catalogNamespace
	k8s.RunKubectl(t, &options, "wait", catalogResource+"/"+certifiedCatalog,
		"--for=jsonpath={.status.connectionState.lastObservedState}=READY", "--timeout=10m")
	packages := retry.DoWithRetry(t, "list the packages of "+certifiedCatalog, 60, 5*time.Second, func() (string, error) {
		out, err := k8s.RunKubectlAndGetOutputE(t, &options, "get", packageResource,
			"-l", "catalog="+certifiedCatalog, "-o", "jsonpath={range .items[*]}{.metadata.name}{\"\\n\"}{end}")
		if err == nil && strings.TrimSpace(out) == "" {
			err = fmt.Errorf("%s has no packages yet", certifiedCatalog)
		}
		return out, err
	})
	return containsLine(packages, packageName)
}

func containsLine(lines, want string) bool {
	for line := range strings.Lines(lines) {
		if strings.TrimSpace(line) == want {
			return true
		}
	}
	return false
}

// InstallFromOperatorHub subscribes the namespace to the package for all
// namespaces, approves the InstallPlan and waits for the operator.
func InstallFromOperatorHub(t *testing.T, kubectlOptions *k8s.KubectlOptions, packageName string) {
	t.Helper()
	k8s.KubectlApplyFromString(t, kubectlOptions, fmt.Sprintf(operatorHubManifest, packageName))
	installPlan := waitForSubscription(t, kubectlOptions, packageName, "{.status.installPlanRef.name}")
	k8s.RunKubectl(t, kubectlOptions, "patch", "installplans.operators.coreos.com", installPlan,
		"--type=merge", "-p", `{"spec":{"approved":true}}`)
	csv := waitForSubscription(t, kubectlOptions, packageName, "{.status.installedCSV}")
	k8s.RunKubectl(t, kubectlOptions, "wait", csvResource+"/"+csv,
		"--for=jsonpath={.status.phase}=Succeeded", "--timeout=10m")
}

func waitForSubscription(t *testing.T, kubectlOptions *k8s.KubectlOptions, name, path string) string {
	t.Helper()
	return retry.DoWithRetry(t, "wait for "+path+" of Subscription "+name, 60, 5*time.Second, func() (string, error) {
		value, err := k8s.RunKubectlAndGetOutputE(t, kubectlOptions, "get", subscriptionResource, name, "-o", "jsonpath="+path)
		if err == nil && value == "" {
			err = fmt.Errorf("%s is not set yet", path)
		}
		return value, err
	})
}

// UninstallFromOperatorHubE deletes the Subscription and the operator. The CRDs
// stay, like with OLM, unless deleteCRDs is set. It ignores what is already gone.
func UninstallFromOperatorHubE(
	t *testing.T, kubectlOptions *k8s.KubectlOptions, packageName string, deleteCRDs bool,
) error {
	t.Helper()
	csv, err := k8s.RunKubectlAndGetOutputE(t, kubectlOptions, "get", subscriptionResource, packageName,
		"--ignore-not-found=true", "-o", "jsonpath={.status.installedCSV}")
	if err != nil {
		return err
	}
	remove := func(args ...string) error {
		return k8s.RunKubectlE(t, kubectlOptions,
			append([]string{"delete", "--ignore-not-found=true", "--timeout=5m"}, args...)...)
	}
	if err := remove(subscriptionResource, packageName); err != nil {
		return err
	}
	if csv != "" {
		if deleteCRDs {
			crds, err := k8s.RunKubectlAndGetOutputE(t, kubectlOptions, "get", csvResource, csv,
				"-o", "jsonpath={.spec.customresourcedefinitions.owned[*].name}")
			if err != nil {
				return err
			}
			// The operator still runs, so it can remove the finalizers of its resources.
			if err := remove(append([]string{"crd"}, strings.Fields(crds)...)...); err != nil {
				return err
			}
		}
		if err := remove(csvResource, csv); err != nil {
			return err
		}
	}
	return remove("operatorgroups.operators.coreos.com", packageName)
}
