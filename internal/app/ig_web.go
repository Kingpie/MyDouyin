package app

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math"
	"net/url"
	"strings"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

const instagramReelsURL = "https://www.instagram.com/reels/"

// igWeb embeds Instagram Reels in a native WebView that shares the app's
// overseas proxy settings (a.overseas.pageOptions).
type igWeb struct {
	a      *app
	v      *mygo.WebView
	err    string
	closed bool
}

func (w *igWeb) ensureOpen() {
	if w.closed || w.v != nil || w.err != "" {
		return
	}
	if w.a == nil || w.a.win == nil {
		w.err = "窗口还没打开"
		return
	}
	pageOpts, err := w.a.overseas.pageOptions()
	if err != nil {
		w.err = err.Error()
		return
	}
	v, err := w.a.win.NewWebView(mygo.WebViewOptions{
		URL:  instagramReelsURL,
		Page: pageOpts,
	})
	if err != nil {
		w.err = err.Error()
		return
	}
	v.Page().SetAudioMuted(false)
	v.Page().SetWindowOpenHandler(func(req mygo.WindowOpenRequest) *mygo.WindowOptions {
		if !allowInstagramPopup(req.URL) {
			return nil
		}
		pw, ph := req.Width, req.Height
		if pw < 360 || pw > 1200 {
			pw = 520
		}
		if ph < 420 || ph > 1000 {
			ph = 680
		}
		return &mygo.WindowOptions{
			Title:  tl("Instagram"),
			Width:  pw,
			Height: ph,
			Page:   pageOpts,
		}
	})
	w.v = v
}

func (w *igWeb) reload() {
	if w.v != nil {
		w.v.Page().Reload()
		return
	}
	w.err = ""
	w.ensureOpen()
}

func (w *igWeb) goHome() {
	if w.v != nil {
		_ = w.v.Page().LoadURL(instagramReelsURL)
		return
	}
	w.err = ""
	w.ensureOpen()
}

func (w *igWeb) goBack() {
	if w.v != nil {
		w.v.Page().GoBack()
	}
}

func (w *igWeb) goForward() {
	if w.v != nil {
		w.v.Page().GoForward()
	}
}

func (w *igWeb) setMuted(muted bool) {
	if w.v != nil {
		w.v.Page().SetAudioMuted(muted)
	}
}

func (w *igWeb) destroy() {
	if w.v != nil {
		w.v.Destroy()
		w.v = nil
	}
}

