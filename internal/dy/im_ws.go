package dy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const (
	imWSBaseURL       = "wss://frontier-im.douyin.com/ws/v2"
	imWSAccessKey     = "9f01759faef7536279ba97fb9ca6cde5"
	imWSDeviceID      = "88214454208"
	imWSHBInterval    = 10 * time.Second
	imWSMaxPayloadLen = 4 << 20
)

// IMPushEvent is a real-time direct message notification received over the
// Frontier IM WebSocket.
type IMPushEvent struct {
	ConvID      string
	ConvShortID uint64
	Group       bool
	Msg         Message
}

// DecodeIMPushFrame decodes a binary Frontier PushFrame -> Response ->
// ResponseBody(500: NewMessageNotify) -> MessageBody(5).
func DecodeIMPushFrame(frame []byte, myUID uint64, mySecUID string) (IMPushEvent, bool, error) {
	push, err := fields(frame)
	if err != nil {
		return IMPushEvent{}, false, fmt.Errorf("frame(%d %s): %w", len(frame), hexPreview(frame, 32), err)
	}
	payload := protoField(push, 8).raw
	if len(payload) == 0 {
		return IMPushEvent{}, false, nil
	}
	enc := string(protoField(push, 6).raw)
	ptype := string(protoField(push, 7).raw)
	if ptype == "text/json" || bytes.HasPrefix(bytes.TrimSpace(payload), []byte("{")) {
		return IMPushEvent{}, false, nil
	}
	if bytes.HasPrefix(payload, []byte{0x1f, 0x8b}) {
		r, err := gzip.NewReader(bytes.NewReader(payload))
		if err != nil {
			return IMPushEvent{}, false, err
		}
		unzipped, rerr := io.ReadAll(io.LimitReader(r, imWSMaxPayloadLen+1))
		_ = r.Close()
		if rerr != nil {
			return IMPushEvent{}, false, rerr
		}
		if len(unzipped) > imWSMaxPayloadLen {
			return IMPushEvent{}, false, nil
		}
		payload = unzipped
	}

	resp, err := fields(payload)
	if err != nil {
		return IMPushEvent{}, false, fmt.Errorf("payload(type=%q enc=%q len=%d %s): %w", ptype, enc, len(payload), hexPreview(payload, 32), err)
	}
	bodyRaw := protoField(resp, 6).raw
	if len(bodyRaw) == 0 {
		return IMPushEvent{}, false, nil
	}
	body, err := fields(bodyRaw)
	if err != nil {
		return IMPushEvent{}, false, err
	}
	notifyRaw := protoField(body, 500).raw
	if len(notifyRaw) == 0 {
		return IMPushEvent{}, false, nil
	}
	notify, err := fields(notifyRaw)
	if err != nil {
		return IMPushEvent{}, false, err
	}
	msgRaw := protoField(notify, 5).raw
	if len(msgRaw) == 0 {
		return IMPushEvent{}, false, nil
	}

	msgFields, err := fields(msgRaw)
	if err != nil {
		return IMPushEvent{}, false, err
	}
	if protoField(msgFields, 6).v == 50001 {
		return IMPushEvent{}, false, nil
	}
	convID := string(protoField(msgFields, 1).raw)
	if convID == "" {
		convID = string(protoField(notify, 2).raw)
	}
	convType := protoField(msgFields, 2).v
	if convType == 0 {
		convType = protoField(notify, 3).v
	}
	group := convType == 2
	convShortID := protoField(msgFields, 5).v

	m, ok, err := parseIMMessage(msgRaw, myUID, mySecUID, group)
	if err != nil || !ok {
		return IMPushEvent{}, false, err
	}
	return IMPushEvent{
		ConvID:      convID,
		ConvShortID: convShortID,
		Group:       group,
		Msg:         m,
	}, true, nil
}

// WatchIM maintains a Frontier IM WebSocket connection until ctx is canceled,
// invoking onEvent for each incoming message push and onStatus on state changes.
func (c *Client) WatchIM(ctx context.Context, onEvent func(IMPushEvent), onStatus func(connected bool)) {
	backoff := 2 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		err := c.dialAndReadIM(ctx, onEvent, onStatus)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("dy: im ws disconnected: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(30*time.Second, backoff*2)
	}
}

func (c *Client) dialAndReadIM(ctx context.Context, onEvent func(IMPushEvent), onStatus func(connected bool)) error {
	me, err := c.Self()
	if err != nil {
		return err
	}
	myUID, _ := strconv.ParseUint(me.UID, 10, 64)
	wsURL := imWSBaseURL + "?access_key=" + imWSAccessKey + "&fpid=9&aid=6383&device_id=" + imWSDeviceID

	hdr := http.Header{
		"Origin":     {"https://www.douyin.com"},
		"User-Agent": {ua},
	}
	if ck := imSessionCookie(c.requestCookies()); ck != "" {
		hdr.Set("Cookie", ck)
	}

	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		if resp != nil && resp.Body != nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			if len(b) > 0 {
				log.Printf("dy: im ws dial %d: %s", resp.StatusCode, string(b))
			}
		}
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(imWSMaxPayloadLen)

	log.Printf("dy: im ws connected")
	if onStatus != nil {
		onStatus(true)
		defer onStatus(false)
	}

	hbCtx, stopHB := context.WithCancel(ctx)
	defer stopHB()
	go func() {
		t := time.NewTicker(imWSHBInterval)
		defer t.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-t.C:
				wctx, cancel := context.WithTimeout(hbCtx, 5*time.Second)
				_ = conn.Ping(wctx)
				err := conn.Write(wctx, websocket.MessageText, []byte("hi"))
				cancel()
				if err != nil {
					return
				}
			}
		}
	}()

	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		if typ != websocket.MessageBinary {
			continue
		}
		ev, ok, err := DecodeIMPushFrame(data, myUID, me.ID)
		if err != nil {
			log.Printf("dy: im ws decode: %v", err)
			continue
		}
		if ok && onEvent != nil {
			log.Printf("dy: im ws push conv=%s sid=%d", ev.ConvID, ev.Msg.ServerID)
			onEvent(ev)
		}
	}
}

func hexPreview(b []byte, n int) string {
	if len(b) > n {
		b = b[:n]
	}
	return hex.EncodeToString(b)
}

func imSessionCookie(l login) string {
	for _, part := range strings.Split(l.cookie, ";") {
		p := strings.TrimSpace(part)
		if strings.HasPrefix(p, "sessionid=") && len(p) > len("sessionid=") {
			return p
		}
	}
	return l.cookie
}
