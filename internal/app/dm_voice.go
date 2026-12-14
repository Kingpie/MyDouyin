package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"douyin/internal/dy"
	"github.com/egoist/mygo/audio"
	_ "github.com/egoist/mygo/audio/mp3"
)

type dmVoicePlayer struct {
	key     string
	loading bool
	playing bool
	err     string
	cancel  context.CancelFunc
	player  *audio.Player
}

func dmVoiceKey(m dy.Message) string {
	if m.ServerID != 0 {
		return fmt.Sprintf("sid:%d", m.ServerID)
	}
	return fmt.Sprintf("ts:%d:%v", m.Time.UnixMilli(), m.Mine)
}

func (a *app) stopDMVoice() {
	v := a.dmVoice
	if v == nil {
		return
	}
	a.dmVoice = nil
	if v.cancel != nil {
		v.cancel()
	}
	if v.player != nil {
		v.player.Close()
	}
}

func (a *app) toggleDMVoice(m dy.Message) {
	if m.Voice == nil {
		return
	}
	key := dmVoiceKey(m)
	if v := a.dmVoice; v != nil && v.key == key {
		if v.loading {
			return
		}
		if v.playing {
			a.stopDMVoice()
			return
		}
	}
	a.stopDMVoice()
	if len(m.Voice.URLs) == 0 {
		a.dmVoice = &dmVoicePlayer{key: key, err: "语音地址无效"}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	v := &dmVoicePlayer{key: key, loading: true, cancel: cancel}
	a.dmVoice = v
	urls := append([]string(nil), m.Voice.URLs...)
	go func() {
		data, err := fetchDMVoiceBytes(ctx, urls)
		if err != nil {
			a.post(func() {
				if a.dmVoice == v {
					v.loading = false
					v.err = err.Error()
				}
			})
			return
		}
		p, err := audio.OpenStream(bytes.NewReader(data))
		if err != nil {
			a.post(func() {
				if a.dmVoice == v {
					v.loading = false
					v.err = "语音解码失败：" + err.Error()
				}
			})
			return
		}
		p.OnEnd(func() {
			a.post(func() {
				if a.dmVoice == v {
					a.stopDMVoice()
				}
			})
		})
		a.post(func() {
			if a.dmVoice != v || a.quitting {
				p.Close()
				return
			}
			v.loading = false
			v.playing = true
			v.player = p
			p.Play()
		})
	}()
}

func fetchDMVoiceBytes(ctx context.Context, urls []string) ([]byte, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	var lastErr error
	for _, u := range urls {
		req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("Referer", "https://www.douyin.com/")
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if resp.StatusCode != 200 {
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			continue
		}
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if len(data) > 0 {
			return data, nil
		}
	}
	if lastErr == nil {
		lastErr = errors.New("语音下载失败")
	}
	return nil, lastErr
}

func (a *app) downloadDMVoice(m dy.Message) {
	if m.Voice == nil || len(m.Voice.URLs) == 0 {
		a.toast = "语音地址无效"
		return
	}
	urls := append([]string(nil), m.Voice.URLs...)
	ts := m.Time
	if ts.IsZero() {
		ts = a.clockNow()
	}
	name := fmt.Sprintf("douyin-voice-%s.mp3", ts.Format("20060102-150405"))
	if m.ServerID != 0 {
		name = fmt.Sprintf("douyin-voice-%s-%d.mp3", ts.Format("20060102-150405"), m.ServerID)
	}
	go func() {
		dir, err := downloadsDir()
		if err != nil {
			a.post(func() { a.toast = "找不到下载目录：" + err.Error() })
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		data, err := fetchDMVoiceBytes(ctx, urls)
		if err != nil {
			a.post(func() { a.toast = "语音下载失败：" + err.Error() })
			return
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			a.post(func() { a.toast = "语音保存失败：" + err.Error() })
			return
		}
		a.post(func() { a.toast = "已保存语音：" + name })
	}()
}
