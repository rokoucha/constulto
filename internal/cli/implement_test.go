package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestImplementReturnsUnappliedPatch(t *testing.T) {
	for _, adapter := range []string{"opencode", "codex"} {
		t.Run(adapter, func(t *testing.T) {
			for _, status := range []string{"completed", "failed", "timeout", "incomplete", "nested"} {
				t.Run(status, func(t *testing.T) {
					testImplementation(t, adapter, status)
				})
			}
		})
	}
}

func testImplementation(t *testing.T, adapter, status string) {
	t.Helper()
	root, files := t.TempDir(), t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(files, "state"))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(dir, name, content string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	git("init", "--quiet")
	git("remote", "add", "origin", "https://example.invalid/source")
	write(root, ".gitignore", "*.ignored\n", 0600)
	write(root, "constulto.json", `{"version":1,"exclude":["excluded.txt"]}`, 0600)
	write(root, "tracked.txt", "original\n", 0600)
	write(root, "excluded.txt", "excluded\n", 0600)
	git("add", "--all")
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "initial")
	write(root, "tracked.txt", "parent's pending edit\n", 0600)
	write(root, "included.txt", "explicitly included\n", 0600)
	write(root, "unselected.txt", "unselected\n", 0600)
	write(root, "secret.ignored", "ignored\n", 0600)
	brief := write(files, "brief.md", "Make the fixture changes.", 0600)

	script := `#!/bin/sh
set -eu
if [ "$1" = "--version" ]; then
  echo 2.4.4
  exit
fi
if [ "$2" = "--help" ]; then
  echo --format --agent --model --standalone
  exit
fi
case "$1" in
  run)
    test "$4" = "--agent" && test "$5" = "constulto-implementer"
    test "$7" = "--model" && test "$8" = "provider/model"
    printf '%s' "$OPENCODE_PERMISSION" | grep -q '"edit":"allow"'
    ;;
  --no-daemon)
    printf '%s\n' "$@" | grep -q '^workspace-write$'
    ;;
  *) exit 10 ;;
esac
test "$CONSTULTO_DEPTH" = 1
grep -q 'Make the fixture changes' < /dev/stdin
test -z "$(git remote)"
test "$(git rev-list --count HEAD)" = 1
test "$(cat tracked.txt)" = "parent's pending edit"
test -f included.txt
test ! -e unselected.txt
test ! -e excluded.txt
test ! -e secret.ignored
printf 'delegate edit\n' >> tracked.txt
printf '\000\001\002' > new.bin
printf 'ignored output\n' > output.ignored
printf 'excluded output\n' > excluded.txt
git add --force output.ignored excluded.txt
`
	if status == "nested" {
		script += `git init -q nested
printf 'nested content\n' > nested/file.txt
git -C nested add --all
git -C nested -c user.name=Test -c user.email=test@example.invalid -c commit.gpgsign=false commit -qm nested
`
	}
	switch {
	case status == "timeout":
		script += "sleep 30\n"
	case status == "failed":
		script += "printf '%s\n' '{\"type\":\"error\",\"message\":\"upstream failure\",\"error\":{\"message\":\"upstream failure\"}}'\n"
	case adapter == "opencode":
		script += "printf '%s\n' '{\"type\":\"text\",\"part\":{\"text\":\"Done\"}}' '{\"type\":\"step_finish\",\"part\":{\"reason\":\"stop\"}}'\n"
		if status == "incomplete" {
			script += "printf '%s\n' '{\"type\":\"step_start\"}' '{\"type\":\"text\",\"part\":{\"text\":\"unfinished\"}}'\n"
		}
	default:
		script += "printf '%s\n' '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"Done\"}}' '{\"type\":\"turn.completed\"}'\n"
		if status == "incomplete" {
			script += "printf '%s\n' '{\"type\":\"turn.started\"}' '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"unfinished\"}}'\n"
		}
	}
	command := write(files, "delegate", script, 0700)
	configPath := filepath.Join(files, "config.json")
	doc, err := json.Marshal(map[string]any{
		"version": 1, "agents": map[string]any{"selected": map[string]string{
			"adapter": adapter, "command": command, "model": "provider/model",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	write(files, "config.json", string(doc), 0600)
	var out, stderr bytes.Buffer
	app := App{Stdout: &out, Stderr: &stderr, Getwd: func() (string, error) { return root, nil }}
	args := []string{"implement", "--agent", "selected", "--config", configPath, "--brief", brief, "--include", "included.txt", "--json"}
	if code := app.Run(context.Background(), append(append([]string(nil), args...), "--dry-run")); code != 0 ||
		!strings.Contains(out.String(), "provider/model") || strings.Contains(out.String(), "excluded.txt") {
		t.Fatalf("dry run: code=%d stdout=%s stderr=%s", code, &out, &stderr)
	}
	if _, err := os.Stat(os.Getenv("XDG_STATE_HOME")); !os.IsNotExist(err) {
		t.Fatalf("dry run created records: %v", err)
	}
	if status == "timeout" {
		args = append(args, "--timeout", "1")
	}
	out.Reset()
	stderr.Reset()
	code := app.Run(context.Background(), args)
	var result implementationResult
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("code=%d stdout=%s stderr=%s: %v", code, &out, &stderr, err)
	}
	wantCode, wantPatch := 0, "changes.patch"
	if status != "completed" {
		wantCode, wantPatch = 1, "partial.patch"
	}
	wantStatus := status
	if status == "incomplete" || status == "nested" {
		wantStatus = "failed"
	}
	if code != wantCode || result.Status != wantStatus || filepath.Base(result.Patch) != wantPatch {
		t.Fatalf("code=%d result=%+v stderr=%s", code, result, &stderr)
	}
	if status == "failed" && !strings.Contains(result.Error, "upstream failure") {
		t.Fatalf("expected upstream failure, got %+v", result)
	}
	if status == "nested" && !strings.Contains(result.Error, "patch omitted embedded Git repositories") {
		t.Fatalf("expected embedded repository error, got %+v", result)
	}
	if status == "completed" && result.Answer != "Done" {
		t.Fatalf("expected delegate summary, got %+v", result)
	}
	patch, err := os.ReadFile(result.Patch)
	if err != nil {
		t.Fatal(err)
	}
	for _, unexpected := range []string{"excluded.txt", "output.ignored", "included.txt", "unselected.txt", "nested"} {
		if bytes.Contains(patch, []byte(unexpected)) {
			t.Fatalf("unexpected path in patch: %s", unexpected)
		}
	}
	if original, err := os.ReadFile(filepath.Join(root, "tracked.txt")); err != nil || string(original) != "parent's pending edit\n" {
		t.Fatalf("original worktree changed: %s (%v)", original, err)
	}
	git("apply", "--check", result.Patch)
	git("apply", result.Patch)
	if binary, err := os.ReadFile(filepath.Join(root, "new.bin")); err != nil || !bytes.Equal(binary, []byte{0, 1, 2}) {
		t.Fatalf("unexpected binary file after applying patch: %v (%v)", binary, err)
	}
}
