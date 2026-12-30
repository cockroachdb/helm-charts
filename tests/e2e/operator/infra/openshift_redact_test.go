package infra

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestRunOpenShiftInstallerHidesPassword checks that the kubeadmin password never reaches
// the output, because CI job logs are public while the cluster runs.
func TestRunOpenShiftInstallerHidesPassword(t *testing.T) {
	const password = "aB3dE-fG4hI-jK5lM-nO6pQ"

	var output strings.Builder
	cmd := exec.Command("sh", "-c", `printf '%s\n' "$1"; printf '%s' "$2" >&2`, "sh",
		`level=info msg="Login to the console with user: \"kubeadmin\", and password: \"`+password+`\""`,
		`level=info msg="no newline, `+password+`"`)
	require.NoError(t, runRedacted(cmd, &output))

	require.NotContains(t, output.String(), password)
	require.Contains(t, output.String(), `user: \"kubeadmin\", and password: \"<redacted>\"`)
	require.Contains(t, output.String(), "no newline, <redacted>")

	require.Error(t, runRedacted(exec.Command("sh", "-c", "exit 3"), &output))
}

// TestRunRedactedIgnoresBackgroundChildren checks that a process the command leaves
// behind, which still holds its output, doesn't block the test run.
func TestRunRedactedIgnoresBackgroundChildren(t *testing.T) {
	outputWait = 100 * time.Millisecond
	t.Cleanup(func() { outputWait = 10 * time.Second })

	var output strings.Builder
	start := time.Now()
	require.NoError(t, runRedacted(exec.Command("sh", "-c", "echo done; sleep 5 &"), &output))
	require.Less(t, time.Since(start), 3*time.Second)
	require.Contains(t, output.String(), "done")
}
