//go:build !windows

package app

func setOSAutoStart(enabled, minimized bool) error {
	return nil
}
