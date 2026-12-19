package dy

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// IM reads use the session cookies. Writes also need the signed-in page's
// device identity. Both use the IM SDK's protobuf envelope keyed by command.

// pb appends protobuf fields to a buffer: varints, and strings or messages.
type pb []byte

func (b pb) varint(v uint64) pb {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func (b pb) uint(field int, v uint64) pb { return b.varint(uint64(field) << 3).varint(v) }

func (b pb) bytes(field int, v []byte) pb {
	return append(b.varint(uint64(field)<<3|2).varint(uint64(len(v))), v...)
}

func (b pb) str(field int, v string) pb { return b.bytes(field, []byte(v)) }

// field is a decoded protobuf field: a varint's value, or a length-delimited
// field's bytes, a string or a message.
type field struct {
	n   int
	v   uint64
	raw []byte
}

// fields decodes one protobuf message's fields, in order.
func fields(b []byte) ([]field, error) {
	var out []field
	for len(b) > 0 {
		k, n := uvarint(b)
		if n == 0 {
			return nil, errors.New("dy: bad protobuf key")
		}
		b = b[n:]
		f := field{n: int(k >> 3)}
		switch k & 7 {
		case 0:
			if f.v, n = uvarint(b); n == 0 {
				return nil, errors.New("dy: bad protobuf varint")
			}
			b = b[n:]
		case 1:
			if len(b) < 8 {
				return nil, io.ErrUnexpectedEOF
			}
			b = b[8:]
		case 5:
			if len(b) < 4 {
				return nil, io.ErrUnexpectedEOF
			}
			b = b[4:]
		case 2:
			l, n := uvarint(b)
			if n == 0 || uint64(len(b)-n) < l {
				return nil, io.ErrUnexpectedEOF
			}
			f.raw, b = b[n:n+int(l)], b[n+int(l):]
		default:
			return nil, fmt.Errorf("dy: protobuf wire type %d", k&7)
		}
		out = append(out, f)
	}
	return out, nil
}

func uvarint(b []byte) (uint64, int) {
	var x uint64
	for i, c := range b {
		if i == 10 {
			return 0, 0
		}
		x |= uint64(c&0x7f) << (7 * i)
		if c < 0x80 {
			return x, i + 1
		}
	}
	return 0, 0
}

func imRequest(cmd int, seq, inboxType uint64, body pb) pb {
	req := pb(nil).uint(1, uint64(cmd)).uint(2, seq).str(3, "0.1.8").str(4, "").
		uint(5, 3).uint(6, inboxType).str(7, "0d50935:feat/pc-im-group").bytes(8, pb(nil).bytes(cmd, body)).
		str(9, "0").str(11, "douyin_pc").str(14, "360000")
	for _, kv := range [][2]string{{"session_aid", "6383"}, {"session_did", "0"}, {"app_name", "douyin_pc"},
		{"priority_region", "cn"}, {"user_agent", ua}, {"cookie_enabled", "true"},
		{"browser_language", "zh-CN"}, {"browser_platform", "MacIntel"}} {
		req = req.bytes(15, pb(nil).str(1, kv[0]).str(2, kv[1]))
	}
	return req.uint(18, 1).str(21, "douyin_web").str(22, "web_sdk")
}

// imCall sends the IM command cmd with its body, a message, and returns the
// reply's body for it.
func (c *Client) imCall(path string, cmd int, body pb) ([]byte, error) {
	return c.imCallEnvelope(path, cmd, cmd, pb(nil).bytes(cmd, body))
}

func (c *Client) imCallEnvelope(path string, cmd, replyCmd int, field8 pb) ([]byte, error) {
	seq := uint64(10000 + c.imSeq.Add(1))
	req := pb(nil).uint(1, uint64(cmd)).uint(2, seq).str(3, "0.1.8").str(4, "").
		uint(5, 3).uint(6, 1).str(7, "0d50935:feat/pc-im-group").bytes(8, field8).
		str(9, "0").str(11, "douyin_pc").str(14, "360000")
	for _, kv := range [][2]string{{"session_aid", "6383"}, {"session_did", "0"}, {"app_name", "douyin_pc"},
		{"priority_region", "cn"}, {"user_agent", ua}, {"cookie_enabled", "true"},
		{"browser_language", "zh-CN"}, {"browser_platform", "MacIntel"}} {
		req = req.bytes(15, pb(nil).str(1, kv[0]).str(2, kv[1]))
	}
	req = req.uint(18, 1).str(21, "douyin_web").str(22, "web_sdk")
	hr, err := http.NewRequest("POST", "https://imapi.douyin.com"+path, bytes.NewReader(req))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/x-protobuf")
	hr.Header.Set("Accept", "application/x-protobuf")
	hr.Header.Set("User-Agent", ua)
	hr.Header.Set("Referer", "https://www.douyin.com/")
	hr.Header.Set("Cookie", c.requestCookies().cookie)
	resp, err := c.http.Do(hr)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, ErrNeedLogin
	}
	if resp.Header.Get("X-Vc-Bdturing-Parameters") != "" {
		return nil, ErrVerify
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("dy: %s %s", path, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	return imReply(path, replyCmd, b)
}

func imReply(path string, cmd int, b []byte) ([]byte, error) {
	fs, err := fields(b)
	if err != nil {
		return nil, fmt.Errorf("dy: %s: %w", path, err)
	}
	var status uint64
	var msg string
	for _, f := range fs {
		switch f.n {
		case 3:
			status = f.v
		case 4:
			msg = string(f.raw)
		case 6:
			inner, err := fields(f.raw)
			if err != nil {
				return nil, fmt.Errorf("dy: %s: %w", path, err)
			}
			for _, g := range inner {
				if g.n == cmd {
					return g.raw, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("dy: %s: status %d %s", path, status, msg)
}

// Chat is a conversation of direct messages, with the messages the inbox
// holds of it, oldest first. A group chat's Peer is the group, its name and
// picture, with no ID.
type Chat struct {
	ownerUID     string
	ownerSession string
	fileBlocked  bool
	ID           string
	ShortID      uint64
	InboxType    uint64
	Ticket       string
	Group        bool
	Peer         User
	Msgs         []Message
}

// Message is a direct message. Tip marks Douyin's own notes in a chat, as
// "对方回复或关注你之前，只能发送一条文字消息". Text is what the inbox's list
// shows of it, a share's too.
type Message struct {
	ServerID  uint64
	Order     uint64
	IndexV2   uint64
	Mine, Tip bool
	Recalled  bool
	Sender    User // in a group chat, who sent one not the user's
	Text      string
	Share     Share // what it shares, its ID "" for none
	Sticker   *Sticker
	Voice     *Voice
	Image     *IMImage
	Quote     *Quote
	Time      time.Time
}

// Quote is the referenced message carried by a quoted reply.
type Quote struct {
	ServerID uint64
	Type     int
	Sender   User
	Text     string
}

// IMImage is a direct-message image preview embedded in kind 27 messages.
type IMImage struct {
	Data          []byte
	URLs          []string
	Width, Height int
}

// Voice is a direct-message audio clip (kind 17).
type Voice struct {
	URLs     []string
	Duration time.Duration
	Text     string // ai_audio_text if Douyin transcribed it
}

// Sticker is a standalone DM emoji with the preview addresses supplied by Douyin.
type Sticker struct {
	URLs          []string
	Width, Height int
}

// Share is a work a message shares, or a comment on one, as the message
// carries it: no author's name, and a comment's work no title, which the
// work itself has.
type Share struct {
	ID                 string // the work's aweme_id
	Album              bool   // a 图文 post
	Title, Cover       string
	Comment, Commenter string // a shared comment's
}

// Chats returns the logged-in user's conversations, the latest first, each
// with its recent messages. It marks nothing read.
// shortcut: only the messages the inbox's first sync carries; older ones need get_by_conversation (cmd 301), whose fields past the anchor are not read off yet.
func (c *Client) Chats() ([]Chat, error) {
	owner := imSession(c.cookies())
	me, err := c.Self()
	if err != nil {
		return nil, err
	}
	var chats []Chat
	byID := map[string]int{}
	var cursor uint64
	for range 10 { // pages, which one has held all so far
		// The cursor is the body's field 1, the page size its field 3; field 2
		// is ignored, and sending the cursor there fetched the first page
		// again and again (issue #68). The first page has no field 1: a 0
		// there gets no conversations.
		body := pb(nil)
		if cursor != 0 {
			body = body.uint(1, cursor)
		}
		b, err := c.imCall("/v1/message/get_message_by_init", 2043, body)
		if err != nil {
			return nil, err
		}
		fs, err := fields(b)
		if err != nil {
			return nil, err
		}
		more := false
		for _, f := range fs {
			switch f.n {
			case 1:
				ch, err := chat(f.raw, me.ID)
				if err != nil {
					return nil, err
				}
				if i, ok := byID[ch.ID]; ok {
					chats[i].ShortID = cmp.Or(chats[i].ShortID, ch.ShortID)
					chats[i].InboxType = cmp.Or(chats[i].InboxType, ch.InboxType)
					chats[i].Ticket = cmp.Or(chats[i].Ticket, ch.Ticket)
					chats[i].Msgs = append(chats[i].Msgs, ch.Msgs...)
				} else {
					byID[ch.ID] = len(chats)
					chats = append(chats, ch)
				}
			case 2:
				more = f.v != 0
			case 3:
				cursor = f.v
			}
		}
		if !more {
			break
		}
	}
	for i := range chats {
		chats[i].ownerUID, chats[i].ownerSession = me.UID, owner
		sort.SliceStable(chats[i].Msgs, func(a, b int) bool { return chats[i].Msgs[a].Time.Before(chats[i].Msgs[b].Time) })
	}
	sort.SliceStable(chats, func(a, b int) bool { return last(chats[a]).After(last(chats[b])) })
	return chats, c.names(chats)
}

// MarkRead reports ch's latest message index as read to Douyin (cmd 2002 /
// field 604) so unread counts clear across devices.
func (c *Client) MarkRead(ch Chat) error {
	if ch.ID == "" || ch.ShortID == 0 {
		return nil
	}
	var maxOrder, maxIndexV2 uint64
	for _, m := range ch.Msgs {
		if m.Order > maxOrder {
			maxOrder = m.Order
		}
		if m.IndexV2 > maxIndexV2 {
			maxIndexV2 = m.IndexV2
		}
	}
	if maxOrder == 0 {
		return nil
	}
	convType := uint64(1)
	if ch.Group {
		convType = 2
	}
	inner := pb(nil).str(1, ch.ID).uint(2, ch.ShortID).uint(3, convType).
		uint(4, maxOrder).uint(5, 0).uint(6, 0)
	if maxIndexV2 > 0 {
		inner = inner.uint(7, maxIndexV2)
	}
	if ch.Ticket != "" {
		inner = inner.str(9, ch.Ticket)
	}
	_, err := c.imCallEnvelope("/v1/conversation/mark_read", 2002, 2002, pb(nil).bytes(604, inner))
	return err
}

// ChatHistory fetches one older page of messages for ch via get_by_conversation
// (cmd 301), starting from anchor (0 for the latest page).
func (c *Client) ChatHistory(ch Chat, anchor uint64) ([]Message, uint64, bool, error) {
	if ch.ID == "" || ch.ShortID == 0 {
		return nil, 0, false, errors.New("当前会话不支持拉取历史消息")
	}
	me, err := c.Self()
	if err != nil {
		return nil, 0, false, err
	}
	myUID, _ := strconv.ParseUint(me.UID, 10, 64)
	convType := uint64(1)
	if ch.Group {
		convType = 2
	}
	if anchor == 0 {
		anchor = 9999999999999999
	}
	body := pb(nil).str(1, ch.ID).uint(2, convType).uint(3, ch.ShortID).uint(4, 1).uint(5, anchor).uint(6, 50)
	b, err := c.imCall("/v1/message/get_by_conversation", 301, body)
	if err != nil {
		return nil, 0, false, err
	}
	fs, err := fields(b)
	if err != nil {
		return nil, 0, false, err
	}
	var msgs []Message
	var nextAnchor uint64
	var hasMore bool
	for _, f := range fs {
		switch f.n {
		case 1:
			m, ok, err := parseIMMessage(f.raw, myUID, me.ID, ch.Group)
			if err != nil {
				return nil, 0, false, err
			}
			if ok {
				msgs = append(msgs, m)
			}
		case 2:
			nextAnchor = f.v
		case 3:
			hasMore = f.v != 0
		}
	}
	sort.SliceStable(msgs, func(a, b int) bool { return msgs[a].Time.Before(msgs[b].Time) })
	if ch.Group && len(msgs) > 0 {
		holder := []Chat{{Group: true, Msgs: msgs}}
		if err := c.names(holder); err != nil {
			return msgs, nextAnchor, hasMore, err
		}
		msgs = holder[0].Msgs
	}
	return msgs, nextAnchor, hasMore, nil
}

// SendDirectMessage sends one plain-text message using the conversation’s login.
// A failed or ambiguous response is returned to the caller without a resend.
func (c *Client) SendDirectMessage(ch Chat, text string) (Message, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Message{}, errors.New("请输入私信内容")
	}
	content, _ := json.Marshal(struct {
		Text          string    `json:"text"`
		AweType       int       `json:"aweType"`
		MentionUsers  [0]string `json:"mention_users"`
		RichTextInfos [0]string `json:"richTextInfos"`
	}{Text: text, AweType: 700})
	return c.sendIM(ch, 7, content, Message{Text: text}, newIMID(), nil)
}

// SendQuotedMessage sends a text reply quoting an earlier message in ch.
func (c *Client) SendQuotedMessage(ch Chat, text string, quote Message) (Message, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Message{}, errors.New("请输入私信内容")
	}
	if quote.ServerID == 0 {
		return c.SendDirectMessage(ch, text)
	}
	content, _ := json.Marshal(struct {
		Text          string    `json:"text"`
		AweType       int       `json:"aweType"`
		Type          int       `json:"type"`
		RichTextInfos [0]string `json:"richTextInfos"`
	}{Text: text, AweType: 703})
	sent := Message{
		Text:  text,
		Quote: quotedFromMessage(ch, quote),
	}
	return c.sendIM(ch, 7, content, sent, newIMID(), &quote)
}

func quotedFromMessage(ch Chat, quote Message) *Quote {
	sender := quote.Sender
	if sender.Name == "" && !quote.Mine {
		sender = ch.Peer
	}
	return &Quote{
		ServerID: quote.ServerID,
		Type:     quoteKind(quote),
		Sender:   sender,
		Text:     quote.Text,
	}
}

func quoteKind(m Message) int {
	switch {
	case m.Image != nil:
		return 27
	case m.Voice != nil:
		return 17
	case m.Sticker != nil:
		return 5
	default:
		return 7
	}
}

func newIMID() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

func (c *Client) sendIM(ch Chat, kind uint64, content []byte, sent Message, clientMsgID string, quote *Message) (Message, error) {
	if ch.ID == "" || ch.ShortID == 0 {
		return Message{}, errors.New("当前会话暂不支持回复")
	}
	writeGate.lock(true)
	defer writeGate.unlock()
	if !ch.sameLogin(c.cookies()) {
		return Message{}, ErrNeedLogin
	}
	if c.web == nil {
		return Message{}, errNoWeb
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	started := time.Now()
	reloaded := false
	if ready, rerr := c.web.Eval(ctx, `location.origin === "https://www.douyin.com" && !!window.webpackChunkdouyin_web`); rerr != nil || string(ready) != "true" {
		reloaded = true
		if err := c.web.Load(ctx, LoginURL, false); err != nil {
			return Message{}, errors.New("抖音私信页面加载失败，请稍后再试")
		}
	}
	cs, err := c.web.Cookies()
	if err != nil || !LoggedIn(cs) {
		return Message{}, errors.New("无法确认抖音网页登录状态，请重新打开私信")
	}
	if !ch.sameLogin(loginFromCookies(cs)) || !ch.sameLogin(c.cookies()) {
		return Message{}, ErrNeedLogin
	}
	now := time.Now()
	req := buildSendMessageRequest(ch, uint64(10000+c.imSeq.Add(1)), clientMsgID, kind, content, now, quote)
	deadline, _ := ctx.Deadline()
	b, err := c.web.Eval(ctx, imSendScript(req, deadline))
	var reply imSendReply
	if err != nil || json.Unmarshal(b, &reply) != nil {
		return Message{}, errIMUnconfirmed
	}
	if err := reply.outcome(); err != nil {
		if challenge, ok := err.(*IMVerifyError); ok {
			challenge.uid = ch.ownerUID
		}
		return Message{}, err
	}
	c.syncCookies()
	log.Printf("dy: im send took %v (reloaded=%v)", time.Since(started).Round(time.Millisecond), reloaded)
	sent.Mine, sent.Time = true, now
	return sent, nil
}

func buildSendMessageRequest(ch Chat, seq uint64, clientMsgID string, kind uint64, content []byte, now time.Time, quote *Message) pb {
	conversationType := uint64(1)
	if ch.Group {
		conversationType = 2
	}
	msg := pb(nil).str(1, ch.ID).uint(2, conversationType).uint(3, ch.ShortID).bytes(4, content)
	for _, kv := range [][2]string{
		{"s:mentioned_users", ""}, {"s:client_message_id", clientMsgID}, {"s:stime", strconv.FormatInt(now.UnixMilli(), 10)},
	} {
		msg = msg.bytes(5, pb(nil).str(1, kv[0]).str(2, kv[1]))
	}
	msg = msg.uint(6, kind)
	if ch.Ticket != "" {
		msg = msg.str(7, ch.Ticket)
	}
	msg = msg.str(8, clientMsgID)
	if quote != nil && quote.ServerID != 0 {
		q := quotedFromMessage(ch, *quote)
		refInner, _ := json.Marshal(struct {
			Text          string    `json:"text"`
			AweType       int       `json:"aweType"`
			Type          int       `json:"type"`
			RichTextInfos [0]string `json:"richTextInfos"`
		}{Text: q.Text, AweType: 700})
		hint, _ := json.Marshal(struct {
			RefMsgType    int    `json:"refmsg_type"`
			Content       string `json:"content"`
			RefMsgUID     string `json:"refmsg_uid"`
			RefMsgSecUID  string `json:"refmsg_sec_uid"`
			Nickname      string `json:"nickname"`
			RefMsgContent string `json:"refmsg_content"`
			Version       int    `json:"version"`
			ItemID        string `json:"itemId"`
			SceneType     int    `json:"scene_type"`
		}{
			RefMsgType:    q.Type,
			Content:       q.Text,
			RefMsgUID:     q.Sender.UID,
			RefMsgSecUID:  q.Sender.ID,
			Nickname:      q.Sender.Name,
			RefMsgContent: string(refInner),
			Version:       1,
			SceneType:     2,
		})
		msg = msg.bytes(11, pb(nil).uint(1, quote.ServerID).str(2, string(hint)))
	}
	return imRequest(100, seq, ch.InboxType, msg)
}

var errIMUnconfirmed = errors.New("私信发送结果未确认，请稍后刷新私信确认")

type imSendReply struct {
	HTTP     int
	Body     []byte
	Passport string
	Captcha  string
	Problem  string
}

func (r imSendReply) outcome() error {
	if pe := passportDecision(r.Passport); pe != nil {
		return pe
	}
	switch {
	case r.HTTP == http.StatusUnauthorized:
		return ErrNeedLogin
	case r.Captcha != "":
		return &IMVerifyError{parameters: r.Captcha}
	case r.Problem == "clock":
		return errors.New("请检查系统日期和时间后再发送私信")
	case r.Problem == "identity":
		return errors.New("抖音未能确认设备身份，请在抖音 App 查看验证提示后再试")
	case r.Problem == "page":
		return errors.New("抖音私信页面尚未就绪，请稍后再试")
	case r.HTTP == 0:
		return errIMUnconfirmed
	case r.HTTP != http.StatusOK:
		failure := fmt.Errorf("私信发送失败（HTTP %d）", r.HTTP)
		if bytes.HasPrefix(bytes.TrimSpace(r.Body), []byte("{")) {
			return imSendError(string(r.Body), failure)
		}
		return failure
	}
	return parseSendMessageResponse(r.Body)
}

type imTip struct {
	Tips     string
	Template []struct {
		Key  any
		Name string
	}
	LocaleResources []struct {
		Lang string `json:"lang"`
		Text string `json:"text"`
	} `json:"locale_resources"`
}

func (t imTip) text() string {
	msg := t.Tips
	for _, entry := range t.Template {
		msg = strings.ReplaceAll(msg, "{{"+fmt.Sprint(entry.Key)+"}}", entry.Name)
	}
	if strings.TrimSpace(msg) == "" {
		for _, r := range t.LocaleResources {
			if r.Lang == "zh-Hans" && strings.TrimSpace(r.Text) != "" {
				msg = r.Text
				break
			}
			if msg == "" && strings.TrimSpace(r.Text) != "" {
				msg = r.Text
			}
		}
	}
	return strings.TrimSpace(msg)
}

func imSendError(raw string, fallback error) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	if !strings.HasPrefix(raw, "{") {
		if strings.HasPrefix(raw, "[") || strings.HasPrefix(raw, "<") {
			return errIMUnconfirmed
		}
		return errors.New(raw)
	}
	var check struct {
		Code     *int            `json:"status_code"`
		Msg      json.RawMessage `json:"status_msg"`
		Tips     string          `json:"tips"`
		Decision json.RawMessage `json:"decision_conf"`
		Passport json.RawMessage `json:"identity_verification_decision"`
	}
	if json.Unmarshal([]byte(raw), &check) != nil {
		return errIMUnconfirmed
	}
	if check.Code != nil && *check.Code == 8 {
		return ErrNeedLogin
	}
	if pe := passportDecision(imDecision(check.Passport)); pe != nil {
		return pe
	}
	if decision := imDecision(check.Decision); decision != "" {
		return newIMVerifyError(decision)
	}
	if check.Code != nil && (*check.Code == 0 || *check.Code == 8101 || *check.Code == 7174) {
		return fallback
	}
	var msg string
	var detail struct {
		Content imTip `json:"msg_content"`
	}
	if json.Unmarshal(check.Msg, &msg) != nil {
		_ = json.Unmarshal(check.Msg, &detail)
		msg = detail.Content.text()
	}
	if tip := cmp.Or(strings.TrimSpace(msg), strings.TrimSpace(check.Tips)); tip != "" {
		return errors.New(tip)
	}
	if check.Code == nil {
		return fallback
	}
	switch *check.Code {
	case 8610:
		return errors.New("私信发送受限（8610），请在抖音 App 查看提示或稍后再试")
	case 7400, 8201, 8402:
		return errors.New("请在抖音 App 完成实名认证后再发送私信")
	}
	return fmt.Errorf("私信发送失败（状态码 %d）", *check.Code)
}

func imDecision(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		s = string(raw)
	}
	s = strings.TrimSpace(s)
	switch s {
	case "null", "{}", "[]", "false", "0":
		return ""
	}
	return s
}

// The IM gateway can return JSON instead of protobuf, or put the same
// decision in status_msg or SendMessageResponseBody.check_message (#638).
func parseSendMessageResponse(b []byte) error {
	if len(b) == 0 {
		return errors.New("抖音返回空响应，请稍后刷新私信确认")
	}
	if bytes.HasPrefix(bytes.TrimSpace(b), []byte("{")) {
		return imSendError(string(b), errIMUnconfirmed)
	}
	fs, err := fields(b)
	if err != nil {
		return errIMUnconfirmed
	}
	var status uint64
	var statusMsg string
	var body []byte
	for _, f := range fs {
		switch f.n {
		case 3:
			status = f.v
		case 4:
			statusMsg = string(f.raw)
		case 6:
			body = f.raw
		}
	}
	if status == 8 {
		return ErrNeedLogin
	}
	if status != 0 {
		return imSendError(statusMsg, fmt.Errorf("私信发送失败（状态 %d）", status))
	}
	inner, err := fields(body)
	if err != nil {
		return errIMUnconfirmed
	}
	for _, f := range inner {
		if f.n != 100 {
			continue
		}
		var id, state uint64
		var check string
		info, err := fields(f.raw)
		if err != nil {
			return errIMUnconfirmed
		}
		for _, x := range info {
			switch x.n {
			case 1:
				id = x.v
			case 3:
				state = x.v
			case 6:
				check = string(x.raw)
			}
		}
		var failure error
		switch {
		case state == 4:
			failure = errors.New("这条私信仅自己可见，对方未收到")
		case state != 0:
			failure = fmt.Errorf("私信发送被拒绝（状态 %d）", state)
		case id == 0:
			failure = errIMUnconfirmed
		}
		return imSendError(check, failure)
	}
	return errIMUnconfirmed
}

func last(ch Chat) time.Time {
	if len(ch.Msgs) == 0 {
		return time.Time{}
	}
	return ch.Msgs[len(ch.Msgs)-1].Time
}

// chat decodes a conversation of the inbox: its info (1), whose
// participants (6.1) hold uids (1) and sec_uids (5), and whose group
// groupInfo reads, and its messages (2): the sender's uid (7) and sec_uid
// (14), the content (8), the time in ms (10) and the type (6): 1 Douyin's
// tips, 5 stickers, 7 text, 8 a shared video, 77 a shared 图文 post, 105 a
// shared comment with its video, others shares and cards.
func chat(b []byte, mySecUID string) (Chat, error) {
	var ch Chat
	var myUID uint64
	parts, err := fields(b)
	if err != nil {
		return ch, err
	}
	for _, p := range parts {
		if p.n != 1 {
			continue
		}
		info, err := fields(p.raw)
		if err != nil {
			return ch, err
		}
		if g, ok, allowed, _ := groupInfo(info); ok {
			ch.fileBlocked = !allowed
			ch.Group, ch.Peer = true, User{Name: cmp.Or(g.Name, "群聊"), Avatar: g.Avatar}
		}
		for _, x := range info {
			switch x.n {
			case 1:
				ch.ID = string(x.raw)
			case 2:
				ch.ShortID = x.v
			case 4:
				ch.Ticket = string(x.raw)
			case 6:
				people, _ := fields(x.raw)
				for _, who := range people {
					if who.n != 1 {
						continue
					}
					var uid uint64
					var sec string
					ws, _ := fields(who.raw)
					for _, w := range ws {
						switch w.n {
						case 1:
							uid = w.v
						case 5:
							sec = string(w.raw)
						}
					}
					if sec == mySecUID {
						myUID = uid
					} else if !ch.Group {
						ch.Peer.ID = sec
					}
				}
			case 9:
				ch.InboxType = x.v
			}
		}
	}
	if !ch.Group && ch.Peer.ID == "" && myUID != 0 { // a chat with oneself, as sharing a video to oneself makes
		ch.Peer.ID = mySecUID
	}
	for _, p := range parts {
		if p.n != 2 {
			continue
		}
		m, ok, err := parseIMMessage(p.raw, myUID, mySecUID, ch.Group)
		if err != nil {
			return ch, err
		}
		if ok {
			ch.Msgs = append(ch.Msgs, m)
		}
	}
	return ch, nil
}

func parseIMMessage(raw []byte, myUID uint64, mySecUID string, group bool) (Message, bool, error) {
	ms, err := fields(raw)
	if err != nil {
		return Message{}, false, err
	}
	var m Message
	var kind, from uint64
	var content []byte
	var sender string
	for _, x := range ms {
		switch x.n {
		case 3:
			m.ServerID = x.v
		case 4:
			if m.Time.IsZero() {
				m.Time = time.UnixMicro(int64(x.v))
			}
		case 5:
			m.Order = x.v
		case 6:
			kind = x.v
		case 7:
			from = x.v
		case 8:
			content = x.raw
		case 10:
			m.Time = time.UnixMilli(int64(x.v))
		case 11, 15, 16:
			if q := parseIMQuote(x.raw); q != nil {
				m.Quote = q
			}
		case 14:
			sender = string(x.raw)
		case 17:
			m.IndexV2 = x.v
		}
	}
	var body struct {
		imTip
		Text      string
		ItemID    string `json:"itemId"` // a shared work's
		Title     string `json:"content_title"`
		Cover     addr   `json:"cover_url"`
		Comment   string // a shared comment's, on the work
		Commenter string `json:"comment_user_name"`
		FileName  string `json:"name"`
		AweType   int    `json:"aweType"`
		Name      string `json:"display_name"`
		Width     int    `json:"width"`
		Height    int    `json:"height"`
		URL       struct {
			addr
			URI string `json:"uri"`
		} `json:"url"`
		Animate struct {
			Static addr `json:"static_url"`
		} `json:"animate_url"`
		ResourceURL struct {
			addr
			OriginURLs []string `json:"origin_url_list"`
			LargeURLs  []string `json:"large_url_list"`
			MediumURLs []string `json:"medium_url_list"`
		} `json:"resource_url"`
		DurationMS  int64  `json:"duration"`
		AIAudioText string `json:"ai_audio_text"`
		Description string `json:"description"`
		InlinePic   string `json:"inline_pic"`
		CoverWidth  int    `json:"cover_width"`
		CoverHeight int    `json:"cover_height"`
	}
	json.Unmarshal(content, &body)
	body.Tips = body.imTip.text()
	switch {
	case kind == 1 || body.Tips != "":
		m.Tip, m.Text = true, body.Tips
	case kind == 27:
		m.Text = "[图片]"
		var urls []string
		for _, list := range [][]string{
			body.ResourceURL.OriginURLs,
			body.ResourceURL.LargeURLs,
			body.ResourceURL.MediumURLs,
			body.ResourceURL.URLs,
		} {
			for _, raw := range list {
				u, err := url.Parse(raw)
				if err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") {
					urls = append(urls, raw)
				}
			}
		}
		var data []byte
		if body.InlinePic != "" {
			data, _ = base64.StdEncoding.DecodeString(body.InlinePic)
		}
		if len(data) > 0 || len(urls) > 0 {
			m.Image = &IMImage{Data: data, URLs: urls, Width: body.CoverWidth, Height: body.CoverHeight}
		}
	case kind == 30:
		m.Text = "[视频]"
	case kind == 150:
		m.Text = strings.TrimSpace("[文件] " + body.FileName)
	case kind == 17:
		var urls []string
		for _, raw := range body.ResourceURL.URLs {
			u, err := url.Parse(raw)
			if err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") {
				urls = append(urls, raw)
			}
		}
		dur := time.Duration(body.DurationMS) * time.Millisecond
		if body.DurationMS > 0 {
			m.Text = fmt.Sprintf("[语音 %d\"]", max(1, int((body.DurationMS+500)/1000)))
		} else {
			m.Text = "[语音]"
		}
		m.Voice = &Voice{
			URLs:     urls,
			Duration: dur,
			Text:     strings.TrimSpace(body.AIAudioText),
		}
	case kind == 5 || kind == 51 || body.AweType >= 500 && body.AweType <= 508 || body.AweType == 510:
		m.Text = strings.TrimSpace("[表情] " + body.Name)
		var urls []string
		if body.AweType == 507 {
			urls = append(urls, body.URL.URI) // the interactive emoji's still image
		}
		urls = append(urls, body.URL.URLs...)
		urls = append(urls, body.Animate.Static.URLs...)
		if body.AweType != 507 {
			urls = append(urls, body.URL.URI)
		}
		m.Sticker = &Sticker{Width: max(body.Width, body.URL.W), Height: max(body.Height, body.URL.H)}
		for _, raw := range urls {
			u, err := url.Parse(raw)
			if err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") {
				m.Sticker.URLs = append(m.Sticker.URLs, raw)
			}
		}
	case body.Text != "":
		if kind != 7 && kind != 1 {
			logUnknownIM(m.ServerID, kind, body.AweType, content)
		}
		m.Text = body.Text
	case body.ItemID != "":
		m.Share = Share{ID: body.ItemID, Album: kind == 77, Title: strings.TrimSpace(body.Title), Cover: body.Cover.first(),
			Comment: body.Comment, Commenter: body.Commenter}
		switch {
		case body.Comment != "":
			m.Text = "[评论] " + body.Comment
		case m.Share.Album:
			m.Text = strings.TrimSpace("[图文] " + m.Share.Title)
		default:
			m.Text = strings.TrimSpace("[视频] " + m.Share.Title)
		}
	case body.Description != "":
		m.Text = strings.TrimSpace(body.Description)
	case kind == 40001 || kind == 50002 || kind == 70002:
		// Internal IM control/command messages (e.g., recall / sync signals).
		return Message{}, false, nil
	default:
		logUnknownIM(m.ServerID, kind, body.AweType, content)
		m.Text = "[分享或卡片，请在抖音里查看]"
	}
	if m.Text == "" {
		return Message{}, false, nil
	}
	m.Mine = sender != "" && sender == mySecUID || myUID != 0 && from == myUID
	if group && !m.Mine && !m.Tip {
		m.Sender.ID = sender
	}
	return m, true, nil
}

