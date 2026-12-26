package infra

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/cockroachdb/helm-charts/tests/e2e/operator"
	"github.com/cockroachdb/helm-charts/tests/testutil"
	"github.com/gruntwork-io/terratest/modules/k8s"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	openShiftAdmittedSCCAnnotation = "openshift.io/scc"
	openShiftUIDRangeAnnotation    = "openshift.io/sa.scc.uid-range"
	openShiftGroupsAnnotation      = "openshift.io/sa.scc.supplemental-groups"
	openShiftRestrictedSCC         = "restricted-v2"
)

// RequireOpenShiftPodSecurity checks that OpenShift chose the user and group of
// the CockroachDB pods and admitted them under restricted-v2. If the cluster
// sets its own runAsUser, the pods must run as that user under another SCC.
func RequireOpenShiftPodSecurity(t *testing.T, kubectlOptions *k8s.KubectlOptions) {
	t.Helper()
	namespace := k8s.GetNamespace(t, kubectlOptions, kubectlOptions.Namespace)
	uid, err := firstOpenShiftID(namespace.Annotations[openShiftUIDRangeAnnotation])
	require.NoError(t, err)
	fsGroup, err := firstOpenShiftID(namespace.Annotations[openShiftGroupsAnnotation])
	require.NoError(t, err)
	customUser, err := k8s.RunKubectlAndGetOutputE(t, kubectlOptions,
		"get", "crdbclusters.v1beta1.crdb.cockroachlabs.com",
		"-o", "jsonpath={.items[*].spec.template.spec.podTemplate.spec.securityContext.runAsUser}")
	require.NoError(t, err)

	pods := testutil.ListPodsWithRetry(t, kubectlOptions, metav1.ListOptions{LabelSelector: operator.LabelSelector})
	require.NotEmpty(t, pods)
	for _, pod := range pods {
		if customUser == "" {
			require.NoError(t, checkRestrictedPod(pod, uid, fsGroup))
			continue
		}
		require.NotEqual(t, openShiftRestrictedSCC, pod.Annotations[openShiftAdmittedSCCAnnotation],
			"pod %s with its own user", pod.Name)
		require.NotNil(t, pod.Spec.SecurityContext)
		require.NotNil(t, pod.Spec.SecurityContext.RunAsUser)
		require.Equal(t, customUser, strconv.FormatInt(*pod.Spec.SecurityContext.RunAsUser, 10), "user of pod %s", pod.Name)
	}
}

// checkRestrictedPod returns an error unless restricted-v2 admitted the pod with
// the given IDs. Admission sets the user on each container and the fsGroup on
// the pod.
func checkRestrictedPod(pod corev1.Pod, uid, fsGroup int64) error {
	if scc := pod.Annotations[openShiftAdmittedSCCAnnotation]; scc != openShiftRestrictedSCC {
		return fmt.Errorf("pod %s runs under SCC %q, expected %q", pod.Name, scc, openShiftRestrictedSCC)
	}
	podContext := pod.Spec.SecurityContext
	if podContext == nil || podContext.FSGroup == nil || *podContext.FSGroup != fsGroup {
		return fmt.Errorf("pod %s doesn't have fsGroup %d of its namespace", pod.Name, fsGroup)
	}
	containers := append(append([]corev1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...)
	for _, container := range containers {
		user := podContext.RunAsUser
		if container.SecurityContext != nil && container.SecurityContext.RunAsUser != nil {
			user = container.SecurityContext.RunAsUser
		}
		if user == nil || *user != uid {
			return fmt.Errorf("container %s of pod %s doesn't run as user %d of its namespace", container.Name, pod.Name, uid)
		}
	}
	return nil
}

// firstOpenShiftID returns the first ID of a range such as 1000680000/10000.
// restricted-v2 assigns that ID to pods that don't set one.
func firstOpenShiftID(idRange string) (int64, error) {
	first, _, ok := strings.Cut(idRange, "/")
	if !ok {
		return 0, fmt.Errorf("unexpected OpenShift ID range %q", idRange)
	}
	return strconv.ParseInt(first, 10, 64)
}
