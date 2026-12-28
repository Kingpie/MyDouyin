package app

import (
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/i18n"
)

func TestAutoStartSettings(t *testing.T) {
	var calls [][2]bool
	prev := applyAutoStartFn
	applyAutoStartFn = func(enabled, minimized bool) error {
		calls = append(calls, [2]bool{enabled, minimized})
		return nil
	}
	t.Cleanup(func() { applyAutoStartFn = prev })

	file := filepath.Join(t.TempDir(), "settings.json")
	a := withRoots(&app{pages: []*page{stub("推荐", 1)}})
	a.loadSettings(file)
	tt := newTester(a)
	tt.SetRegion(i18n.Region{Locale: "en-GB", HourCycle: 24})
	a.openSettings(settingsLook)
	tt.Frame()

	tvClickScrolled(t, a, tt, "开机自动启动开关")
	tt.Frame()
	if !a.autoStart || a.autoStartMinimized {
		t.Fatalf("after enabling autostart: autoStart=%v minimized=%v", a.autoStart, a.autoStartMinimized)
	}
	tvClickScrolled(t, a, tt, "开机启动最小化到托盘开关")
	tt.Frame()
	if !a.autoStartMinimized {
		t.Fatal("toggle did not enable autoStartMinimized")
	}
	if len(calls) < 2 || calls[0] != [2]bool{true, false} || calls[1] != [2]bool{true, true} {
		t.Fatalf("applyAutoStart calls = %v", calls)
	}
	a.saveSettings()
	if err := a.flushSettings(); err != nil {
		t.Fatal(err)
	}
	var b app
	b.loadSettings(file)
	if !b.autoStart || !b.autoStartMinimized {
		t.Fatalf("reloaded: autoStart=%v minimized=%v", b.autoStart, b.autoStartMinimized)
	}
}

func TestAutoStartCLIFlagsIgnored(t *testing.T) {
	cmd, err := ParseCLI([]string{"--autostart", "--minimized"})
	if err != nil {
		t.Fatalf("ParseCLI(--autostart --minimized) error: %v", err)
	}
	if cmd.Kind != cliKindNone {
		t.Fatalf("ParseCLI(--autostart --minimized) kind=%v, want cliKindNone", cmd.Kind)
	}
}