func parseIMQuote(raw []byte) *Quote {
	fs, err := fields(raw)
	if err != nil {
		return nil
	}
	var sid uint64
	var hint []byte
	for _, f := range fs {
		switch f.n {
		case 1:
			sid = f.v
		case 2:
			hint = f.raw
		}
	}
	if sid == 0 || len(hint) == 0 {
		return nil
	}
	var h struct {
		Type     int    `json:"refmsg_type"`
		Content  string `json:"content"`
		UID      string `json:"refmsg_uid"`
		SecUID   string `json:"refmsg_sec_uid"`
		Nickname string `json:"nickname"`
	}
	if json.Unmarshal(hint, &h) != nil || (h.Content == "" && h.Nickname == "" && h.Type == 0) {
		return nil
	}
	text := strings.TrimSpace(h.Content)
	if text == "" {
		switch h.Type {
		case 27:
			text = "[图片]"
		case 17:
			text = "[语音]"
		case 5:
			text = "[表情]"
		}
	}
	return &Quote{
		ServerID: sid,
		Type:     h.Type,
		Sender:   User{ID: h.SecUID, UID: h.UID, Name: h.Nickname},
		Text:     text,
	}
}

var seenUnknownIM sync.Map

func logUnknownIM(serverID, kind uint64, aweType int, content []byte) {
	if serverID != 0 {
		if _, loaded := seenUnknownIM.LoadOrStore(serverID, struct{}{}); loaded {
			return
		}
	}
	raw := string(content)
	if len(raw) > 1024 {
		raw = raw[:1024] + "..."
	}
	log.Printf("dy: im unknown message kind=%d aweType=%d content=%s", kind, aweType, raw)
}

