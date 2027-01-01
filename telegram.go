package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// telegram sends alerts and receives presses of their buttons. The bot token
// is part of every URL, so errors are scrubbed like the camera's.
type telegram struct {
	base, chat string // base is "https://api.telegram.org/bot<token>"
	hc         *http.Client
}

// button is one inline button under a message: a link, or a press that comes
// back through listen.
type button struct {
	Text string `json:"text"`
	URL  string `json:"url,omitempty"`
	Data string `json:"callback_data,omitempty"`
}

type keyboard struct {
	Rows [][]button `json:"inline_keyboard"`
}

func newTelegram(token, chat string) *telegram {
	return &telegram{"https://api.telegram.org/bot" + token, chat, &http.Client{Timeout: 40 * time.Second}}
}

func (t *telegram) sendText(ctx context.Context, text string, buttons [][]button, silent bool) error {
	msg := map[string]any{"chat_id": t.chat, "text": text, "disable_notification": silent}
	if buttons != nil {
		msg["reply_markup"] = keyboard{buttons}
	}
	return t.call(ctx, "sendMessage", msg, nil)
}

func (t *telegram) sendPhoto(ctx context.Context, caption string, img []byte, buttons [][]button, silent bool) error {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("chat_id", t.chat)
	mw.WriteField("caption", caption)
	mw.WriteField("disable_notification", strconv.FormatBool(silent))
	if buttons != nil {
		markup, _ := json.Marshal(keyboard{buttons})
		mw.WriteField("reply_markup", string(markup))
	}
	part, _ := mw.CreateFormFile("photo", "motion.jpg")
	part.Write(img)
	mw.Close()
	return t.post(ctx, "sendPhoto", mw.FormDataContentType(), &body, nil)
}

// call posts a JSON request and decodes the "result" of the reply.
func (t *telegram) call(ctx context.Context, method string, params, result any) error {
	body, _ := json.Marshal(params)
	return t.post(ctx, method, "application/json", bytes.NewReader(body), result)
}

func (t *telegram) post(ctx context.Context, method, contentType string, body io.Reader, result any) error {
	req, err := http.NewRequestWithContext(ctx, "POST", t.base+"/"+method, body)
	if err != nil {
		return errors.New("bad telegram address")
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := t.hc.Do(req)
	if err != nil {
		return scrub(err)
	}
	defer resp.Body.Close()
	var reply struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
	}
	json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply)
	if !reply.OK {
		return fmt.Errorf("telegram: %s: HTTP %d %s", method, resp.StatusCode, reply.Description)
	}
	if result != nil {
		return json.Unmarshal(reply.Result, result)
	}
	return nil
}

// listen waits for presses of the "Keep recording" button and calls keep with
// the clip's name. It asks Telegram by long polling, an outgoing request, so
// nothing has to be reachable from the internet. Presses from any chat but
// ours are refused.
func (t *telegram) listen(ctx context.Context, keep func(clip string) error) {
	type update struct {
		ID    int64 `json:"update_id"`
		Press *struct {
			ID      string `json:"id"`
			Data    string `json:"data"`
			Message struct {
				ID   int64 `json:"message_id"`
				Chat struct {
					ID int64 `json:"id"`
				} `json:"chat"`
				Markup keyboard `json:"reply_markup"`
			} `json:"message"`
		} `json:"callback_query"`
	}
	offset, failing := int64(0), false
	for ctx.Err() == nil {
		var updates []update
		err := t.call(ctx, "getUpdates", map[string]any{
			"offset": offset, "timeout": 25, "allowed_updates": []string{"callback_query"},
		}, &updates)
		if err != nil {
			if !failing && ctx.Err() == nil {
				log.Printf("telegram: cannot receive button presses, retrying: %v", err)
			}
			failing = true
			select {
			case <-time.After(30 * time.Second):
			case <-ctx.Done():
			}
			continue
		}
		failing = false
		for _, u := range updates {
			offset = u.ID + 1
			p := u.Press
			if p == nil {
				continue
			}
			answer := "Not allowed"
			name, isKeep := strings.CutPrefix(p.Data, "keep:")
			switch {
			case strconv.FormatInt(p.Message.Chat.ID, 10) != t.chat:
			case !isKeep:
				answer = "Already kept"
			default:
				if err := keep(name); err != nil {
					answer = "Not kept: " + err.Error()
					break
				}
				answer = "Kept"
				// Show it on the message: the button becomes a label.
				for _, row := range p.Message.Markup.Rows {
					for i := range row {
						if row[i].Data == p.Data {
							row[i] = button{Text: "Kept", Data: "kept"}
						}
					}
				}
				t.call(ctx, "editMessageReplyMarkup", map[string]any{
					"chat_id": t.chat, "message_id": p.Message.ID, "reply_markup": p.Message.Markup,
				}, nil)
			}
			t.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": p.ID, "text": answer}, nil)
		}
	}
}
