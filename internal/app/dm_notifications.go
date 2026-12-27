package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"runtime"
	"slices"
	"strings"
	"time"

	"douyin/internal/dy"
	"github.com/egoist/mygo"
)

const (
	dmNoticePrefix   = "dy-dm:"
	dmPollInterval   = 5 * time.Second
	dmWSPollInterval = 60 * time.Second
)

// Only the UI thread touches a watch. Both a timer already posted to the
// window and an in-flight fetch must still belong to this login on return.
type dmWatch struct {
	account     string
	timer       *time.Timer
	delay       time.Duration
	ctx         context.Context
	cancel      context.CancelFunc
	baseline    time.Time
	seen        map[string]dmCursor
	unread      map[string]int
	total       int
	wsStarted   bool
	wsConnected bool
	wsPending   bool
}

// Chats exposes millisecond timestamps but no message IDs. Keep identities
// only for the latest millisecond, so a truncated or reordered inbox can't
// replay older messages. Signed image URLs and display names can change.
type dmCursor struct {
	at   time.Time
	keys map[dmKey]bool
}

type dmKey struct{ sender, text, share string }

type dmTip struct {
	account string
	target  string
	avatar  string
	title   string
	body    string
	expires time.Time
}

func (a *app) dmAccount() string {
	if a.isTikTok() {
		if a.dySnap != nil {
			return a.dySnap.me.ID
		}
		return ""
	}
	return a.me.ID
}

func (a *app) dmSignedIn() bool {
	signed, _ := a.douyinAccountState()
	// Launching directly into another service defers Douyin's WebView login
	// check. Chats checks the saved session with Self before reading the IM API.
	return signed || !a.douyinStarted && a.c.SignedIn()
}

func (a *app) stopDMWatch() {
	a.dmLaunch = ""
	a.closeDMTip()
	a.stopDMVoice()
	if w := a.dmWatch; w != nil {
		a.dmWatch = nil
		if w.timer != nil {
			w.timer.Stop()
		}
		w.cancel()
		if w.total > 0 {
			a.syncTray()
		}
	}
}

// As in bili_window.go, defer binding until after keyActions is built.
// Shortcuts can prompt a login, and the tray menu reaches playerKeys.
var dmLoginChanged func(*app)

func init() { dmLoginChanged = (*app).syncDMWatch }

func (a *app) syncDMWatch() {
	if a.quitting || a.dmPrefs.Disabled {
		a.stopDMWatch()
		return
	}
	if a.acctBusy {
		return
	}
	if !a.dmSignedIn() {
		a.stopDMWatch()
		return
	}
	owner := a.dmAccount()
	if w := a.dmWatch; w != nil && owner != "" && w.account != "" && owner != w.account {
		a.stopDMWatch()
	}
	if a.dmWatch == nil {
		ctx, cancel := context.WithCancel(context.Background())
		a.dmWatch = &dmWatch{account: owner, ctx: ctx, cancel: cancel, seen: make(map[string]dmCursor), unread: make(map[string]int)}
	}
	if !a.dmWatch.wsStarted && a.fetchDMs == nil && a.c != nil {
		a.dmWatch.wsStarted = true
		go a.runDMWebSocket(a.dmWatch)
	}
	if a.dmWatch.timer == nil && !a.dmFetching {
		a.refreshDMs(nil)
	}
}

func (a *app) runDMWebSocket(w *dmWatch) {
	a.c.WatchIM(w.ctx, func(ev dy.IMPushEvent) {
		a.post(func() {
			if a.dmWatch != w || a.quitting || a.dmPrefs.Disabled || !a.dmSignedIn() {
				return
			}
			account := cmp.Or(w.account, a.dmAccount())
			a.cacheIMPush(account, ev.ConvID, ev.Msg)
			if a.dmFetching {
				w.wsPending = true
				return
			}
			a.refreshDMs(a.dms)
		})
	}, func(connected bool) {
		a.post(func() {
			if a.dmWatch == w {
				w.wsConnected = connected
			}
		})
	})
}

