package app

import (
	"maps"
	"slices"
	"time"

	"douyin/internal/dy"
)

// hiddenDMs maps a Douyin sec_uid and conversation ID to a Unix millisecond.
// Settings snapshots share these maps with the background writer. Replace the
// outer map and only the changed account's entries on each edit.
type hiddenDMs map[string]map[string]int64

func (a *app) setHiddenDMs(account string, entries map[string]int64) {
	next := maps.Clone(a.hiddenDMs)
	if len(entries) == 0 {
		delete(next, account)
	} else {
		if next == nil {
			next = make(hiddenDMs)
		}
		next[account] = entries
	}
	a.hiddenDMs = next
	a.saveSettings()
}

func lastDMTime(ch dy.Chat) int64 {
	if len(ch.Msgs) == 0 {
		return 0
	}
	return ch.Msgs[len(ch.Msgs)-1].Time.UnixMilli()
}

func (a *app) hideDM(account string, ch dy.Chat) {
	if account == "" || ch.ID == "" {
		return
	}
	hidden := maps.Clone(a.hiddenDMs[account])
	if hidden == nil {
		hidden = make(map[string]int64)
	}
	hidden[ch.ID] = max(time.Now().UnixMilli(), lastDMTime(ch))
	a.setHiddenDMs(account, hidden)
	a.readDMs(ch.ID)
}

func (a *app) unhideNewDMs(account string, chats []dy.Chat) {
	hidden := a.hiddenDMs[account]
	if len(hidden) == 0 {
		return
	}
	var next map[string]int64
	for _, ch := range chats {
		if at, ok := hidden[ch.ID]; ok && lastDMTime(ch) > at {
			if next == nil {
				next = maps.Clone(hidden)
			}
			delete(next, ch.ID)
		}
	}
	if next != nil {
		a.setHiddenDMs(account, next)
	}
}

// The panel and the background timer share one request, even if the user
// closes and reopens the panel while Chats is still reading pages.
func (a *app) refreshDMs(d *dms) {
	if a.quitting || a.acctBusy || a.dmFetching {
		return
	}
	client, fetch := a.c, a.fetchDMs
	if fetch == nil && client != nil {
		fetch = client.Chats
	}
	if fetch == nil || d != nil && !d.sync.start() {
		return
	}
	gen, watch, account := a.acctGen, a.dmWatch, a.dmAccount()
	if account == "" && watch != nil {
		account = watch.account
	}
	if d != nil && d.account != "" {
		account = d.account
	}
	a.dmFetching = true
	started := a.clockNow()
	go func() {
		chats, err := fetch()
		// On cold start the profile may still be waiting for the following list.
		// Resolve the owner before showing any potentially hidden rows.
		if account == "" && client != nil && (len(chats) > 0 || watch != nil && err == nil) {
			me, lookupErr := client.Self()
			if lookupErr != nil {
				chats, err = nil, lookupErr
			}
			account = me.ID
		}
		a.post(func() {
			defer func() {
				a.dmFetching = false
				if a.dmWatch != nil && a.dmWatch.wsPending {
					a.dmWatch.wsPending = false
					a.refreshDMs(a.dms)
					return
				}
				if a.dmWatch != nil && a.dmWatch.timer == nil {
					a.syncDMWatch()
				}
			}()
			if d != nil {
				d.sync.busy = false
			}
			if a.quitting {
				return
			}
			owner := a.dmAccount()
			if gen != a.acctGen || a.acctBusy || account != "" && owner != "" && owner != account {
				if d != nil {
					d.sync.at = time.Time{}
				}
				return
			}
			if watch != nil && watch == a.dmWatch {
				a.finishDMPoll(watch, account, chats, err, started)
			}
			if err == nil && account != "" {
				chats = a.syncDMCache(account, chats)
			}
			d := a.dms
			if d == nil || d.account != "" && account != "" && d.account != account {
				return
			}
			if account != "" {
				d.account = account
			}
			d.sync.at = time.Now()
			d.loading, d.msg = false, ""
			if err != nil {
				d.msg = err.Error()
				if len(chats) == 0 {
					return // keep the previous list on a failed poll
				}
			}
			a.unhideNewDMs(d.account, chats)
			// A chat opened during a poll keeps its draft and local replies,
			// even if the server reordered or omitted it in this batch.
			if d.open >= 0 && d.open < len(d.chats) {
				current := d.chats[d.open]
				d.open = slices.IndexFunc(chats, func(ch dy.Chat) bool { return ch.ID == current.ID })
				if d.open < 0 {
					d.open = len(chats)
					chats = append(chats, current)
				} else {
					chats[d.open].Msgs = preserveRecalledMessages(current.Msgs, chats[d.open].Msgs)
				}
			}
			d.chats = chats
			if d.jump != "" {
				a.selectDMTarget(d)
			}
		})
	}()
}
