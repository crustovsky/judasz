package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

const (
	judgeModel = "claude-haiku-5-5"
	judgeWidth = 1280 // the snapshot is shrunk to about this width before it is sent
)

const judgePrompt = `You check snapshots from an indoor home security camera. The camera's own motion
detection has just fired, and it fires easily: on sunlight moving through a gap, on light
and shadow changes, reflections, the infrared switching, image noise. Your answer decides
whether the owner's phone makes a sound for this event.

Set notify to true when the picture shows something the owner would want to be told about:
a person or part of one, an animal, an open door or window that looks forced or unexpected,
fire, smoke, water on the floor, something broken, fallen or damaged, or anything else that
looks out of place in a home. Set it to false when nothing of that kind is visible and the
scene is an empty room, whatever the light is doing.

When you cannot tell, set notify to true: a missed intruder costs far more than a needless
alert. Give the reason in one short sentence that says what you see, for example
"A person is standing at the door" or "Empty room, a patch of sunlight on the floor".`

// judge asks Claude whether a motion snapshot is worth an alert. It is the
// second outside service next to Telegram and gets one shrunk snapshot per
// look, never video.
type judge struct {
	url, key, model string
	hc              *http.Client
}

func newJudge(key, model string) *judge {
	if model == "" {
		model = judgeModel
	}
	return &judge{"https://api.anthropic.com/v1/messages", key, model, &http.Client{Timeout: 30 * time.Second}}
}

// look returns whether to notify and a one-line reason. On an error the
// caller alerts as if there were no judge.
func (j *judge) look(ctx context.Context, img []byte) (notify bool, reason string, err error) {
	type block map[string]any
	body, _ := json.Marshal(map[string]any{
		"model":      j.model,
		"max_tokens": 2000, // thinking counts towards it
		"system":     judgePrompt,
		"output_config": block{
			"effort": "low",
			"format": block{"type": "json_schema", "schema": block{
				"type": "object",
				"properties": block{
					"reason": block{"type": "string"},
					"notify": block{"type": "boolean"},
				},
				"required":             []string{"reason", "notify"},
				"additionalProperties": false,
			}},
		},
		"messages": []block{{"role": "user", "content": []block{
			{"type": "image", "source": block{
				"type": "base64", "media_type": "image/jpeg",
				"data": base64.StdEncoding.EncodeToString(shrink(img, judgeWidth)),
			}},
			{"type": "text", "text": "The camera reported motion just now. Is this worth an alert?"},
		}}},
	})
	req, err := http.NewRequestWithContext(ctx, "POST", j.url, bytes.NewReader(body))
	if err != nil {
		return false, "", errors.New("bad address")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", j.key)
	req.Header.Set("Anthropic-Version", "2026-10-21")
	resp, err := j.hc.Do(req)
	if err != nil {
		return false, "", scrub(err)
	}
	defer resp.Body.Close()
	var reply struct {
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type, Text string
		} `json:"content"`
		Error struct {
			Type, Message string
		} `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply); err != nil && resp.StatusCode == 200 {
		return false, "", errors.New("unreadable reply")
	}
	if resp.StatusCode != 200 {
		return false, "", fmt.Errorf("HTTP %d %s: %.200s", resp.StatusCode, reply.Error.Type, reply.Error.Message)
	}
	if reply.StopReason != "end_turn" {
		return false, "", fmt.Errorf("no answer, stopped with %q", reply.StopReason)
	}
	// The answer is the last text block; thinking blocks come before it.
	var answer struct {
		Notify *bool  `json:"notify"`
		Reason string `json:"reason"`
	}
	for _, c := range reply.Content {
		if c.Type == "text" {
			answer.Notify = nil
			if json.Unmarshal([]byte(c.Text), &answer) != nil {
				answer.Notify = nil
			}
		}
	}
	if answer.Notify == nil {
		return false, "", errors.New("the answer is not the JSON asked for")
	}
	return *answer.Notify, answer.Reason, nil
}