func (a *app) finishDMPoll(w *dmWatch, account string, chats []dy.Chat, err error, started time.Time) {
	if a.dmPrefs.Disabled || !a.dmSignedIn() {
		a.stopDMWatch()
		return
	}
	if w.timer != nil {
		w.timer.Stop()
	}
	interval := dmPollInterval
	if w.wsConnected {
		interval = dmWSPollInterval
	}
	if err != nil || account == "" {
		w.delay = min(5*time.Minute, 2*max(interval, w.delay))
	} else {
		w.delay = interval
		w.account = account
		a.receiveDMs(w, chats, started)
	}
	var timer *time.Timer
	timer = time.AfterFunc(w.delay, func() {
		a.post(func() {
			if a.dmWatch == w && w.timer == timer {
				w.timer = nil
				a.syncDMWatch()
			}
		})
	})
	w.timer = timer
	if err == nil && account != "" && a.dmLaunch != "" {
		id := a.dmLaunch
		a.dmLaunch = ""
		a.openDMNotice(id)
	}
}

func (a *app) readingDM() string {
	d := a.dms
	if d == nil || d.open < 0 || d.open >= len(d.chats) || a.mode != modeDouyin || a.settingsOpen || a.loginOpen || a.theater {
		return ""
	}
	if a.screenLocked || a.inTray || a.awayMainMin || a.awayMainOff || a.bossHidden || a.stealth.hidMain {
		return ""
	}
	if a.win != nil && (!a.win.IsVisible() || a.win.IsMinimized() || !a.win.IsFocused()) {
		return ""
	}
	return d.chats[d.open].ID
}

func (a *app) receiveDMs(w *dmWatch, chats []dy.Chat, started time.Time) {
	reading := a.readingDM()
	var count, conversations int
	var target, name, avatar string
	var latest dy.Message
	for _, ch := range chats {
		if ch.ID == "" {
			continue
		}
		_, hidden := a.hiddenDMs[w.account][ch.ID]
		cursor := w.seen[ch.ID]
		// Later syncs can fill gaps in the history even for known chats.
		n := 0
		sawReading := false
		for _, m := range ch.Msgs {
			if m.Mine || m.Tip || m.Time.IsZero() || m.Time.Before(w.baseline) || m.Time.Before(cursor.at) {
				continue
			}
			if m.Time.After(cursor.at) {
				cursor = dmCursor{m.Time, make(map[dmKey]bool)}
			}
			key := dmKey{m.Sender.ID, m.Text, m.Share.ID}
			if cursor.keys[key] {
				continue
			}
			cursor.keys[key] = true
			if w.baseline.IsZero() || hidden || reading == ch.ID {
				if reading == ch.ID {
					sawReading = true
				}
				continue
			}
			n++
			if !m.Time.Before(latest.Time) {
				target, latest = ch.ID, m
				name = cmp.Or(ch.Peer.Name, m.Sender.Name, tl("抖音私信"))
				avatar = cmp.Or(ch.Peer.Avatar, m.Sender.Avatar)
			}
		}
		if sawReading {
			a.markDMRead(ch)
		}
		w.seen[ch.ID] = cursor
		if n > 0 {
			w.unread[ch.ID] += n
			count += n
			conversations++
		}
	}
	if w.baseline.IsZero() {
		w.baseline = started.Add(-30 * time.Second).Truncate(time.Millisecond)
	}
	if count == 0 {
		return
	}
	w.total += count
	a.syncTray()
	preview := cmp.Or(latest.Text, latest.Share.Title)
	if preview == "" {
		preview = tl(onOff(latest.Sticker != nil, "[表情]", "[分享]"))
	}
	preview = strings.Join(strings.Fields(preview), " ")
	if text := []rune(preview); len(text) > 100 {
		preview = string(text[:100]) + "…"
	}
	if sender := latest.Sender.Name; sender != "" && sender != name {
		preview = sender + ": " + preview
	}
	title := name
	if conversations > 1 {
		target = ""
		title = fmt.Sprintf(tl("%d 个会话 · %d 条新私信"), conversations, count)
		preview = name + ": " + preview
	} else if count > 1 {
		title = fmt.Sprintf(tl("%s · %d 条新私信"), name, count)
	}
	if !a.dmPrefs.NoPopup {
		a.dmTip = &dmTip{
			account: w.account,
			target:  target,
			avatar:  avatar,
			title:   title,
			body:    preview,
			expires: a.clockNow().Add(8 * time.Second),
		}
		if avatar != "" && a.img != nil {
			a.img.getSized(avatar, avatarEdge)
		}
	}
	opts := mygo.NotificationOptions{ID: dmNoticePrefix + w.account + ":" + target, Title: rawStr(title), Body: rawStr(preview)}
	if a.dmNotify != nil {
		if !a.dmPrefs.NoPopup {
			opts.Silent = a.dmPrefs.NoSound
			a.dmNotify(opts)
		}
	} else {
		if dmSoundPlaysSeparately {
			opts.Silent = true
			if !a.dmPrefs.NoSound {
				playDMNotifySound()
			}
		} else {
			opts.Silent = a.dmPrefs.NoSound
		}
		if !a.dmPrefs.NoPopup {
			if runtime.GOOS == "windows" && a.win != nil {
				a.showDMTipWindow()
			} else if a.win != nil && mygo.NotificationsSupported() {
				go func() {
					if err := mygo.NewNotification(opts).ShowContext(w.ctx); err != nil && !errors.Is(err, mygo.ErrNotificationsDenied) && !errors.Is(err, context.Canceled) {
						log.Printf("douyin: DM notification: %v", err)
					}
				}()
			}
		}
	}
}