// names fills in the names and pictures of the chats' peers and of who sent
// a group chat's messages, which the inbox leaves out, as the web page asks
// for them.
func (c *Client) names(chats []Chat) error {
	var ids []string
	for _, ch := range chats {
		ids = append(ids, ch.Peer.ID)
		for _, m := range ch.Msgs {
			ids = append(ids, m.Sender.ID)
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) > 0 && ids[0] == "" {
		ids = ids[1:]
	}
	users, err := c.imUsers(ids)
	name := func(u *User) {
		if got, ok := users[u.ID]; ok {
			u.Name, u.Avatar = got.Nickname, got.Avatar.first()
			u.UID, u.FollowStatus = string(got.UID), got.FollowStatus
		}
	}
	for i := range chats {
		name(&chats[i].Peer)
		for j := range chats[i].Msgs {
			name(&chats[i].Msgs[j].Sender)
		}
	}
	return err
}

// groupInfo reads a conversation's info (ConversationInfoV2) as a group's:
// its short ID (2), its type (3), 2 for a group, whether the user is in it
// (8), and its core info (50), with the name (5), the icon (7) and ext (11),
// whose a:ab_avatar the web page shows before the icon. ok is false for a
// conversation not a group; files require membership without a ban.
// The share panel additionally excludes group type 1021.
func groupInfo(info []field) (g Sharee, ok, files, shareable bool) {
	var icon string
	var member bool
	ext := map[string]string{}
	for _, x := range info {
		switch x.n {
		case 2:
			g.ID = strconv.FormatUint(x.v, 10)
		case 3:
			ok = x.v == 2
		case 8:
			member = x.v != 0
		case 50:
			core, _ := fields(x.raw)
			for _, y := range core {
				switch y.n {
				case 5:
					g.Name = string(y.raw)
				case 7:
					icon = string(y.raw)
				case 11:
					var k, v string
					kv, _ := fields(y.raw)
					for _, z := range kv {
						switch z.n {
						case 1:
							k = string(z.raw)
						case 2:
							v = string(z.raw)
						}
					}
					ext[k] = v
				}
			}
		}
	}
	g.Group, g.Avatar = true, cmp.Or(ext["a:ab_avatar"], icon)
	files = ok && member && ext["a:s_banned"] != "1"
	return g, ok, files, files && ext["a:s_group_type"] != "1021"
}

// imGroups asks for the group chats with the given short IDs
// (GET_CONVERSATION_INFO_LIST_V2, 610), and returns those Douyin's share
// panel lists. A short ID and the type are all it needs.
func (c *Client) imGroups(shortIDs []string) (map[string]Sharee, error) {
	out := map[string]Sharee{}
	if len(shortIDs) == 0 {
		return out, nil
	}
	body := pb(nil)
	for _, id := range shortIDs {
		n, err := strconv.ParseUint(id, 10, 64)
		if err != nil {
			continue
		}
		body = body.bytes(1, pb(nil).uint(2, n).uint(3, 2))
	}
	b, err := c.imCall("/v2/conversation/get_info_list", 610, body)
	if err != nil {
		return out, err
	}
	fs, err := fields(b)
	if err != nil {
		return out, err
	}
	for _, f := range fs {
		if f.n != 1 {
			continue
		}
		info, err := fields(f.raw)
		if err != nil {
			return out, err
		}
		if g, ok, _, shareable := groupInfo(info); ok && shareable && g.Name != "" {
			out[g.ID] = g
		}
	}
	return out, nil
}

// flexID decodes a Douyin numeric ID whether the endpoint returns it as a
// JSON string or number.
type flexID string

func (s *flexID) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || string(b) == "null" {
		*s = ""
		return nil
	}
	if b[0] == '"' {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*s = flexID(v)
		return nil
	}
	*s = flexID(strings.TrimSpace(string(b)))
	return nil
}

