package app

import (
	"bytes"
	"errors"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"douyin/internal/dy"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/i18n"
)

func dmTestApp(t *testing.T) (*app, *[]mygo.NotificationOptions) {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("APPDATA", cfg)
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("HOME", cfg)
	var notices []mygo.NotificationOptions
	a := withRoots(&app{pages: []*page{stub("推荐", 1)}, signedIn: true, me: dy.User{ID: "A"}, posted: make(chan func(), 16), paused: true})
	a.dmPrefs = dmNotificationSettings{}
	a.dmNotify = func(n mygo.NotificationOptions) { notices = append(notices, n) }
	a.now = func() time.Time { return time.Date(2026, 8, 5, 12, 0, 0, 0, time.Local) }
	t.Cleanup(a.stopDMWatch)
	return a, &notices
}

func pollTestDMs(t *testing.T, a *app, chats ...dy.Chat) {
	t.Helper()
	a.fetchDMs = func() ([]dy.Chat, error) { return chats, nil }
	if a.dmWatch == nil {
		a.syncDMWatch()
	} else {
		a.refreshDMs(nil)
	}
	drain(t, a, func() bool { return !a.dmFetching })
}

func TestDMNotificationBatch(t *testing.T) {
	a, notices := dmTestApp(t)
	now := a.clockNow()
	chat := dy.Chat{ID: "0:1:2", Peer: dy.User{Name: "Li"}, Msgs: []dy.Message{{Text: "history", Time: now.Add(-time.Hour)}}}
	pollTestDMs(t, a, chat)
	if len(*notices) != 0 || a.dmUnread() != 0 {
		t.Fatal("notified on first sync")
	}
	a.hiddenDMs = hiddenDMs{"A": {"hidden": now.UnixMilli()}}
	hidden := dy.Chat{ID: "hidden", Msgs: []dy.Message{{Time: now.Add(time.Second), Text: "hidden"}}}
	old := dy.Chat{ID: "old", Msgs: []dy.Message{{Time: now.Add(-time.Hour), Text: "older conversation"}}}
	chat.Msgs = append(chat.Msgs,
		dy.Message{Text: "history missing from first sync", Time: now.Add(-time.Minute)},
		dy.Message{Mine: true, Time: now}, dy.Message{Tip: true, Time: now},
		dy.Message{Text: "first", Time: now}, dy.Message{Text: "last", Time: now.Add(time.Second)})
	pollTestDMs(t, a, hidden, chat, old)
	pollTestDMs(t, a, chat, hidden)
	if len(*notices) != 1 || a.dmUnread() != 2 {
		t.Fatalf("single conversation: %+v, unread %d", *notices, a.dmUnread())
	}
	n := (*notices)[0]
	if n.ID != "dy-dm:A:0:1:2" || !strings.Contains(n.Title, "Li · 2") || n.Body != "last" {
		t.Fatalf("single chat payload: %+v", n)
	}
	chat.Msgs = append(chat.Msgs, dy.Message{Text: "same millisecond", Time: now.Add(time.Second)})
	other := dy.Chat{ID: "new", Peer: dy.User{Name: "Chen"}, Msgs: []dy.Message{{Time: now.Add(-time.Minute)}, {Time: now.Add(2 * time.Second), Share: dy.Share{Title: "shared work"}}}}
	pollTestDMs(t, a, other, chat)
	pollTestDMs(t, a, chat, other)
	if len(*notices) != 2 || a.dmUnread() != 4 {
		t.Fatalf("multi: %+v, unread %d", *notices, a.dmUnread())
	}
	n = (*notices)[1]
	if n.ID != "dy-dm:A:" || n.Title != "2 个会话 · 2 条新私信" || n.Body != "Chen: shared work" {
		t.Fatalf("summary payload: %+v", n)
	}
	if !a.openDMNotice(n.ID) || a.dms == nil || a.dms.open != -1 || a.dmUnread() != 0 {
		t.Fatal("summary did not open inbox and clear badge")
	}
	drain(t, a, func() bool { return !a.dmFetching })
}