func (a *app) readDMs(id string) {
	w := a.dmWatch
	if w == nil || w.total == 0 {
		return
	}
	if id == "" {
		clear(w.unread)
		w.total = 0
		a.closeDMTip()
	} else {
		if a.dmTip != nil && a.dmTip.target == id {
			a.closeDMTip()
		}
		if w.unread[id] == 0 {
			return
		}
		w.total -= w.unread[id]
		delete(w.unread, id)
	}
	a.syncTray()
}

func (a *app) markDMRead(ch dy.Chat) {
	// Disabled until read_badge_count (field 8 of cmd 2002) is parsed from the
	// conversation info: omitting it resets Douyin mobile's unread calculation
	// to badge_count - 0 (showing 99+ unread).
	_ = ch
}

func (a *app) openDMNotice(id string) bool {
	rest, ok := strings.CutPrefix(id, dmNoticePrefix)
	if !ok {
		return false
	}
	owner, target, ok := strings.Cut(rest, ":")
	if !ok || owner == "" || a.quitting {
		return false
	}
	account := a.dmAccount()
	if account == "" && a.dmWatch != nil {
		account = a.dmWatch.account
	}
	if account == "" && !a.dmPrefs.Disabled && (a.acctBusy || a.dmSignedIn()) {
		a.dmLaunch = id
		return true
	}
	if a.acctBusy || account != owner || !a.dmSignedIn() {
		return false
	}
	if _, hidden := a.hiddenDMs[owner][target]; hidden {
		return false
	}
	a.showFromTray()
	a.settingsOpen = false
	a.switchMode(modeDouyin)
	if a.theater {
		a.setFullScreen(false)
	}
	a.openDMTarget(target)
	a.redraw()
	return true
}

func (a *app) openDMTarget(target string) {
	a.sheet, a.notes = nil, nil
	a.closeDMTip()
	d := a.dms
	if d == nil || d.account != a.me.ID && a.me.ID != "" {
		d = &dms{open: -1, loading: true, account: a.me.ID}
		a.dms = d
	}
	d.jump = target
	if target == "" {
		a.closeChat(d)
	} else if a.selectDMTarget(d) {
		return
	} else {
		d.loading = true
		d.sync.at = time.Time{}
	}
	a.refreshDMs(d)
}

func (a *app) selectDMTarget(d *dms) bool {
	i := slices.IndexFunc(d.chats, func(ch dy.Chat) bool { return ch.ID == d.jump })
	if i < 0 {
		return false
	}
	a.openChat(d, i)
	return true
}
