//go:build darwin || windows || (linux && !android)

package media

import (
	"maps"
	"slices"
	"time"
)

func (opts StreamOptions) forPreload() StreamOptions {
	opts.Headers = maps.Clone(opts.Headers)
	opts.DecryptKey = slices.Clone(opts.DecryptKey)
	opts.FallbackSources = slices.Clone(opts.FallbackSources)
	// Keep background preloads bounded to a head range for split MP4s and
	// proxied overseas streams (e.g. TikTok) so they do not hold open a
	// full-body stream competing with the current video.
	opts.preloadHead = (opts.SplitMP4Audio && splitAudioSupported) || opts.Client != nil
	return opts
}

func (opts StreamOptions) preloadHeadLimit() int {
	if opts.preloadHead && opts.Client != nil {
		return proxiedPreloadHeadSize
	}
	return vodHeadCacheSize
}

// Ready reports whether a proxy preload has finished and can be kept without
// competing with the current video for more bytes.
func (w *WarmVideo) Ready() bool {
	if w == nil {
		return false
	}
	select {
	case <-w.done:
		return w.err == nil
	default:
		return false
	}
}

// CanPreload reserves a head's worth of media ahead of the current playback
// position before spending that much bandwidth on the next video. The offset
// is an estimate for variable bitrate files. Count cached data, not retries.
func (l *Live) CanPreload(at, duration time.Duration) bool {
	r := l.loopbackRoute()
	if r == nil || !r.slowMP4 || duration <= 0 {
		return true
	}
	pos := int64(float64(r.headTotal) * float64(max(0, at)) / float64(duration))
	return r.vodCache.covers(pos, min(pos+vodHeadCacheSize, r.headTotal))
}
