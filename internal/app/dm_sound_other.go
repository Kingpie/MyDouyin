//go:build !windows

package app

const dmSoundPlaysSeparately = false

func playDMNotifySound() {}
