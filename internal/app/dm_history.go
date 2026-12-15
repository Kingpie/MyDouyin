package app

import (
	"slices"
	"sort"

	"douyin/internal/dy"
)

type dmMsgKey struct {
	serverID uint64
	timeMS   int64
	mine     bool
	tip      bool
	sender   string
	text     string
	shareID  string
}

func msgIdentity(m dy.Message) dmMsgKey {
	if m.ServerID != 0 {
		return dmMsgKey{serverID: m.ServerID}
	}
	return dmMsgKey{
		timeMS:  m.Time.UnixMilli(),
		mine:    m.Mine,
		tip:     m.Tip,
		sender:  m.Sender.ID,
		text:    m.Text,
		shareID: m.Share.ID,
	}
}

// mergeDMMessages combines two message lists, deduplicating and sorting
// chronologically (oldest first) so background polls keep loaded history.
func mergeDMMessages(existing, incoming []dy.Message) []dy.Message {
	if len(existing) == 0 {
		return incoming
	}
	if len(incoming) == 0 {
		return existing
	}
	seen := make(map[dmMsgKey]bool, len(existing)+len(incoming))
	out := make([]dy.Message, 0, len(existing)+len(incoming))
	add := func(m dy.Message) {
		k := msgIdentity(m)
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, m)
	}
	for _, m := range existing {
		add(m)
	}
	for _, m := range incoming {
		add(m)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Time.Before(out[j].Time)
	})
	return out
}

func (a *app) dmHistoryState(d *dms, chatID string) *dmHistoryState {
	if d == nil || chatID == "" {
		return nil
	}
	if d.history == nil {
		d.history = map[string]*dmHistoryState{}
	}
	st := d.history[chatID]
	if st == nil {
		st = &dmHistoryState{}
		d.history[chatID] = st
	}
	return st
}

func (a *app) loadOlderDMs(d *dms, ch dy.Chat) {
	if a.quitting || a.acctBusy || d == nil || ch.ID == "" {
		return
	}
	st := a.dmHistoryState(d, ch.ID)
	if st.loading || st.done {
		return
	}
	fetch := a.fetchDMHistory
	if fetch == nil && a.c != nil {
		fetch = a.c.ChatHistory
	}
	if fetch == nil {
		return
	}
	st.loading = true
	st.err = ""
	anchor := st.anchor
	if anchor == 0 {
		for _, m := range ch.Msgs {
			if m.Order != 0 && (anchor == 0 || m.Order < anchor) {
				anchor = m.Order
			}
		}
	}
	existing := slices.Clone(ch.Msgs)
	gen := a.acctGen
	go func() {
		var collected []dy.Message
		nextAnchor := anchor
		more := false
		var err error
		seen := make(map[dmMsgKey]bool, len(existing))
		for _, m := range existing {
			seen[msgIdentity(m)] = true
		}
		// The first anchor=0 page overlaps with get_message_by_init's latest
		// batch; advance once automatically if it brings no older messages yet.
		for range 2 {
			var page []dy.Message
			var next uint64
			page, next, more, err = fetch(ch, nextAnchor)
			if err != nil {
				break
			}
			added := 0
			for _, m := range page {
				k := msgIdentity(m)
				if !seen[k] {
					seen[k] = true
					added++
				}
				collected = append(collected, m)
			}
			if next == 0 || next == nextAnchor {
				more = false
			}
			nextAnchor = next
			if added > 0 || !more {
				break
			}
		}
		a.post(func() {
			st.loading = false
			if a.quitting || a.acctGen != gen || a.dms != d {
				return
			}
			if err != nil {
				st.err = err.Error()
				return
			}
			st.anchor = nextAnchor
			st.done = !more || len(collected) == 0
			if idx := slices.IndexFunc(d.chats, func(c dy.Chat) bool { return c.ID == ch.ID }); idx >= 0 {
				before := len(d.chats[idx].Msgs)
				d.chats[idx].Msgs = preserveRecalledMessages(d.chats[idx].Msgs, collected)
				if len(d.chats[idx].Msgs) > before {
					st.prevMaxY = st.scroll.MaxY
					st.keepAnchor = true
				}
				if cache := a.ensureDMCache(d.account); cache != nil {
					trimmed := d.chats[idx].Msgs
					if len(trimmed) > dmCacheMaxPerChat {
						trimmed = slices.Clone(trimmed[len(trimmed)-dmCacheMaxPerChat:])
					}
					cache[ch.ID] = trimmed
					a.saveDMCache(d.account)
				}
			}
		})
	}()
}
