package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tituscarl/kwatch/internal/update"
)

func TestUpdaterAlreadyUpToDate(t *testing.T) {
	var stdout, stderr bytes.Buffer
	ranGo := false
	u := &updater{
		currentVersion: "v0.1.31",
		fetchLatest: func(_ context.Context, _ string) (string, error) {
			return "v0.1.31", nil
		},
		lookPath: func(string) (string, error) { return "/usr/local/bin/go", nil },
		runGo: func(_ context.Context, _ string, _, _ io.Writer, _ ...string) error {
			ranGo = true
			return nil
		},
		stdout: &stdout,
		stderr: &stderr,
	}

	if err := u.run(context.Background()); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if ranGo {
		t.Fatal("go install should not run when already up to date")
	}
	if !strings.Contains(stdout.String(), "already up to date (v0.1.31)") {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
}

func TestUpdaterInstallsNewerVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var gotArgs []string
	gobin := filepath.Join(t.TempDir(), "bin")
	execPath := filepath.Join(gobin, "kwatch")

	u := &updater{
		currentVersion: "v0.1.30",
		fetchLatest: func(_ context.Context, _ string) (string, error) {
			return "v0.1.31", nil
		},
		lookPath: func(string) (string, error) { return "/usr/local/bin/go", nil },
		runGo: func(_ context.Context, _ string, _, _ io.Writer, args ...string) error {
			gotArgs = args
			return nil
		},
		goEnv: func(_ context.Context, _, key string) (string, error) {
			if key == "GOBIN" {
				return gobin, nil
			}
			return "", nil
		},
		currentExec: func() (string, error) { return execPath, nil },
		stdout:      &stdout,
		stderr:      &stderr,
	}

	if err := u.run(context.Background()); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	wantPkg := update.ModulePath + "@v0.1.31"
	if len(gotArgs) != 2 || gotArgs[0] != "install" || gotArgs[1] != wantPkg {
		t.Fatalf("go args = %v, want [install %s]", gotArgs, wantPkg)
	}
	if !strings.Contains(stdout.String(), "Updated kwatch to v0.1.31") {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected no stderr warning when paths match, got: %q", stderr.String())
	}
}

func TestUpdaterWarnsOnDifferentBinaryPath(t *testing.T) {
	var stdout, stderr bytes.Buffer
	gopath := t.TempDir()
	u := &updater{
		currentVersion: "v0.1.30",
		fetchLatest:    func(_ context.Context, _ string) (string, error) { return "v0.1.31", nil },
		lookPath:       func(string) (string, error) { return "/usr/local/bin/go", nil },
		runGo:          func(_ context.Context, _ string, _, _ io.Writer, _ ...string) error { return nil },
		goEnv: func(_ context.Context, _, key string) (string, error) {
			if key == "GOPATH" {
				return gopath, nil
			}
			return "", nil
		},
		currentExec: func() (string, error) { return "/usr/local/bin/kwatch", nil },
		stdout:      &stdout,
		stderr:      &stderr,
	}

	if err := u.run(context.Background()); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if !strings.Contains(stderr.String(), filepath.Join(gopath, "bin", "kwatch")) {
		t.Fatalf("expected PATH warning on stderr, got: %q", stderr.String())
	}
}

func TestUpdaterForceReinstallAndFallback(t *testing.T) {
	t.Run("force reinstalls same version", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		var gotArgs []string
		u := &updater{
			currentVersion: "v0.1.31",
			force:          true,
			fetchLatest:    func(_ context.Context, _ string) (string, error) { return "v0.1.31", nil },
			lookPath:       func(string) (string, error) { return "/usr/local/bin/go", nil },
			runGo: func(_ context.Context, _ string, _, _ io.Writer, args ...string) error {
				gotArgs = args
				return nil
			},
			stdout: &stdout,
			stderr: &stderr,
		}
		if err := u.run(context.Background()); err != nil {
			t.Fatalf("run() error = %v", err)
		}
		if len(gotArgs) != 2 || gotArgs[1] != update.ModulePath+"@v0.1.31" {
			t.Fatalf("go args = %v, want install @v0.1.31", gotArgs)
		}
	})

	t.Run("force falls back to @latest when check fails", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		var gotArgs []string
		u := &updater{
			currentVersion: "v0.1.31",
			force:          true,
			fetchLatest:    func(_ context.Context, _ string) (string, error) { return "", errors.New("offline") },
			lookPath:       func(string) (string, error) { return "/usr/local/bin/go", nil },
			runGo: func(_ context.Context, _ string, _, _ io.Writer, args ...string) error {
				gotArgs = args
				return nil
			},
			stdout: &stdout,
			stderr: &stderr,
		}
		if err := u.run(context.Background()); err != nil {
			t.Fatalf("run() error = %v", err)
		}
		if len(gotArgs) != 2 || gotArgs[1] != update.ModulePath+"@latest" {
			t.Fatalf("go args = %v, want install @latest", gotArgs)
		}
	})
}

func TestUpdaterDevBuildUpdatesToLatest(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var gotArgs []string
	u := &updater{
		currentVersion: "dev",
		fetchLatest:    func(_ context.Context, _ string) (string, error) { return "v0.1.31", nil },
		lookPath:       func(string) (string, error) { return "/usr/local/bin/go", nil },
		runGo: func(_ context.Context, _ string, _, _ io.Writer, args ...string) error {
			gotArgs = args
			return nil
		},
		stdout: &stdout,
		stderr: &stderr,
	}

	if err := u.run(context.Background()); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if len(gotArgs) != 2 || gotArgs[1] != update.ModulePath+"@v0.1.31" {
		t.Fatalf("go args = %v, want install @v0.1.31", gotArgs)
	}
}

func TestUpdaterMissingGoBinary(t *testing.T) {
	var stdout, stderr bytes.Buffer
	u := &updater{
		currentVersion: "v0.1.30",
		fetchLatest:    func(_ context.Context, _ string) (string, error) { return "v0.1.31", nil },
		lookPath:       func(string) (string, error) { return "", errors.New("not found") },
		stdout:         &stdout,
		stderr:         &stderr,
	}

	err := u.run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "go toolchain not found") {
		t.Fatalf("expected missing go error, got: %v", err)
	}
}

func TestRootRejectsUnknownArgs(t *testing.T) {
	if err := rootCmd.Args(rootCmd, []string{"updat"}); err == nil {
		t.Fatal("expected rootCmd to reject unknown positional args like 'updat'")
	}
	if err := rootCmd.Args(rootCmd, nil); err != nil {
		t.Fatalf("expected rootCmd to accept 0 args, got: %v", err)
	}
}
