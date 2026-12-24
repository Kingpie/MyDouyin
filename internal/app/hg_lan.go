package app

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"douyin/internal/hg"
	"douyin/internal/media"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

//go:embed hg_lan.html
var hgLANIndexHTML []byte

const (
	hgLANDefaultAddr   = "0.0.0.0:43230"
	hgLANCookieName    = "hg_lan_token"
	hgLANMaxStreams    = 6
	hgLANRequestBudget = 20 * time.Second
)

type hgLANStream struct {
	target  *url.URL
	release func()
	created time.Time
}

type hgLANServer struct {
	mu      sync.Mutex
	srv     *http.Server
	ln      net.Listener
	token   string
	addr    string
	running bool
	lastErr string
	streams map[string]hgLANStream
	order   []string
}

func newHGLANToken() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (a *app) hgLANURL() string {
	a.hgLAN.mu.Lock()
	defer a.hgLAN.mu.Unlock()
	if !a.hgLAN.running || a.hgLAN.ln == nil {
		return ""
	}
	_, port, _ := net.SplitHostPort(a.hgLAN.ln.Addr().String())
	ip := preferredLANIP()
	return fmt.Sprintf("http://%s:%s/?token=%s", ip, port, a.hgLAN.token)
}

func (a *app) hgLANRunning() bool {
	a.hgLAN.mu.Lock()
	defer a.hgLAN.mu.Unlock()
	return a.hgLAN.running
}

func (a *app) startHGLAN() error {
	a.hgLAN.mu.Lock()
	if a.hgLAN.running {
		a.hgLAN.mu.Unlock()
		return nil
	}
	if a.hgLAN.token == "" {
		a.hgLAN.token = newHGLANToken()
	}
	addr := strings.TrimSpace(os.Getenv("MYDOUYIN_HG_LAN_ADDR"))
	if addr == "" {
		addr = hgLANDefaultAddr
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		a.hgLAN.lastErr = err.Error()
		a.hgLAN.mu.Unlock()
		return err
	}
	srv := &http.Server{
		Handler:           a.hgLANHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	a.hgLAN.ln = ln
	a.hgLAN.srv = srv
	a.hgLAN.addr = ln.Addr().String()
	a.hgLAN.running = true
	a.hgLAN.lastErr = ""
	if a.hgLAN.streams == nil {
		a.hgLAN.streams = make(map[string]hgLANStream)
	}
	a.hgLAN.mu.Unlock()

	// Ensure the Hongguo Go client exists without altering the Windows UI.
	a.ensureHG()
	log.Printf("hongguo: LAN H5 started at %s", a.hgLANURL())
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("hongguo: LAN H5 stopped: %v", err)
		}
	}()
	return nil
}

func (a *app) stopHGLAN() {
	a.hgLAN.mu.Lock()
	srv := a.hgLAN.srv
	a.hgLAN.srv = nil
	a.hgLAN.ln = nil
	a.hgLAN.running = false
	var releases []func()
	for _, st := range a.hgLAN.streams {
		if st.release != nil {
			releases = append(releases, st.release)
		}
	}
	a.hgLAN.streams = nil
	a.hgLAN.order = nil
	a.hgLAN.mu.Unlock()

	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}
	for _, rel := range releases {
		rel()
	}
}

func (a *app) hgLANCheckAuth(w http.ResponseWriter, r *http.Request) bool {
	a.hgLAN.mu.Lock()
	want := a.hgLAN.token
	a.hgLAN.mu.Unlock()
	if want == "" {
		return true
	}
	if q := r.URL.Query().Get("token"); q != "" && subtle.ConstantTimeCompare([]byte(q), []byte(want)) == 1 {
		http.SetCookie(w, &http.Cookie{
			Name:     hgLANCookieName,
			Value:    want,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   30 * 24 * 3600,
		})
		return true
	}
	if ck, err := r.Cookie(hgLANCookieName); err == nil && subtle.ConstantTimeCompare([]byte(ck.Value), []byte(want)) == 1 {
		return true
	}
	return false
}

func (a *app) hgLANHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if !a.hgLANCheckAuth(w, r) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `<!doctype html><meta name="viewport" content="width=device-width,initial-scale=1"><body style="background:#0f1014;color:#fff;font-family:sans-serif;padding:40px 20px;text-align:center"><h3>需要访问令牌</h3><p style="color:#9ca3af">请在 MyDouyin「设置 → 红果短剧」复制完整的局域网链接打开。</p></body>`)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(hgLANIndexHTML)
	})
	mux.HandleFunc("GET /api/discover", a.hgLANAuth(a.hgLANDiscover))
	mux.HandleFunc("GET /api/rank", a.hgLANAuth(a.hgLANRank))
	mux.HandleFunc("GET /api/search", a.hgLANAuth(a.hgLANSearch))
	mux.HandleFunc("GET /api/series/{id}", a.hgLANAuth(a.hgLANSeries))
	mux.HandleFunc("GET /api/img", a.hgLANAuth(a.hgLANImage))
	mux.HandleFunc("GET /api/play/{id}", a.hgLANAuth(a.hgLANPlay))
	mux.HandleFunc("GET /api/stream/{id}", a.hgLANAuth(a.hgLANServeStream))
	return mux
}