func TestDMNotificationForegroundAndJump(t *testing.T) {
	a, notices := dmTestApp(t)
	chat := dy.Chat{ID: "chat:42", Peer: dy.User{Name: "Li"}}
	other := dy.Chat{ID: "other", Peer: dy.User{Name: "Chen"}}
	pollTestDMs(t, a, chat, other)
	a.openDMs()
	drain(t, a, func() bool { return !a.dmFetching })
	a.openChat(a.dms, 0)
	a.dms.draft = "draft"
	for i, state := range []string{"front", "unfocused", "minimized", "tray", "other chat", "other mode"} {
		a.awayMainOff, a.awayMainMin, a.inTray = state == "unfocused", state == "minimized", state == "tray"
		if state == "other chat" {
			a.openChat(a.dms, 1)
		}
		if state == "other mode" {
			a.mode = modeBili
			a.dms = nil
		}
		chat.Msgs = append(chat.Msgs, dy.Message{Time: a.clockNow().Add(time.Duration(i) * time.Second), Text: state})
		pollTestDMs(t, a, chat, other)
		if len(*notices) != i || a.dmUnread() != i {
			t.Fatalf("%s: %v unread %d", state, *notices, a.dmUnread())
		}
		if i == 0 && (a.dms.draft != "draft" || a.dms.chats[0].Msgs[0].Text != "front") {
			t.Fatal("foreground delivery lost draft or content")
		}
	}
	other.Msgs = []dy.Message{{Time: a.clockNow().Add(time.Minute), Text: "also unread"}}
	pollTestDMs(t, a, other, chat)
	a.inTray, a.awayMainMin, a.settingsOpen = true, true, true
	if !a.openDMNotice((*notices)[0].ID) {
		t.Fatal("click rejected")
	}
	drain(t, a, func() bool { return !a.dmFetching })
	if a.inTray || a.awayMainMin || a.settingsOpen || a.mode != modeDouyin || a.dms == nil || a.dms.open != 1 || a.dms.chats[a.dms.open].ID != chat.ID || a.dmUnread() != 1 {
		t.Fatalf("jump: mode %v, tray %v, inbox %+v, unread %d", a.mode, a.inTray, a.dms, a.dmUnread())
	}
	tt := newTester(a)
	tt.Frame()
	if !tt.HasText("other mode") || !tt.HasText("返回私信列表") {
		t.Fatalf("jump did not render chat: %q", tt.Texts())
	}
	click(t, tt, "返回私信列表")
	if a.dmUnread() != 0 {
		t.Fatal("return to inbox left unread badge")
	}
}

func TestDMNotificationSessionAndBackoff(t *testing.T) {
	a, notices := dmTestApp(t)
	var calls atomic.Int32
	gate := make(chan struct{})
	a.fetchDMs = func() ([]dy.Chat, error) {
		calls.Add(1)
		<-gate
		return nil, errors.New("offline")
	}
	a.syncDMWatch()
	a.openDMs()
	a.syncDMWatch()
	close(gate)
	drain(t, a, func() bool { return !a.dmFetching })
	if calls.Load() != 1 || a.dmWatch.delay <= dmPollInterval || a.dms.msg != "offline" {
		t.Fatalf("concurrent requests %d, delay %s, error %q", calls.Load(), a.dmWatch.delay, a.dms.msg)
	}
	chat := dy.Chat{ID: "chat", Msgs: []dy.Message{{Text: "old", Time: a.clockNow()}}}
	pollTestDMs(t, a, chat)
	if len(*notices) != 0 || a.dmWatch.delay != dmPollInterval {
		t.Fatal("first success after failure was not a baseline")
	}
	gate = make(chan struct{})
	a.fetchDMs = func() ([]dy.Chat, error) {
		<-gate
		return []dy.Chat{{ID: "chat", Msgs: []dy.Message{{Text: "stale", Time: a.clockNow().Add(time.Hour)}}}}, nil
	}
	a.refreshDMs(nil)
	a.resetAccount()
	a.signedIn, a.me.ID = true, "B"
	a.fetchDMs = func() ([]dy.Chat, error) { return []dy.Chat{chat}, nil }
	a.syncDMWatch()
	close(gate)
	drain(t, a, func() bool { return !a.dmFetching })
	if len(*notices) != 0 || a.dmWatch.account != "B" || a.dmWatch.baseline.IsZero() || a.openDMNotice("dy-dm:A:chat") {
		t.Fatal("stale delivery or failed to seed new login")
	}
	chat.Msgs = append(chat.Msgs, dy.Message{Text: "after switch", Time: a.clockNow().Add(time.Minute)})
	pollTestDMs(t, a, chat)
	if len(*notices) != 1 || (*notices)[0].ID != "dy-dm:B:chat" {
		t.Fatalf("new account: %+v", *notices)
	}
	a.dmPrefs.Disabled = true
	a.syncDMWatch()
	if a.dmWatch != nil || a.dmUnread() != 0 {
		t.Fatal("disabled watch left active")
	}
}

