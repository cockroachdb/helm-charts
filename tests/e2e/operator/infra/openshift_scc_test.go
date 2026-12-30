package infra

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestFirstOpenShiftID(t *testing.T) {
	id, err := firstOpenShiftID("1000680000/10000")
	require.NoError(t, err)
	require.EqualValues(t, 1000680000, id)
	for _, invalid := range []string{"", "1000680000", "abc/10000"} {
		_, err := firstOpenShiftID(invalid)
		require.Error(t, err, invalid)
	}
}

func TestCheckRestrictedPod(t *testing.T) {
	const id = int64(1000680000)
	for _, tc := range []struct {
		name    string
		change  func(*corev1.Pod)
		wantErr string
	}{
		{name: "assigned by OpenShift", change: func(*corev1.Pod) {}},
		{
			name:    "other SCC",
			change:  func(pod *corev1.Pod) { pod.Annotations[openShiftAdmittedSCCAnnotation] = "anyuid" },
			wantErr: `SCC "anyuid"`,
		},
		{
			name:    "fixed fsGroup",
			change:  func(pod *corev1.Pod) { pod.Spec.SecurityContext.FSGroup = new(int64(1000)) },
			wantErr: "fsGroup",
		},
		{
			name:    "init container with another user",
			change:  func(pod *corev1.Pod) { pod.Spec.InitContainers[0].SecurityContext.RunAsUser = new(int64(1000)) },
			wantErr: "container init",
		},
		{
			name:    "no user",
			change:  func(pod *corev1.Pod) { pod.Spec.Containers[0].SecurityContext = nil },
			wantErr: "container cockroachdb",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assigned := func() *corev1.SecurityContext { return &corev1.SecurityContext{RunAsUser: new(id)} }
			pod := corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "cockroachdb-0",
					Annotations: map[string]string{openShiftAdmittedSCCAnnotation: openShiftRestrictedSCC},
				},
				Spec: corev1.PodSpec{
					SecurityContext: &corev1.PodSecurityContext{FSGroup: new(id)},
					InitContainers:  []corev1.Container{{Name: "init", SecurityContext: assigned()}},
					Containers:      []corev1.Container{{Name: "cockroachdb", SecurityContext: assigned()}},
				},
			}
			tc.change(&pod)
			err := checkRestrictedPod(pod, id, id)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}
