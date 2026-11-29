package mock

import (
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSetName_WindowDirTranslatorMapsContainerPathToHostRelative(t *testing.T) {
	t.Cleanup(func() { SetWindowDirTranslator(nil) })

	hostRepo := t.TempDir()
	hostProject := filepath.Join(hostRepo, "services", "orders")
	containerProject := "/workspace"

	// Without a translator, an in-container absolute path stays absolute
	// (which commit refuses as non-portable).
	require.Equal(t, "/workspace/pkg/api", setName("/workspace/pkg/api", hostRepo))

	SetWindowDirTranslator(func(dir string) string {
		clean := path.Clean(filepath.ToSlash(dir))
		if clean == containerProject {
			return hostProject
		}
		if strings.HasPrefix(clean, containerProject+"/") {
			rel := strings.TrimPrefix(clean, containerProject+"/")
			return filepath.Join(hostProject, filepath.FromSlash(rel))
		}
		return dir
	})

	require.Equal(t, "services/orders", setName("/workspace", hostRepo))
	require.Equal(t, "services/orders/pkg/api", setName("/workspace/pkg/api", hostRepo))
	// Paths outside the mapped container project stay absolute so commit
	// fails closed instead of silently writing an escaped relative path.
	require.Equal(t, "/etc/passwd", setName("/etc/passwd", hostRepo))
	require.Equal(t, "/workspace2/pkg/api", setName("/workspace2/pkg/api", hostRepo))
	require.Equal(t, "", setName("", hostRepo))
}