// imUser is an account as im/user/info and the share panel's list carry it.
type imUser struct {
	UID          flexID `json:"uid"`
	SecUID       string `json:"sec_uid"`
	Nickname     string
	Avatar       addr `json:"avatar_thumb"`
	FollowStatus int  `json:"follow_status"`
	Blocked      bool `json:"is_block"`
}

func (u imUser) sharee() Sharee {
	return Sharee{ID: u.SecUID, UID: string(u.UID), Name: u.Nickname, Avatar: u.Avatar.first()}
}

// imUsers asks for the accounts with the given sec_uids, 40 at a time as the
// web page does: Douyin answers more than 50 with 参数不合法 and no one, which
// left every chat of a long inbox nameless (#134).
func (c *Client) imUsers(ids []string) (map[string]imUser, error) {
	out := make(map[string]imUser, len(ids))
	for batch := range slices.Chunk(ids, 40) {
		list, _ := json.Marshal(batch)
		var r struct {
			status
			Data []imUser
		}
		if err := c.callJSON("POST", "/aweme/v1/web/im/user/info/", "", "sec_user_ids="+url.QueryEscape(string(list)), &r); err != nil {
			return out, err
		}
		for _, u := range r.Data {
			out[u.SecUID] = u
		}
	}
	return out, nil
}
