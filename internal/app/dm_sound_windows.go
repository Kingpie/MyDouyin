//go:build windows

package app

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	dmSoundPlaysSeparately = true

	sndAsync = 0x00000001
	sndAlias = 0x00010000
)

var (
	winmmDLL      = windows.NewLazySystemDLL("winmm.dll")
	procPlaySound = winmmDLL.NewProc("PlaySoundW")
)

// playDMNotifySound plays the Windows notification chime asynchronously so
// incoming DMs produce an audible alert even when toast banners are suppressed.
func playDMNotifySound() {
	name, err := windows.UTF16PtrFromString("Notification.Default")
	if err != nil {
		return
	}
	go procPlaySound.Call(uintptr(unsafe.Pointer(name)), 0, sndAlias|sndAsync)
}