func TestDMNotificationTimerAndLaunch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, notices := dmTestApp(t)
		a.me.ID = ""
		a.acctBusy = true
		if !a.openDMNotice("dy-dm:A:chat") {
			t.Fatal("launch click lost before login")
		}
		a.acctBusy, a.me.ID = false, "A"
		var calls atomic.Int32
		a.fetchDMs = func() ([]dy.Chat, error) {
			n := calls.Add(1)
			return []dy.Chat{{ID: "chat", Msgs: []dy.Message{{Time: a.clockNow().Add(time.Duration(n) * time.Second), Text: "new"}}}}, nil
		}
		dmLoginChanged(a)
		drain(t, a, func() bool { return !a.dmFetching })
		if a.dms == nil || a.dms.open != 0 || calls.Load() != 1 || len(*notices) != 0 {
			t.Fatal("cold click did not use baseline fetch")
		}
		a.mode, a.dySnap, a.me.ID, a.signedIn = modeTikTok, &platformSnapshot{signedIn: true, me: dy.User{ID: "A"}}, "TikTok", false
		a.dms = nil
		time.Sleep(dmPollInterval)
		synctest.Wait()
		drain(t, a, func() bool { return len(*notices) == 1 })
		if calls.Load() != 2 || (*notices)[0].ID != "dy-dm:A:chat" {
			t.Fatal("timer stopped or used TikTok identity")
		}
		a.quitting = true
		a.stopDMWatch()
		time.Sleep(2 * dmPollInterval)
		synctest.Wait()
		if len(a.posted) > 0 || calls.Load() != 2 {
			t.Fatal("timer survived quit")
		}
	})
}

func TestDMNotificationTray(t *testing.T) {
	for _, linux := range []bool{false, true} {
		t.Run(onOff(linux, "indicator", "native"), func(t *testing.T) {
			a, notices := dmTestApp(t)
			tr := &fakeTray{}
			a.newTray = func() (trayHandle, error) {
				if linux {
					return &indicatorTray{trayHandle: tr}, nil
				}
				return tr, nil
			}
			a.setAlwaysShowTray(true)
			pollTestDMs(t, a)
			chat := dy.Chat{ID: "x", Msgs: []dy.Message{{Text: "hello", Time: a.clockNow()}}}
			pollTestDMs(t, a, chat)
			icon, err := png.Decode(bytes.NewReader(tr.icon))
			if err != nil || bytes.Equal(tr.icon, trayPNG) || tr.tip != "MyDouyin (1 条未读私信)" || len(*notices) != 1 {
				t.Fatalf("badge %v, tooltip %q, notices %v", err, tr.tip, *notices)
			}
			r, g, b, _ := icon.At(24, 7).RGBA()
			if r <= g || r <= b {
				t.Fatal("missing red dot")
			}
			items := a.trayMenuItems()
			if linux {
				menu := tr.menu
				a.refreshTrayMenu()
				if tr.menu != menu || tr.onRightClick != nil {
					t.Fatal("indicator menu rebuilt without a change")
				}
				items = tr.menu.Items()
			}
			if items[0].Label != "1 条未读私信" {
				t.Fatal("missing unread menu item")
			}
			a.inTray = true
			items[0].Click(nil, nil)
			drain(t, a, func() bool { return !a.dmFetching })
			if a.inTray || a.dms == nil || !bytes.Equal(tr.icon, trayPNG) || tr.tip != "MyDouyin" || linux && tr.menu.Items()[0].Label == items[0].Label {
				t.Fatalf("menu click failed to restore empty tray state: inTray=%v dms=%v tip=%q", a.inTray, a.dms != nil, tr.tip)
			}
			a.dms = nil
			chat.Msgs = append(chat.Msgs, dy.Message{Time: a.clockNow().Add(time.Minute), Text: "new"})
			pollTestDMs(t, a, chat)
			if a.dmUnread() != 1 {
				t.Fatal("new unread missing")
			}
			a.resetAccount()
			if a.dmUnread() != 0 || !bytes.Equal(tr.icon, trayPNG) || tr.tip != "MyDouyin" {
				t.Fatal("logout left badge")
			}
		})
	}
}