func allowInstagramPopup(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || strings.EqualFold(trimmed, "about:blank") {
		return true
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, suffix := range []string{
		"instagram.com",
		"facebook.com",
		"fbcdn.net",
		"google.com",
		"googleusercontent.com",
		"apple.com",
	} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

func (a *app) igSuspend() {
	// Mute Reels audio when switching to another platform while keeping the
	// WebView session and current scroll position alive.
	a.igWeb.setMuted(true)
}

func (a *app) igEnter() {
	a.igWeb.err = ""
	a.igWeb.ensureOpen()
	a.igWeb.setMuted(false)
}

func (a *app) igView(c *ui.Context) {
	ui.Column(c.Key("ig-root")).Fill().Background(pal.bg).Children(func() {
		ui.Row(c.Key("ig-topbar")).Height(topBarHeight).Padding(0, 8, 0, brandBarLeft()).Gap(8).
			AlignItems(ui.Center).DragWindow().Children(func() {
			a.topLeft(c, "ig-top-left", func() {
				a.brandSwitcher(c)
			})
			ui.Row(c.Key("ig-toolbar")).Gap(6).AlignItems(ui.Center).Grow(1).Children(func() {
				if ui.Button(c.Key("ig-back"), "←").Clicked() {
					a.igWeb.goBack()
				}
				if ui.Button(c.Key("ig-forward"), "→").Clicked() {
					a.igWeb.goForward()
				}
				if ui.Button(c.Key("ig-reload"), tl("刷新")).Clicked() {
					a.igWeb.reload()
				}
				if ui.Button(c.Key("ig-home"), "Reels").Clicked() {
					a.igWeb.goHome()
				}
				ui.Text(c, "instagram.com/reels/").FontSize(12).TextColor(pal.muted).Grow(1).SingleLine()
				if ui.Button(c.Key("ig-ext"), tl("浏览器打开")).Clicked() {
					if err := mygo.Shell.OpenExternal(instagramReelsURL); err != nil {
						a.toast = "打不开浏览器：" + err.Error()
					}
				}
			})
		})
		if a.igWeb.v != nil {
			ui.WebView(c.Key("ig-web"), a.igWeb.v).Grow(1)
			return
		}
		ui.Column(c.Key("ig-empty")).Grow(1).Justify(ui.Center).AlignItems(ui.Center).Gap(12).Padding(24).Children(func() {
			msg := a.igWeb.err
			if msg == "" {
				msg = errors.New("正在打开 Instagram Reels…").Error()
			}
			ui.Text(c, tl(msg)).FontSize(13.5).TextColor(pal.text)
			if ui.Button(c.Key("ig-retry"), tl("重试")).Clicked() {
				a.igWeb.err = ""
				a.igWeb.ensureOpen()
			}
		})
	})
}

// instagramLogo is a crisp 128x128 rounded-square Instagram gradient badge.
var instagramLogo = func() *ui.Bitmap {
	const sz = 128
	img := image.NewNRGBA(image.Rect(0, 0, sz, sz))
	inRoundRect := func(x, y, cx, cy, half, rad float64) bool {
		dx := math.Abs(x-cx) - (half - rad)
		dy := math.Abs(y-cy) - (half - rad)
		if dx < 0 {
			dx = 0
		}
		if dy < 0 {
			dy = 0
		}
		return dx*dx+dy*dy <= rad*rad
	}
	distRoundRect := func(x, y, cx, cy, half, rad float64) float64 {
		dx := math.Abs(x-cx) - (half - rad)
		dy := math.Abs(y-cy) - (half - rad)
		ox := math.Max(dx, 0)
		oy := math.Max(dy, 0)
		return math.Sqrt(ox*ox+oy*oy) + math.Min(math.Max(dx, dy), 0) - rad
	}
	clampU8 := func(v float64) uint8 {
		if v < 0 {
			return 0
		}
		if v > 255 {
			return 255
		}
		return uint8(v + 0.5)
	}
	lerp := func(a, b, t float64) float64 { return a + (b-a)*t }

	for y := 0; y < sz; y++ {
		for x := 0; x < sz; x++ {
			fx, fy := float64(x)+0.5, float64(y)+0.5
			if !inRoundRect(fx, fy, sz/2, sz/2, sz/2-2, 28) {
				continue
			}
			// Classic IG diagonal gradient: yellow -> orange -> pink -> purple.
			t := math.Max(0, math.Min(1, (fx*0.55+(sz-fy)*0.85)/(sz*1.35)))
			var r, g, b float64
			switch {
			case t < 0.35:
				k := t / 0.35
				r, g, b = lerp(131, 225, k), lerp(58, 48, k), lerp(180, 108, k)
			case t < 0.7:
				k := (t - 0.35) / 0.35
				r, g, b = lerp(225, 253, k), lerp(48, 89, k), lerp(108, 73, k)
			default:
				k := (t - 0.7) / 0.3
				r, g, b = lerp(253, 252, k), lerp(89, 175, k), lerp(73, 69, k)
			}
			// White camera outline
			dOuter := math.Abs(distRoundRect(fx, fy, sz/2, sz/2, 36, 18))
			dLens := math.Abs(math.Hypot(fx-sz/2, fy-sz/2) - 18)
			dDot := math.Hypot(fx-84, fy-44)
			if dOuter < 3.6 || dLens < 3.6 || dDot < 5.0 {
				r, g, b = 255, 255, 255
			}
			img.SetNRGBA(x, y, color.NRGBA{R: clampU8(r), G: clampU8(g), B: clampU8(b), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	bmp, err := ui.DecodeBitmap(buf.Bytes())
	if err != nil {
		panic(err)
	}
	return bmp
}()
