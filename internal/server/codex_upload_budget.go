package server

import (
	"context"
	"fmt"
	"net/http/httptrace"
	"sync"
	"time"
)

// Large histories may spend most of the old first-output budget in request
// transmission. Reserve a bounded allowance at 256 KiB/s, without changing
// ordinary requests. This is wire size, not token count or model output.
func codexUploadAllowance(bodyBytes int) time.Duration {
	if bodyBytes <= 4<<20 {
		return 0
	}
	seconds := (int64(bodyBytes) + (256 << 10) - 1) / (256 << 10)
	if seconds > 180 {
		seconds = 180
	}
	return time.Duration(seconds) * time.Second
}

func codexDispatchBudget(bodyBytes int) time.Duration {
	// Keep the original response/failover budget plus room for two uploads.
	return 120*time.Second + 2*codexUploadAllowance(bodyBytes)
}

// WroteRequest is a successful transport write, not a response or commitment.
// A fast upload returns the unused allowance. Transport retries cannot reset
// this clock repeatedly, and neither upload nor silent response waits are
// unbounded. Parent cancellation always wins.
func codexUploadAttemptContext(parent context.Context, responseBudget, allowance time.Duration) (context.Context, func(), func()) {
	if allowance <= 0 {
		return apiKeyAttemptContext(parent, responseBudget)
	}
	ctx, cancel := context.WithCancelCause(parent)
	var mu sync.Mutex
	var timer *time.Timer
	var generation uint64
	stopped, wrote := false, false
	hardEnd := time.Now().Add(responseBudget + allowance)
	arm := func(wait time.Duration, phase string) {
		generation++
		g := generation
		if timer != nil {
			timer.Stop()
		}
		timer = time.AfterFunc(wait, func() {
			mu.Lock()
			defer mu.Unlock()
			if stopped || generation != g {
				return
			}
			stopped = true
			cancel(fmt.Errorf("API-key upstream %s exceeded bounded budget", phase))
		})
	}
	arm(time.Until(hardEnd), "upload/first output")
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if stopped || wrote {
				return
			}
			wrote = true
			arm(min(responseBudget, time.Until(hardEnd)), "produced no output after upload")
		},
	})
	commit := func() {
		mu.Lock()
		defer mu.Unlock()
		stopped = true
		timer.Stop()
	}
	finish := func() { commit(); cancel(context.Canceled) }
	return ctx, commit, finish
}
