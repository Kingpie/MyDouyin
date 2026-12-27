//go:build windows

package app

import (
	"errors"
	"os"

	"golang.org/x/sys/windows/registry"
)

const (
	autoStartRegPath = `Software\Microsoft\Windows\CurrentVersion\Run`
	autoStartRegName = "MyDouyin"
)

func setOSAutoStart(enabled, minimized bool) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, autoStartRegPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !enabled {
		err := k.DeleteValue(autoStartRegName)
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := `"` + exe + `" --autostart`
	if minimized {
		cmd += " --minimized"
	}
	return k.SetStringValue(autoStartRegName, cmd)
}
