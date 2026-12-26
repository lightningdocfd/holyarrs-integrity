package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"time"
)

const hookBase = "/api/v1/plugin-hooks/"

type hookJob struct {
	ID      string          `json:"id"`
	Op      string          `json:"op"`
	Payload json.RawMessage `json:"payload"`
}

// poll long-polls a hook until stopped; jobs run aside so polling never pauses.
func (h host) poll(ctx context.Context, hook string, handle func(hookJob)) {
	wait := time.Second
	for ctx.Err() == nil {
		status, body, err := h.do(ctx, 40*time.Second, http.MethodGet, hookBase+hook, nil)
		var j hookJob
		if err == nil && status != http.StatusNoContent {
			err = json.Unmarshal(body, &j)
		}
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("%s: %v", hook, err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
			wait = min(2*wait, time.Minute) // under the 90 s HolyArrs allows between polls
			continue
		}
		wait = time.Second
		if status != http.StatusNoContent {
			go handle(j)
		}
	}
}

// reply answers a job with data, or with an error when why is not empty.
func (h host) reply(ctx context.Context, hook, job string, data any, why string) {
	msg := map[string]any{"job": job, "data": data}
	if why != "" {
		msg = map[string]any{"job": job, "error": why}
	}
	if err := h.send(ctx, 8*time.Second, http.MethodPost, hookBase+hook, msg); err != nil {
		log.Printf("%s answer: %v", hook, err)
	}
}
