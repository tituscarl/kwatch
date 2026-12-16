package tui

import (
	"context"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/tituscarl/kwatch/internal/k8s"
	"github.com/tituscarl/kwatch/internal/update"
)

func TestHeaderUpdateNotice(t *testing.T) {
	info := k8s.ClusterInfo{ClusterName: "prod", ContextName: "ctx-prod"}

	t.Run("hidden when up to date", func(t *testing.T) {
		h := NewHeaderModel(info, "default", false, "v0.1.31")
		h.width = 120
		plain := ansi.Strip(h.View())
		if strings.Contains(plain, "available") {
			t.Fatalf("expected no update notice when latestVersion is empty, got:\n%s", plain)
		}
		if lipgloss.Height(h.View()) != 6 {
			t.Fatalf("header height = %d, want 6", lipgloss.Height(h.View()))
		}
	})

	t.Run("full notice on 80-col terminal keeps height fixed", func(t *testing.T) {
		h := NewHeaderModel(info, "default", false, "v0.1.30")
		h.width = 80
		h.latestVersion = "v0.1.31"
		view := h.View()
		plain := ansi.Strip(view)
		if !strings.Contains(plain, "↑ v0.1.31 available") {
			t.Fatalf("expected version notice in header, got:\n%s", plain)
		}
		if !strings.Contains(plain, update.UpdateCmd) {
			t.Fatalf("expected update command in header, got:\n%s", plain)
		}
		if lipgloss.Height(view) != 6 {
			t.Fatalf("header height = %d, want 6", lipgloss.Height(view))
		}
	})

	t.Run("compact notice on narrow terminal without wrapping", func(t *testing.T) {
		h := NewHeaderModel(info, "default", false, "v0.1.30")
		h.width = 60
		h.latestVersion = "v0.1.31"
		view := h.View()
		plain := ansi.Strip(view)
		if !strings.Contains(plain, "↑ v0.1.31 available") {
			t.Fatalf("expected compact notice on 60-col terminal, got:\n%s", plain)
		}
		if strings.Contains(plain, update.UpdateCmd) {
			t.Fatalf("update command should be omitted on 60-col terminal to avoid wrapping, got:\n%s", plain)
		}
		if lipgloss.Height(view) != 6 {
			t.Fatalf("header height = %d, want 6", lipgloss.Height(view))
		}
	})

	t.Run("tiny terminal omits notice without wrapping", func(t *testing.T) {
		h := NewHeaderModel(info, "default", false, "v0.1.30")
		h.width = 36
		h.latestVersion = "v0.1.31"
		view := h.View()
		plain := ansi.Strip(view)
		if strings.Contains(plain, "v0.1.31") {
			t.Fatalf("expected notice omitted on tiny terminal, got:\n%s", plain)
		}
		if lipgloss.Height(view) != 6 {
			t.Fatalf("header height = %d, want 6", lipgloss.Height(view))
		}
	})
}

func TestAppCheckForUpdate(t *testing.T) {
	a := &App{
		version: "v0.1.30",
		header:  NewHeaderModel(k8s.ClusterInfo{}, "default", false, "v0.1.30"),
		checkUpdate: func(_ context.Context, current string) (string, error) {
			if current != "v0.1.30" {
				t.Errorf("checkUpdate got current=%q, want v0.1.30", current)
			}
			return "v0.1.31", nil
		},
	}

	cmd := a.checkForUpdate()
	if cmd == nil {
		t.Fatal("expected non-nil update check cmd for semver version")
	}
	msg := cmd()
	upd, ok := msg.(UpdateAvailableMsg)
	if !ok || upd.Latest != "v0.1.31" {
		t.Fatalf("cmd() = %#v, want UpdateAvailableMsg{Latest: v0.1.31}", msg)
	}

	a.update(upd)
	if a.LatestVersion() != "v0.1.31" {
		t.Fatalf("LatestVersion() = %q, want v0.1.31", a.LatestVersion())
	}
}

func TestAppCheckForUpdateSkipsDev(t *testing.T) {
	called := false
	a := &App{
		version: "dev",
		checkUpdate: func(_ context.Context, _ string) (string, error) {
			called = true
			return "v0.1.31", nil
		},
	}
	if cmd := a.checkForUpdate(); cmd != nil {
		t.Fatal("expected nil cmd for dev build")
	}
	if called {
		t.Fatal("checkUpdate should not be invoked for dev build")
	}
}
