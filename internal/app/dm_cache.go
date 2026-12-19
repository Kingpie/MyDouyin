package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"douyin/internal/dy"
)

const dmCacheMaxPerChat = 200

func dmCachePath(account string) string {
	sf := settingsFile()
	if sf == "" || account == "" {
		return ""
	}
	safe := strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(account)
	return filepath.Join(filepath.Dir(sf), "dm-cache-v2-"+safe+".json")
}

func (a *app) ensureDMCache(account string) map[string][]dy.Message {
	if account == "" {
		return nil
	}
	if a.dmCache != nil && a.dmCacheAccount == account {
		return a.dmCache
	}
	a.dmCacheAccount = account
	a.dmCache = map[string][]dy.Message{}
	if p := dmCachePath(account); p != "" {
		if b, err := os.ReadFile(p); err == nil {
			var loaded map[string][]dy.Message
			if json.Unmarshal(b, &loaded) == nil && loaded != nil {
				a.dmCache = loaded
			}
		}
	}
	return a.dmCache
}

func (a *app) saveDMCache(account string) {
	if account == "" || a.dmCacheAccount != account || a.dmCache == nil {
		return
	}
	p := dmCachePath(account)
	if p == "" {
		return
	}
	if b, err := json.Marshal(a.dmCache); err == nil {
		_ = os.MkdirAll(filepath.Dir(p), 0o700)
		_ = os.WriteFile(p, b, 0o600)
	}
}

func isRecallPlaceholder(m dy.Message) bool {
	if m.Tip && strings.Contains(m.Text, "撤回") {
		return true
	}
	t := strings.TrimSpace(m.Text)
	return strings.EqualFold(t, "Recall Content Hided") ||
		strings.EqualFold(t, "Recall Content Hidden")
}

// cacheIMPush immediately records a WebSocket-pushed message into the local
// cache before the follow-up HTTP refresh completes, so even sub-second recalls
// are preserved.
func (a *app) cacheIMPush(account, convID string, m dy.Message) {
	if account == "" || convID == "" || m.ServerID == 0 || m.Tip || isRecallPlaceholder(m) {
		return
	}
	cache := a.ensureDMCache(account)
	if cache == nil {
		return
	}
	for _, cur := range cache[convID] {
		if cur.ServerID == m.ServerID {
			return
		}
	}
	updated := append(slices.Clone(cache[convID]), m)
	sort.SliceStable(updated, func(i, j int) bool {
		return updated[i].Time.Before(updated[j].Time)
	})
	if len(updated) > dmCacheMaxPerChat {
		updated = updated[len(updated)-dmCacheMaxPerChat:]
	}
	cache[convID] = updated
	a.saveDMCache(account)
}

// preserveRecalledMessages merges cached messages with a fresh server batch:
// if a previously cached non-tip message is replaced by a recall tip or
// disappears from the server's time window, the original message is kept and
// marked Recalled=true.
func preserveRecalledMessages(cached, incoming []dy.Message) []dy.Message {
	if len(cached) == 0 {
		return incoming
	}
	if len(incoming) == 0 {
		return cached
	}
	inBySID := make(map[uint64]dy.Message, len(incoming))
	var minT, maxT, maxRecallT time.Time
	for _, m := range incoming {
		if m.ServerID != 0 {
			inBySID[m.ServerID] = m
		}
		if !m.Time.IsZero() {
			if minT.IsZero() || m.Time.Before(minT) {
				minT = m.Time
			}
			if maxT.IsZero() || m.Time.After(maxT) {
				maxT = m.Time
			}
			if isRecallPlaceholder(m) && (maxRecallT.IsZero() || m.Time.After(maxRecallT)) {
				maxRecallT = m.Time
			}
		}
	}

	seen := make(map[dmMsgKey]bool, len(cached)+len(incoming))
	out := make([]dy.Message, 0, len(cached)+len(incoming))
	var localPending []dy.Message
	for _, m := range cached {
		if m.ServerID == 0 && m.Mine && !m.Tip {
			// Match against incoming server-confirmed echo of our optimistic send.
			matched := false
			for _, cur := range incoming {
				if cur.ServerID != 0 && cur.Mine && !cur.Tip && cur.Text == m.Text && absDuration(cur.Time.Sub(m.Time)) <= 2*time.Minute {
					matched = true
					if m.Quote != nil {
						localPending = append(localPending, m)
					}
					break
				}
			}
			if matched {
				continue
			}
		}
		if m.ServerID != 0 && !m.Tip {
			if cur, ok := inBySID[m.ServerID]; ok {
				if isRecallPlaceholder(cur) {
					m.Recalled = true
				} else if !cur.Tip {
					if cur.Text == "[分享或卡片，请在抖音里查看]" && m.Text != "" && m.Text != "[分享或卡片，请在抖音里查看]" {
						// Keep cached original message instead of overwriting with an unknown-card fallback.
					} else {
						recalled := m.Recalled
						quote := m.Quote
						img := m.Image
						voice := m.Voice
						m = cur
						m.Recalled = recalled
						if m.Quote == nil {
							m.Quote = quote
						}
						if m.Image == nil {
							m.Image = img
						}
						if m.Voice == nil {
							m.Voice = voice
						}
					}
				}
			} else if (!minT.IsZero() && !m.Time.IsZero() && !m.Time.Before(minT) && !m.Time.After(maxT)) ||
				(!maxRecallT.IsZero() && !m.Time.IsZero() && !m.Time.After(maxRecallT) && maxRecallT.Sub(m.Time) <= 3*time.Minute) {
				m.Recalled = true
			}
		}
		k := msgIdentity(m)
		if !seen[k] {
			seen[k] = true
			out = append(out, m)
		}
	}
	for _, m := range incoming {
		if m.ServerID != 0 && m.Mine && m.Quote == nil {
			for _, lp := range localPending {
				if lp.Text == m.Text && absDuration(m.Time.Sub(lp.Time)) <= 2*time.Minute {
					m.Quote = lp.Quote
					break
				}
			}
		}
		k := msgIdentity(m)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, m)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Time.Before(out[j].Time)
	})
	return out
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func (a *app) syncDMCache(account string, chats []dy.Chat) []dy.Chat {
	cache := a.ensureDMCache(account)
	if cache == nil {
		return chats
	}
	changed := false
	for i := range chats {
		id := chats[i].ID
		if id == "" {
			continue
		}
		merged := preserveRecalledMessages(cache[id], chats[i].Msgs)
		chats[i].Msgs = merged
		trimmed := merged
		if len(trimmed) > dmCacheMaxPerChat {
			trimmed = slices.Clone(trimmed[len(trimmed)-dmCacheMaxPerChat:])
		}
		if !slices.EqualFunc(cache[id], trimmed, func(x, y dy.Message) bool {
			return x.ServerID == y.ServerID && x.Recalled == y.Recalled && x.Text == y.Text &&
				x.Time.Equal(y.Time) && (x.Image == nil) == (y.Image == nil) &&
				(x.Image == nil || len(x.Image.URLs) == len(y.Image.URLs)) &&
				(x.Voice == nil) == (y.Voice == nil)
		}) {
			cache[id] = trimmed
			changed = true
		}
	}
	if changed {
		a.saveDMCache(account)
	}
	return chats
}