func (a *app) hgLANAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.hgLANCheckAuth(w, r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

type hgLANSeriesItem struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Cover    string `json:"cover"`
	Abstract string `json:"abstract"`
	Status   string `json:"status"`
	Score    string `json:"score"`
}

func mapHGLANSeries(s hg.Series) hgLANSeriesItem {
	return hgLANSeriesItem{
		ID:       s.ID,
		Title:    s.Title,
		Cover:    s.CoverURL,
		Abstract: s.Abstract,
		Status:   s.DisplayStatus(),
		Score:    s.Score,
	}
}

func writeHGLANJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

func (a *app) hgLANService() *hg.Client {
	if a.hg != nil && a.hg.svc != nil {
		if c, ok := a.hg.svc.(*hg.Client); ok {
			return c
		}
	}
	return nil
}

func (a *app) hgLANDiscover(w http.ResponseWriter, r *http.Request) {
	svc := a.hgLANService()
	if svc == nil {
		http.Error(w, "hongguo not ready", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), hgLANRequestBudget)
	defer cancel()
	page, err := svc.Discover(ctx, "", r.URL.Query().Get("cursor"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	items := make([]hgLANSeriesItem, 0, len(page.Items))
	for _, s := range page.Items {
		items = append(items, mapHGLANSeries(s))
	}
	writeHGLANJSON(w, map[string]any{"items": items, "cursor": page.Cursor, "hasMore": page.HasMore})
}

func (a *app) hgLANRank(w http.ResponseWriter, r *http.Request) {
	svc := a.hgLANService()
	if svc == nil {
		http.Error(w, "hongguo not ready", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), hgLANRequestBudget)
	defer cancel()
	page, err := svc.ShortRank(ctx, "", "", r.URL.Query().Get("cursor"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	items := make([]hgLANSeriesItem, 0, len(page.Items))
	for _, s := range page.Items {
		items = append(items, hgLANSeriesItem{
			ID:     s.SeriesID,
			Title:  s.Title,
			Cover:  s.CoverURL,
			Score:  s.Score,
			Status: fmt.Sprintf("#%d", s.Position),
		})
	}
	writeHGLANJSON(w, map[string]any{"items": items, "cursor": page.Cursor, "hasMore": page.HasMore})
}

func (a *app) hgLANSearch(w http.ResponseWriter, r *http.Request) {
	svc := a.hgLANService()
	if svc == nil {
		http.Error(w, "hongguo not ready", http.StatusServiceUnavailable)
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeHGLANJSON(w, map[string]any{"items": []hgLANSeriesItem{}, "hasMore": false})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), hgLANRequestBudget)
	defer cancel()
	page, err := svc.Search(ctx, q, r.URL.Query().Get("cursor"), hg.SearchAll)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	items := make([]hgLANSeriesItem, 0, len(page.Items))
	for _, s := range page.Items {
		items = append(items, mapHGLANSeries(s))
	}
	writeHGLANJSON(w, map[string]any{"items": items, "cursor": page.Cursor, "hasMore": page.HasMore})
}

func (a *app) hgLANSeries(w http.ResponseWriter, r *http.Request) {
	svc := a.hgLANService()
	if svc == nil {
		http.Error(w, "hongguo not ready", http.StatusServiceUnavailable)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), hgLANRequestBudget)
	defer cancel()
	s, err := svc.GetSeries(ctx, id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	eps, err := svc.ListEpisodes(ctx, id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	type epItem struct {
		ID    string `json:"id"`
		Index int    `json:"index"`
		Title string `json:"title"`
	}
	epOut := make([]epItem, 0, len(eps))
	for _, ep := range eps {
		epOut = append(epOut, epItem{ID: ep.ID, Index: ep.Index, Title: ep.Title})
	}
	writeHGLANJSON(w, map[string]any{"series": mapHGLANSeries(s), "episodes": epOut})
}

func (a *app) hgLANImage(w http.ResponseWriter, r *http.Request) {
	svc := a.hgLANService()
	if svc == nil {
		http.Error(w, "hongguo not ready", http.StatusServiceUnavailable)
		return
	}
	raw := strings.TrimSpace(r.URL.Query().Get("u"))
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		http.Error(w, "bad url", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	b, err := svc.Image(ctx, raw)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	ct := http.DetectContentType(b)
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(b)
}

func (a *app) hgLANPlay(w http.ResponseWriter, r *http.Request) {
	svc := a.hgLANService()
	if svc == nil {
		http.Error(w, "hongguo not ready", http.StatusServiceUnavailable)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		http.Error(w, "missing episode id", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), hgLANRequestBudget)
	defer cancel()
	pb, err := svc.ResolvePlayback(ctx, id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	var key []byte
	if pb.Protected {
		if key, err = hg.DecodeKeyHex(pb.KeyHex); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
	}
	cands := hgCandidates(pb, "智能", key)
	if len(cands) == 0 {
		http.Error(w, "no playable stream", http.StatusNotFound)
		return
	}
	var proxyURL string
	var release func()
	var lastErr error
	for _, cand := range cands {
		opts := media.StreamOptions{Client: svc.MediaClient(), DASH: cand.dash}
		if cand.dash == nil {
			opts.DecryptKey = key
		}
		if u, rel, perr := media.ExposeProxy(context.Background(), cand.url, opts, true); perr == nil {
			proxyURL, release = u, rel
			break
		} else {
			lastErr = perr
		}
	}
	if proxyURL == "" {
		if lastErr == nil {
			lastErr = fmt.Errorf("failed to expose stream")
		}
		http.Error(w, lastErr.Error(), http.StatusBadGateway)
		return
	}
	target, err := url.Parse(proxyURL)
	if err != nil {
		release()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sid := newHGLANToken()
	var evicted []func()
	a.hgLAN.mu.Lock()
	if a.hgLAN.streams == nil {
		a.hgLAN.streams = make(map[string]hgLANStream)
	}
	a.hgLAN.streams[sid] = hgLANStream{target: target, release: release, created: time.Now()}
	a.hgLAN.order = append(a.hgLAN.order, sid)
	for len(a.hgLAN.order) > hgLANMaxStreams {
		oldID := a.hgLAN.order[0]
		a.hgLAN.order = a.hgLAN.order[1:]
		if old, ok := a.hgLAN.streams[oldID]; ok {
			delete(a.hgLAN.streams, oldID)
			if old.release != nil {
				evicted = append(evicted, old.release)
			}
		}
	}
	a.hgLAN.mu.Unlock()
	for _, rel := range evicted {
		rel()
	}
	writeHGLANJSON(w, map[string]any{
		"episodeId": id,
		"url":       "/api/stream/" + sid,
		"duration":  pb.Duration.Seconds(),
	})
}

func (a *app) hgLANServeStream(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimSpace(r.PathValue("id"))
	a.hgLAN.mu.Lock()
	st, ok := a.hgLAN.streams[sid]
	a.hgLAN.mu.Unlock()
	if !ok || st.target == nil {
		http.NotFound(w, r)
		return
	}
	rp := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = st.target.Scheme
			req.URL.Host = st.target.Host
			req.URL.Path = st.target.Path
			req.URL.RawQuery = st.target.RawQuery
			req.Host = st.target.Host
		},
	}
	rp.ServeHTTP(w, r)
}

func preferredLANIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1"
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipNet.IP.To4()
			if ip4 != nil && !ip4.IsLoopback() && !ip4.IsLinkLocalUnicast() {
				return ip4.String()
			}
		}
	}
	return "127.0.0.1"
}

func (a *app) hgLANSettingsRow(c *ui.Context, s *settingsUI) {
	on := a.hgLANRunning()
	desc := "同一 Wi-Fi 下用 iPhone Safari 刷红果短剧，完全不影响电脑使用"
	if on {
		if u := a.hgLANURL(); u != "" {
			desc = u
		}
	} else if a.hgLAN.lastErr != "" {
		desc = "启动失败：" + a.hgLAN.lastErr
	}
	s.row("手机局域网看红果", desc, func() {
		if on {
			if ui.Button(c.Key("hgLANCopy"), tl("复制链接")).Clicked() {
				if u := a.hgLANURL(); u != "" {
					mygo.Clipboard.WriteText(u)
					a.toast = "已复制局域网链接"
				}
			}
			if ui.Button(c.Key("hgLANStop"), tl("关闭")).Clicked() {
				a.stopHGLAN()
			}
			return
		}
		if ui.Button(c.Key("hgLANStart"), tl("开启")).Clicked() {
			if err := a.startHGLAN(); err != nil {
				a.toast = "开启失败：" + err.Error()
			} else if u := a.hgLANURL(); u != "" {
				mygo.Clipboard.WriteText(u)
				a.toast = "已开启并复制链接"
			}
		}
	})
}
