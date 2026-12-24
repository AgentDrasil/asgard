package version

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLdflagsStamp(t *testing.T) {
	t.Parallel()

	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not on PATH")
	}
	const want = "2026-01-02-03-04-05:deadbeef"
	bin := filepath.Join(t.TempDir(), "printver")
	build := exec.Command(goBin, "build",
		"-ldflags", "-X github.com/AgentDrasil/asgard/pkg/version.Version="+want,
		"-o", bin, "./testdata/printver")
	out, err := build.CombinedOutput()
	require.NoError(t, err, "build failed: %s", out)

	got, err := exec.Command(bin).Output()
	require.NoError(t, err)
	assert.Equal(t, want, string(got))
}

func TestVCSBuildStamp(t *testing.T) {
	t.Parallel()

	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not on PATH")
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	if err := exec.Command(gitBin, "rev-parse", "--show-toplevel").Run(); err != nil {
		t.Skip("not inside a git repository")
	}

	commitTimeRaw, err := exec.Command(gitBin, "show", "-s", "--format=%cI", "HEAD").Output()
	require.NoError(t, err)
	commitTime, err := time.Parse(time.RFC3339, strings.TrimSpace(string(commitTimeRaw)))
	require.NoError(t, err)

	shortRevRaw, err := exec.Command(gitBin, "rev-parse", "--short=8", "HEAD").Output()
	require.NoError(t, err)
	want := commitTime.UTC().Format("2006-01-02-15-04-05") + ":" + strings.TrimSpace(string(shortRevRaw))

	bin := filepath.Join(t.TempDir(), "printver")
	build := exec.Command(goBin, "build", "-buildvcs=true", "-o", bin, "./testdata/printver")
	out, err := build.CombinedOutput()
	require.NoError(t, err, "build failed: %s", out)

	got, err := exec.Command(bin).Output()
	require.NoError(t, err)
	assert.Equal(t, want, string(got))
}