func TestDMNotificationSettings(t *testing.T) {
	file := filepath.Join(t.TempDir(), "settings.json")
	a := withRoots(&app{pages: []*page{stub("推荐", 1)}})
	a.loadSettings(file)
	if a.dmPrefs.Disabled {
		t.Fatalf("defaults: %+v", a.dmPrefs)
	}
	tt := newTester(a)
	tt.SetRegion(i18n.Region{Locale: "en-GB", HourCycle: 24})
	a.openModeSettings(modeDouyin)
	tt.Frame()
	if _, ok := tt.Find("私信免打扰开关"); ok {
		t.Fatal("quiet hours toggle should be removed")
	}
	click(t, tt, "新私信弹窗提醒开关")
	if !a.dmPrefs.NoPopup {
		t.Fatal("toggle did not disable DM popup")
	}
	click(t, tt, "新私信声音提醒开关")
	if !a.dmPrefs.NoSound {
		t.Fatal("toggle did not disable DM sound")
	}
	click(t, tt, "抖音私信桌面通知开关")
	if !a.dmPrefs.Disabled {
		t.Fatal("toggle did not disable DM notifications")
	}
	a.saveSettings()
	if err := a.flushSettings(); err != nil {
		t.Fatal(err)
	}
	var b app
	b.loadSettings(file)
	if b.dmPrefs != a.dmPrefs {
		t.Fatalf("saved %+v, loaded %+v", a.dmPrefs, b.dmPrefs)
	}
}

func TestDMTopBarBadge(t *testing.T) {
	a, _ := dmTestApp(t)
	now := a.clockNow()
	chat := dy.Chat{ID: "0:1:2", Peer: dy.User{Name: "Li"}, Msgs: []dy.Message{{Text: "hi", Time: now.Add(-time.Minute)}}}
	pollTestDMs(t, a, chat)
	tt := newTester(a)
	tt.Frame()
	if _, ok := tt.Find("1"); ok {
		t.Fatal("unexpected unread badge before new DM")
	}
	chat.Msgs = append(chat.Msgs, dy.Message{Text: "new", Time: now})
	pollTestDMs(t, a, chat)
	tt.Frame()
	if _, ok := tt.Find("1"); !ok {
		t.Fatalf("missing DM unread badge in top bar: %q", tt.Texts())
	}
}

func TestDMTipPopup(t *testing.T) {
	a, _ := dmTestApp(t)
	now := a.clockNow()
	chat := dy.Chat{ID: "chat:tip", Peer: dy.User{Name: "Alice"}, Msgs: []dy.Message{{Text: "old", Time: now.Add(-time.Minute)}}}
	pollTestDMs(t, a, chat)
	chat.Msgs = append(chat.Msgs, dy.Message{Text: "你好呀", Time: now})
	pollTestDMs(t, a, chat)
	if a.dmTip == nil || a.dmTip.title != "Alice" || a.dmTip.body != "你好呀" {
		t.Fatalf("unexpected dmTip: %+v", a.dmTip)
	}
	tt := newTester(a)
	tt.Frame()
	if _, ok := tt.Find("你好呀"); !ok {
		t.Fatalf("tip body not rendered: %q", tt.Texts())
	}
	click(t, tt, "关闭提示")
	if a.dmTip != nil {
		t.Fatal("close button did not dismiss dmTip")
	}
	chat.Msgs = append(chat.Msgs, dy.Message{Text: "第二条", Time: now.Add(time.Second)})
	pollTestDMs(t, a, chat)
	tt.Frame()
	click(t, tt, "Alice")
	drain(t, a, func() bool { return !a.dmFetching })
	if a.dmTip != nil || a.dms == nil || a.dms.open != 0 {
		t.Fatalf("clicking tip did not open chat: tip=%+v dms=%+v", a.dmTip, a.dms)
	}
}

