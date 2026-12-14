//go:build windows

package app

import (
	"encoding/binary"
	"math"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	dmSoundPlaysSeparately = true

	sndAsync     = 0x00000001
	sndNoDefault = 0x00000002
	sndMemory    = 0x00000004
)

var (
	winmmDLL      = windows.NewLazySystemDLL("winmm.dll")
	procPlaySound = winmmDLL.NewProc("PlaySoundW")
	dmChimeWAV    = buildDMChimeWAV()
)

// buildDMChimeWAV synthesizes a soft, warm two-note chime (E5 -> B5) in memory
// as a 44.1 kHz 16-bit mono PCM WAV so DM alerts never fall back to Windows'
// harsh SystemDefault beep.
func buildDMChimeWAV() []byte {
	const (
		sampleRate = 44100
		totalMs    = 380
		samples    = sampleRate * totalMs / 1000
	)
	dataSize := samples * 2
	buf := make([]byte, 44+dataSize)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataSize))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(buf[22:24], 1) // mono
	binary.LittleEndian.PutUint32(buf[24:28], sampleRate)
	binary.LittleEndian.PutUint32(buf[28:32], sampleRate*2)
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataSize))

	tone := func(t, freq, decay float64) float64 {
		if t < 0 {
			return 0
		}
		env := math.Exp(-t * decay)
		if t < 0.006 {
			env *= 0.5 * (1 - math.Cos(math.Pi*t/0.006))
		}
		w := 2 * math.Pi * freq * t
		return env * (math.Sin(w) + 0.22*math.Sin(2*w) + 0.06*math.Sin(3*w))
	}

	for i := range samples {
		t := float64(i) / sampleRate
		s := 0.24*tone(t, 659.25, 13.0) + 0.28*tone(t-0.09, 987.77, 9.5)
		if t > 0.34 {
			s *= (0.38 - t) / 0.04
		}
		v := max(-1.0, min(1.0, s))
		binary.LittleEndian.PutUint16(buf[44+i*2:46+i*2], uint16(int16(v*32767)))
	}
	return buf
}

// playDMNotifySound plays the synthesized DM chime asynchronously.
func playDMNotifySound() {
	if len(dmChimeWAV) == 0 {
		return
	}
	go procPlaySound.Call(uintptr(unsafe.Pointer(&dmChimeWAV[0])), 0, sndMemory|sndAsync|sndNoDefault)
}
