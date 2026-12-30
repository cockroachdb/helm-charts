package infra

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestK3dImageImportRetries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		attempts []string
		calls    int
		wantErr  bool
	}{
		{name: "first import works", attempts: []string{"exit 0"}, calls: 1},
		{name: "first import hangs", attempts: []string{"exec sleep 60", "exit 0"}, calls: 2},
		{name: "first import fails", attempts: []string{"exit 1", "exit 0"}, calls: 2},
		{name: "both imports hang", attempts: []string{"exec sleep 60", "exec sleep 60"}, calls: 2, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			k3d := "#!/bin/sh\necho \"$*\" >> " + calls + "\ncase $(wc -l < " + calls + " | tr -d ' ') in\n"
			for i, attempt := range tc.attempts {
				k3d += string(rune('1'+i)) + ") " + attempt + " ;;\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "k3d"), []byte(k3d+"esac\n"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\necho linux/amd64\n"), 0755))

			cmd := exec.Command("bash", "-c",
				`set -euo pipefail; source ../../../k3d/images.sh; import_container_images test-cluster || exit 1`)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "TMPDIR="+dir,
				"K3D_PATH="+filepath.Join(dir, "k3d"), "REQUIRED_IMAGES=test-image", "K3D_IMPORT_TIMEOUT=1")
			out, err := cmd.CombinedOutput()
			if tc.wantErr {
				require.Error(t, err, string(out))
			} else {
				require.NoError(t, err, string(out))
			}

			got, err := os.ReadFile(calls)
			require.NoError(t, err)
			require.Equal(t, tc.calls, strings.Count(string(got), "image import "), string(got))
			archives, err := filepath.Glob(filepath.Join(dir, "k3d-images.*"))
			require.NoError(t, err)
			require.Empty(t, archives)
		})
	}
}