func TestDMHistoryLoadOlder(t *testing.T) {
	a, _ := dmTestApp(t)
	now := a.clockNow()
	chat := dy.Chat{ID: "chat:hist", Peer: dy.User{Name: "Bob"}, Msgs: []dy.Message{
		{ServerID: 2, Text: "latest", Time: now},
	}}
	pollTestDMs(t, a, chat)
	a.openDMTarget(chat.ID)
	drain(t, a, func() bool { return !a.dmFetching })

	a.fetchDMHistory = func(_ dy.Chat, anchor uint64) ([]dy.Message, uint64, bool, error) {
		switch anchor {
		case 0:
			// Overlaps with latest; should auto-advance to 100.
			return []dy.Message{{ServerID: 2, Text: "latest", Time: now}}, 100, true, nil
		case 100:
			return []dy.Message{{ServerID: 1, Text: "oldest", Time: now.Add(-time.Hour)}}, 0, false, nil
		default:
			t.Fatalf("unexpected anchor %d", anchor)
			return nil, 0, false, nil
		}
	}

	tt := newTester(a)
	tt.Frame()
	drain(t, a, func() bool { return !a.dmHistoryState(a.dms, chat.ID).loading })
	if got := a.dms.chats[0].Msgs; len(got) != 2 || got[0].Text != "oldest" || got[1].Text != "latest" {
		t.Fatalf("merged history = %+v", got)
	}
	// Background poll must preserve the loaded older messages.
	pollTestDMs(t, a, chat)
	if got := a.dms.chats[0].Msgs; len(got) != 2 || got[0].Text != "oldest" {
		t.Fatalf("poll lost loaded history: %+v", got)
	}
	tt.Frame()
	if _, ok := tt.Find("没有更早的消息了"); !ok {
		t.Fatalf("missing done indicator: %q", tt.Texts())
	}
}

func TestDMHistoryAutoLoadOnScrollTop(t *testing.T) {
	a, _ := dmTestApp(t)
	now := a.clockNow()
	var msgs []dy.Message
	for i := range 30 {
		msgs = append(msgs, dy.Message{
			ServerID: uint64(100 + i),
			Order:    uint64(100 + i),
			Text:     "msg",
			Time:     now.Add(time.Duration(i) * time.Second),
		})
	}
	chat := dy.Chat{ID: "chat:autoscroll", Peer: dy.User{Name: "Eve"}, Msgs: msgs}
	pollTestDMs(t, a, chat)
	a.openDMTarget(chat.ID)
	drain(t, a, func() bool { return !a.dmFetching })

	called := false
	a.fetchDMHistory = func(_ dy.Chat, anchor uint64) ([]dy.Message, uint64, bool, error) {
		called = true
		return []dy.Message{{ServerID: 1, Order: 1, Text: "older-msg", Time: now.Add(-time.Hour)}}, 0, false, nil
	}

	tt := newTester(a)
	tt.Frame() // first frame: scrolls to bottom (MaxY > 0)
	st := a.dmHistoryState(a.dms, chat.ID)
	if !st.inited || st.scroll.MaxY <= 0 {
		t.Fatalf("expected scrollable chat, got inited=%v maxY=%v", st.inited, st.scroll.MaxY)
	}
	if called {
		t.Fatal("should not auto-load while at bottom")
	}
	st.scroll.Y = 10 // user scrolls up near top
	tt.Frame()
	drain(t, a, func() bool { return !st.loading })
	if !called || len(a.dms.chats[0].Msgs) != 31 || a.dms.chats[0].Msgs[0].Text != "older-msg" {
		t.Fatalf("scroll-up did not auto-load older messages: called=%v len=%d", called, len(a.dms.chats[0].Msgs))
	}
}

