package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/tituscarl/kwatch/internal/update"
)

var forceUpdate bool

var updateCmd = &cobra.Command{
	Use:          "update",
	Short:        "Update kwatch to the latest version",
	Long:         "Check for a newer release of kwatch and install it via `go install`.",
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE:         runUpdate,
}

func init() {
	updateCmd.Flags().BoolVarP(&forceUpdate, "force", "f", false, "Reinstall even if already on the latest version")
	rootCmd.AddCommand(updateCmd)
}

type updater struct {
	currentVersion string
	force          bool
	fetchLatest    func(context.Context, string) (string, error)
	lookPath       func(string) (string, error)
	runGo          func(ctx context.Context, goBin string, stdout, stderr io.Writer, args ...string) error
	goEnv          func(ctx context.Context, goBin, key string) (string, error)
	currentExec    func() (string, error)
	stdout         io.Writer
	stderr         io.Writer
}

func runUpdate(cmd *cobra.Command, args []string) error {
	u := &updater{
		currentVersion: Version,
		force:          forceUpdate,
		fetchLatest:    update.FetchLatest,
		lookPath:       exec.LookPath,
		runGo:          execGo,
		goEnv:          execGoEnv,
		currentExec:    os.Executable,
		stdout:         cmd.OutOrStdout(),
		stderr:         cmd.ErrOrStderr(),
	}
	return u.run(cmd.Context())
}

func (u *updater) run(ctx context.Context) error {
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	latest, err := u.fetchLatest(checkCtx, u.currentVersion)
	cancel()

	target := latest
	if err != nil {
		if !u.force {
			return fmt.Errorf("failed to check latest version: %w", err)
		}
		fmt.Fprintf(u.stderr, "Warning: could not check latest version (%v); installing @latest\n", err)
		target = "latest"
		latest = ""
	}

	if latest != "" && !u.force && update.IsValidVersion(u.currentVersion) && !update.IsNewer(u.currentVersion, latest) {
		fmt.Fprintf(u.stdout, "kwatch is already up to date (%s)\n", u.currentVersion)
		return nil
	}

	goBin, err := u.lookPath("go")
	if err != nil {
		return fmt.Errorf("go toolchain not found on PATH; install Go and run %q", update.InstallCmd)
	}

	if latest != "" {
		fmt.Fprintf(u.stdout, "Updating kwatch (%s -> %s)...\n", u.currentVersion, latest)
	} else {
		fmt.Fprintf(u.stdout, "Updating kwatch to latest...\n")
	}

	pkg := update.ModulePath + "@" + target
	if err := u.runGo(ctx, goBin, u.stdout, u.stderr, "install", pkg); err != nil {
		return fmt.Errorf("failed to install %s: %w", pkg, err)
	}

	fmt.Fprintf(u.stdout, "Updated kwatch to %s\n", target)
	u.warnIfDifferentBinary(ctx, goBin)
	return nil
}

func (u *updater) warnIfDifferentBinary(ctx context.Context, goBin string) {
	if u.goEnv == nil || u.currentExec == nil {
		return
	}
	installedPath := u.resolveInstallPath(ctx, goBin)
	if installedPath == "" {
		return
	}
	currentPath, err := u.currentExec()
	if err != nil || currentPath == "" {
		return
	}
	if canonicalPath(installedPath) != canonicalPath(currentPath) {
		fmt.Fprintf(
			u.stderr,
			"Note: installed at %s, while this binary ran from %s.\nEnsure %s is ahead in your PATH.\n",
			installedPath,
			currentPath,
			filepath.Dir(installedPath),
		)
	}
}

func (u *updater) resolveInstallPath(ctx context.Context, goBin string) string {
	binDir := ""
	if gobin, err := u.goEnv(ctx, goBin, "GOBIN"); err == nil && gobin != "" {
		binDir = gobin
	} else if gopath, err := u.goEnv(ctx, goBin, "GOPATH"); err == nil && gopath != "" {
		if paths := filepath.SplitList(gopath); len(paths) > 0 && paths[0] != "" {
			binDir = filepath.Join(paths[0], "bin")
		}
	}
	if binDir == "" {
		return ""
	}
	name := "kwatch"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(binDir, name)
}

func canonicalPath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(p)
}

func execGo(ctx context.Context, goBin string, stdout, stderr io.Writer, args ...string) error {
	c := exec.CommandContext(ctx, goBin, args...)
	c.Stdout = stdout
	c.Stderr = stderr
	return c.Run()
}

func execGoEnv(ctx context.Context, goBin, key string) (string, error) {
	c := exec.CommandContext(ctx, goBin, "env", key)
	var out bytes.Buffer
	c.Stdout = &out
	if err := c.Run(); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}
