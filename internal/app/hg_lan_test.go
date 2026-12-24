package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestHGLANAuthAndStreamProxy(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-3" {
			w.Header().Set("Content-Range", "bytes 0-3/10")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "0123")
			return
		}
		_, _ = io.WriteString(w, "0123456789")
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL + "/video.mp4")
	if err != nil {
		t.Fatal(err)
	}

	a := &app{}
	a.hgLAN.token = "secret123"
	a.hgLAN.streams = map[string]hgLANStream{
		"s1": {target: target},
	}
	srv := httptest.NewServer(a.hgLANHandler())
	defer srv.Close()

	// Unauthenticated request rejected.
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET / without token = %d, want 401", resp.StatusCode)
	}

	// Token query grants access and sets session cookie.
	resp, err = http.Get(srv.URL + "/?token=secret123")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "红果短剧") {
		t.Fatalf("GET / with token = %d, len=%d", resp.StatusCode, len(body))
	}
	var ck *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == hgLANCookieName {
			ck = c
		}
	}
	if ck == nil {
		t.Fatal("missing auth cookie")
	}

	// Stream proxy forwards Range requests using the cookie.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/stream/s1", nil)
	req.AddCookie(ck)
	req.Header.Set("Range", "bytes=0-3")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	chunk, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(chunk) != "0123" {
		t.Fatalf("stream proxy = %d %q, want 206 \"0123\"", resp.StatusCode, string(chunk))
	}
}
