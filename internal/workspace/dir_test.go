package workspace

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMaterializeGitWorktreeDisablesHooksAndSanitizesEnv(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	t.Setenv("AGT_MODEL_API_KEY", "secret-model-key")
	t.Setenv("AGT_TOKEN", "secret-daemon-token")
	t.Setenv("AGT_DATABASE_URL", "postgres://agt:secret@127.0.0.1:54329/agt")
	t.Setenv("AGT_WORKSPACE_BACKEND", BackendGitWorktree)

	src := t.TempDir()
	cmd := safeGitCommand(context.Background(), src, "status")
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "AGT_") ||
			strings.Contains(kv, "secret-model-key") ||
			strings.Contains(kv, "secret-daemon-token") ||
			strings.Contains(kv, "postgres://agt:secret") {
			t.Fatalf("safeGitCommand leaked secret env entry %q", kv)
		}
	}
	wantEnv := map[string]bool{
		"HOME=/nonexistent":         false,
		"GIT_CONFIG_NOSYSTEM=1":     false,
		"GIT_CONFIG_GLOBAL=/dev/null": false,
		"GIT_TERMINAL_PROMPT=0":     false,
		"LC_ALL=C":                  false,
	}
	for _, kv := range cmd.Env {
		if _, ok := wantEnv[kv]; ok {
			wantEnv[kv] = true
		}
	}
	for kv, seen := range wantEnv {
		if !seen {
			t.Fatalf("safeGitCommand env missing %q", kv)
		}
	}

	runGit := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", src}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(src, "app.py"), []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.py")
	runGit("commit", "-m", "init")

	markerDir := t.TempDir()
	hookMarker := filepath.Join(markerDir, "post-checkout-ran.txt")
	hookDir := filepath.Join(src, ".git", "hooks")
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hookScript := fmt.Sprintf("#!/bin/sh\nenv > %q\necho ran >> %q\n", filepath.ToSlash(hookMarker), filepath.ToSlash(hookMarker))
	hookPath := filepath.Join(hookDir, "post-checkout")
	if err := os.WriteFile(hookPath, []byte(hookScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hookPath, 0o755); err != nil {
		t.Fatal(err)
	}

	fsmonMarker := filepath.Join(markerDir, "fsmonitor-ran.txt")
	fsmonScript := filepath.Join(markerDir, "fsmon.sh")
	if err := os.WriteFile(fsmonScript, []byte(fmt.Sprintf("#!/bin/sh\necho ran > %q\n", filepath.ToSlash(fsmonMarker))), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fsmonScript, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit("config", "core.fsmonitor", filepath.ToSlash(fsmonScript))

	work, base, err := Materialize(src, t.TempDir(), "run_wt_safe")
	if err != nil {
		t.Fatalf("Materialize failed: %v", err)
	}
	for _, root := range []string{work, base} {
		body, err := os.ReadFile(filepath.Join(root, "app.py"))
		if err != nil || string(body) != "print('ok')\n" {
			t.Fatalf("%s app.py = %q %v", root, body, err)
		}
	}
	if _, err := os.Stat(hookMarker); !os.IsNotExist(err) {
		body, _ := os.ReadFile(hookMarker)
		t.Fatalf("post-checkout hook executed during Materialize; marker contents:\n%s", body)
	}
	if _, err := os.Stat(fsmonMarker); !os.IsNotExist(err) {
		t.Fatalf("core.fsmonitor executed during Materialize")
	}
}
