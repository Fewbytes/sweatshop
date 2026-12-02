package mirror

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Fewbytes/sweatshop/line/constitution"
	"github.com/Fewbytes/sweatshop/line/gitx"
	"github.com/Fewbytes/sweatshop/line/gitx/gittest"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gittest.Git(context.Background(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// lineWithMirror returns the line's remote, a bare mirror and a constitution
// declaring that mirror.
func lineWithMirror(t *testing.T) (line gitx.Repo, mirrorDir string, c constitution.Constitution) {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "master", "line")
	line = gitx.Repo{Dir: filepath.Join(dir, "line")}
	git(t, line.Dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "one")
	mirrorDir = filepath.Join(dir, "github.git")
	git(t, dir, "init", "-q", "--bare", mirrorDir)
	c = constitution.Constitution{Remotes: []constitution.Remote{
		{Name: "line", Kind: constitution.RemoteAuthoritative},
		{Name: "github", Kind: constitution.RemoteStorage, URL: mirrorDir},
	}}
	return line, mirrorDir, c
}

func TestPublishFastForwardsMasterTagsAndRefusesDivergence(t *testing.T) {
	line, mirrorDir, c := lineWithMirror(t)
	git(t, line.Dir, "tag", "v1")
	if err := Publish(context.Background(), line, c, nil); err != nil {
		t.Fatal(err)
	}
	want := git(t, line.Dir, "rev-parse", "master")
	if got := git(t, mirrorDir, "rev-parse", "master"); got != want {
		t.Fatalf("mirror master = %s, want %s", got, want)
	}
	if got := git(t, mirrorDir, "rev-parse", "v1"); got != want {
		t.Fatalf("mirror tag v1 = %s, want %s", got, want)
	}

	git(t, line.Dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "two")
	if err := Publish(context.Background(), line, c, nil); err != nil {
		t.Fatalf("fast-forward publish: %v", err)
	}
	if got, want := git(t, mirrorDir, "rev-parse", "master"), git(t, line.Dir, "rev-parse", "master"); got != want {
		t.Fatalf("mirror master after fast-forward = %s, want %s", got, want)
	}

	// Someone rewrote the line's history: the mirror must keep its commit.
	kept := git(t, mirrorDir, "rev-parse", "master")
	git(t, line.Dir, "reset", "-q", "--hard", "HEAD~1")
	git(t, line.Dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "other two")
	err := Publish(context.Background(), line, c, nil)
	if err == nil || !strings.Contains(err.Error(), `mirror "github"`) {
		t.Fatalf("diverged publish error = %v, want one naming mirror github", err)
	}
	if got := git(t, mirrorDir, "rev-parse", "master"); got != kept {
		t.Fatalf("mirror master moved to %s on a non-fast-forward, want %s", got, kept)
	}
}

func TestSSHAuthFailsWithoutDeployKey(t *testing.T) {
	if _, err := SSHAuth(t.TempDir()); err == nil || !strings.Contains(err.Error(), "deploy key") {
		t.Fatalf("SSHAuth on empty dir = %v, want a deploy key error", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, DeployKeyFile), []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SSHAuth(dir); err == nil {
		t.Fatal("SSHAuth accepted a malformed deploy key")
	}
}

func TestPublishPullsAMirrorThatIsAheadThenPushes(t *testing.T) {
	line, mirrorDir, c := lineWithMirror(t)
	if err := Publish(context.Background(), line, c, nil); err != nil {
		t.Fatal(err)
	}
	// Someone lands a commit on the mirror behind the line's back.
	other := filepath.Join(t.TempDir(), "other")
	git(t, filepath.Dir(other), "clone", "-q", mirrorDir, other)
	git(t, other, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "from github")
	git(t, other, "push", "-q", "origin", "master")
	ahead := git(t, other, "rev-parse", "HEAD")

	if err := Publish(context.Background(), line, c, nil); err != nil {
		t.Fatalf("publish with the mirror ahead: %v", err)
	}
	if got := git(t, line.Dir, "rev-parse", "master"); got != ahead {
		t.Fatalf("line master = %s, want the mirror's %s", got, ahead)
	}
	if got := git(t, mirrorDir, "rev-parse", "master"); got != ahead {
		t.Fatalf("mirror master = %s, want it untouched at %s", got, ahead)
	}
	if refs := git(t, line.Dir, "for-each-ref", "refs/mirror-fetch"); refs != "" {
		t.Fatalf("temporary fetch ref left behind: %s", refs)
	}
}

func TestPublishLeavesDivergedMasterAloneAndSaysSo(t *testing.T) {
	line, mirrorDir, c := lineWithMirror(t)
	if err := Publish(context.Background(), line, c, nil); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	git(t, filepath.Dir(other), "clone", "-q", mirrorDir, other)
	git(t, other, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "from github")
	git(t, other, "push", "-q", "origin", "master")
	theirs := git(t, other, "rev-parse", "HEAD")
	git(t, line.Dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "line only")
	mine := git(t, line.Dir, "rev-parse", "master")

	err := Publish(context.Background(), line, c, nil)
	if !errors.Is(err, gitx.ErrDiverged) {
		t.Fatalf("diverged publish error = %v, want ErrDiverged", err)
	}
	if got := git(t, line.Dir, "rev-parse", "master"); got != mine {
		t.Fatalf("line master moved to %s, want %s", got, mine)
	}
	if got := git(t, mirrorDir, "rev-parse", "master"); got != theirs {
		t.Fatalf("mirror master moved to %s, want %s", got, theirs)
	}
}

func TestDivergedMirrorIsReportedAsAlertableMetric(t *testing.T) {
	line, mirrorDir, c := lineWithMirror(t)
	if err := Publish(context.Background(), line, c, nil); err != nil {
		t.Fatal(err)
	}
	metrics := filepath.Join(t.TempDir(), "mirror.prom")
	if err := WriteDivergenceMetrics(metrics, c, nil); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, metrics); !strings.Contains(got, `sweatshop_mirror_diverged{mirror="github"} 0`) {
		t.Fatalf("healthy metrics = %q, want gauge 0", got)
	}

	other := filepath.Join(t.TempDir(), "other")
	git(t, filepath.Dir(other), "clone", "-q", mirrorDir, other)
	git(t, other, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "from github")
	git(t, other, "push", "-q", "origin", "master")
	git(t, line.Dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "line only")

	err := Publish(context.Background(), line, c, nil)
	if err := WriteDivergenceMetrics(metrics, c, err); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, metrics); !strings.Contains(got, `sweatshop_mirror_diverged{mirror="github"} 1`) {
		t.Fatalf("diverged metrics = %q, want gauge 1", got)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