func TestDMVoiceBubble(t *testing.T) {
	a, _ := dmTestApp(t)
	now := a.clockNow()
	chat := dy.Chat{
		ID:   "chat:voice",
		Peer: dy.User{Name: "VoicePeer"},
		Msgs: []dy.Message{{
			ServerID: 99,
			Text:     `[语音 5"]`,
			Time:     now,
			Voice:    &dy.Voice{URLs: []string{"https://example.com/a.mpeg"}, Duration: 4803 * time.Millisecond, Text: "你好语音"},
		}},
	}
	pollTestDMs(t, a, chat)
	a.openDMTarget(chat.ID)
	drain(t, a, func() bool { return !a.dmFetching })

	tt := newTester(a)
	tt.Frame()
	for _, want := range []string{`5"`, "点击播放", "你好语音"} {
		if _, ok := tt.Find(want); !ok {
			t.Fatalf("missing %q in voice bubble: %q", want, tt.Texts())
		}
	}
}

func TestDMAntiRecallAndPersistence(t *testing.T) {
	a, _ := dmTestApp(t)
	cfg := os.Getenv("APPDATA")
	now := a.clockNow()
	msg1 := dy.Message{ServerID: 501, Text: "秘密消息", Time: now.Add(-10 * time.Second)}
	// Simulate instant WebSocket push caching before any HTTP poll.
	a.cacheIMPush("A", "chat:recall", msg1)

	// Server replaces 501 with a recall tip (even with a different ServerID) on the follow-up poll.
	recallTip := dy.Message{ServerID: 999, Tip: true, Text: "对方撤回了一条消息", Time: now}
	pollTestDMs(t, a, dy.Chat{ID: "chat:recall", Peer: dy.User{Name: "Carol"}, Msgs: []dy.Message{recallTip}})

	// Restart into a new app instance sharing the same config dir.
	b, _ := dmTestApp(t)
	t.Setenv("APPDATA", cfg)
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("HOME", cfg)
	pollTestDMs(t, b, dy.Chat{ID: "chat:recall", Peer: dy.User{Name: "Carol"}, Msgs: []dy.Message{recallTip}})
	b.openDMTarget("chat:recall")
	drain(t, b, func() bool { return !b.dmFetching })

	got := b.dms.chats[0].Msgs
	if len(got) < 2 || got[0].Text != "秘密消息" || !got[0].Recalled {
		t.Fatalf("anti-recall failed: %+v", got)
	}
	tt := newTester(b)
	tt.Frame()
	if _, ok := tt.Find("8月5日 · 已撤回"); !ok {
		t.Fatalf("missing recalled badge in UI: %q", tt.Texts())
	}
}

func TestDMAntiRecallHidedPlaceholder(t *testing.T) {
	a, _ := dmTestApp(t)
	now := a.clockNow()
	voice := dy.Message{
		ServerID: 7720649101730186789,
		Text:     `[语音 5"]`,
		Time:     now.Add(-5 * time.Second),
		Voice:    &dy.Voice{URLs: []string{"https://example.com/v.m4a"}, Duration: 5 * time.Second},
	}
	a.cacheIMPush("A", "chat:voice-recall", voice)

	// Server keeps the same ServerID but replaces its body with "Recall Content Hided" (Tip=false, Voice=nil).
	hided := dy.Message{
		ServerID: 7720649101730186789,
		Text:     "Recall Content Hided",
		Time:     now.Add(-5 * time.Second),
	}
	pollTestDMs(t, a, dy.Chat{ID: "chat:voice-recall", Peer: dy.User{Name: "Carol"}, Msgs: []dy.Message{hided}})
	a.openDMTarget("chat:voice-recall")
	drain(t, a, func() bool { return !a.dmFetching })

	got := a.dms.chats[0].Msgs
	if len(got) != 1 || got[0].Text != `[语音 5"]` || got[0].Voice == nil || !got[0].Recalled {
		t.Fatalf("Recall Content Hided overwrote cached voice: %+v", got)
	}

	// Unknown-card fallback must also not overwrite a real cached message.
	fallback := dy.Message{
		ServerID: 7720649101730186789,
		Text:     "[分享或卡片，请在抖音里查看]",
		Time:     now.Add(-5 * time.Second),
	}
	pollTestDMs(t, a, dy.Chat{ID: "chat:voice-recall", Peer: dy.User{Name: "Carol"}, Msgs: []dy.Message{fallback}})
	got = a.dms.chats[0].Msgs
	if len(got) != 1 || got[0].Text != `[语音 5"]` || got[0].Voice == nil || !got[0].Recalled {
		t.Fatalf("fallback overwrote cached voice: %+v", got)
	}
}

func TestDMImageBubbleAndCacheUpgrade(t *testing.T) {
	a, _ := dmTestApp(t)
	a.img = newImages(nil, a.post)
	webpBytes, err := os.ReadFile("../../testdata/comment-anim.webp")
	if err != nil {
		t.Fatal(err)
	}
	now := a.clockNow()
	// Old cache entry without Image
	oldMsg := dy.Message{ServerID: 701, Text: "[图片]", Time: now}
	pollTestDMs(t, a, dy.Chat{ID: "chat:img", Peer: dy.User{Name: "ImgPeer"}, Msgs: []dy.Message{oldMsg}})

	// Upgraded poll with Image populated
	newMsg := dy.Message{ServerID: 701, Text: "[图片]", Time: now, Image: &dy.IMImage{Data: webpBytes, Width: 100, Height: 100}}
	pollTestDMs(t, a, dy.Chat{ID: "chat:img", Peer: dy.User{Name: "ImgPeer"}, Msgs: []dy.Message{newMsg}})
	a.openDMTarget("chat:img")
	drain(t, a, func() bool { return !a.dmFetching })

	if got := a.dms.chats[0].Msgs; len(got) != 1 || got[0].Image == nil {
		t.Fatalf("cache did not upgrade old message with Image: %+v", got)
	}
	tt := newTester(a)
	tt.Frame()
	if _, ok := tt.Find("[图片]"); ok {
		t.Fatalf("expected rendered image instead of [图片] fallback: %q", tt.Texts())
	}
	click(t, tt, "查看大图")
	tt.Frame()
	if !a.picViewer.open {
		t.Fatal("clicking DM image did not open picViewer")
	}
}

func TestDMQuotedReply(t *testing.T) {
	a, _ := dmTestApp(t)
	now := a.clockNow()
	orig := dy.Message{ServerID: 12345, Text: "原消息内容", Time: now.Add(-time.Minute)}
	chat := dy.Chat{ID: "chat:q", ShortID: 99, Peer: dy.User{Name: "Dan", ID: "sec-dan"}, Msgs: []dy.Message{orig}}
	pollTestDMs(t, a, chat)
	a.openDMTarget(chat.ID)
	drain(t, a, func() bool { return !a.dmFetching })

	var gotText string
	var gotQuote dy.Message
	a.sendDMQuote = func(_ dy.Chat, text string, q dy.Message) (dy.Message, error) {
		gotText, gotQuote = text, q
		return dy.Message{
			Mine:  true,
			Text:  text,
			Time:  now,
			Quote: &dy.Quote{ServerID: q.ServerID, Sender: q.Sender, Text: q.Text},
		}, nil
	}

	a.setDMReply(a.dms, a.dms.chats[0], orig)
	tt := newTester(a)
	tt.Frame()
	if _, ok := tt.Find("引用 Dan：原消息内容"); !ok {
		t.Fatalf("missing quote bar: %q", tt.Texts())
	}
	a.dms.draft = "收到"
	a.sendDirectMessage(a.dms)
	drain(t, a, func() bool { return !a.dms.sending })
	// Simulate server echo arriving with ServerID != 0 and Quote == nil; must deduplicate and keep Quote.
	echo := dy.Message{ServerID: 99001, Mine: true, Text: "收到", Time: now.Add(time.Second)}
	pollTestDMs(t, a, dy.Chat{ID: chat.ID, ShortID: 99, Peer: chat.Peer, Msgs: []dy.Message{orig, echo}})
	if got := a.dms.chats[0].Msgs; len(got) != 2 || got[1].ServerID != 99001 || got[1].Quote == nil {
		t.Fatalf("duplicate or lost quote on echo: %+v", got)
	}
	if gotText != "收到" || gotQuote.ServerID != 12345 || a.dms.replyTo[chat.ID] != nil {
		t.Fatalf("sendDMQuote = (%q, %+v), replyTo=%v", gotText, gotQuote, a.dms.replyTo)
	}
	tt.Frame()
	if _, ok := tt.Find("Dan：原消息内容"); !ok {
		t.Fatalf("missing quote in sent bubble: %q", tt.Texts())
	}
}
