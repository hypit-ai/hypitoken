package upstreambalance

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"

	"github.com/wjsoj/cc-core/auth"
)

// Exhausted recognizes billing rejection fields only, never user text, a bare
// 402/403/429, generic quota/rate errors, or a provider's model capacity error.
func Exhausted(b []byte) bool {
	var obj map[string]json.RawMessage
	if json.Unmarshal(b, &obj) != nil {
		return false
	}
	if r := obj["response"]; r != nil {
		if Exhausted(r) {
			return true
		}
	}
	var e map[string]json.RawMessage
	if json.Unmarshal(obj["error"], &e) != nil {
		e = obj
	}
	for _, k := range []string{"code", "type"} {
		var v string
		_ = json.Unmarshal(e[k], &v)
		switch strings.ToLower(v) {
		case "insufficient_balance", "insufficient_quota", "billing_hard_limit_reached", "credit_balance_exhausted", "balance_not_enough", "quota_exhausted":
			return true
		}
	}
	// Only a real error envelope may supply human-readable billing evidence.
	if obj["error"] == nil {
		return false
	}
	var message string
	_ = json.Unmarshal(e["message"], &message)
	message = strings.ToLower(message)
	for _, x := range []string{"insufficient account balance", "insufficient credit balance", "insufficient balance", "余额不足", "用户剩余额度不足", "账户余额已耗尽", "令牌额度已用尽"} {
		if strings.Contains(message, x) {
			return true
		}
	}
	return false
}

type observer struct {
	whole         []byte
	wholeOverflow bool
	wholeDecided  bool
	io.ReadCloser
	buf      []byte
	overflow bool
	check    func([]byte)
	done     bool
}

func (o *observer) Read(p []byte) (int, error) {
	n, err := o.ReadCloser.Read(p)
	if !o.wholeDecided {
		if first := bytes.TrimSpace(p[:n]); len(first) > 0 {
			o.wholeDecided = true
			if first[0] != '{' {
				o.wholeOverflow = true
				o.whole = nil
			}
		}
	}
	if !o.wholeOverflow {
		if len(o.whole)+n <= 1<<20 {
			o.whole = append(o.whole, p[:n]...)
		} else {
			o.wholeOverflow = true
			o.whole = nil
		}
	}
	for _, ch := range p[:n] {
		if ch == '\n' {
			if !o.overflow {
				o.line()
			}
			o.buf = o.buf[:0]
			o.overflow = false
			continue
		}
		if len(o.buf) < 1<<20 && !o.overflow {
			o.buf = append(o.buf, ch)
		} else {
			o.overflow = true
			o.buf = o.buf[:0]
		}
	}
	if err == io.EOF && !o.done && !o.wholeOverflow && Exhausted(o.whole) {
		o.done = true
		o.check(o.whole)
	}
	if err == io.EOF && !o.overflow {
		o.line()
		o.buf = nil
	}
	return n, err
}
func (o *observer) line() {
	if o.done {
		return
	}
	b := bytes.TrimSpace(o.buf)
	b = bytes.TrimSpace(bytes.TrimPrefix(b, []byte("data:")))
	if Exhausted(b) {
		o.done = true
		o.check(b)
	}
}
func (m *Monitor) Observe(a *auth.Auth, body io.ReadCloser) io.ReadCloser {
	if m == nil || a == nil || a.Kind != auth.KindAPIKey {
		return body
	}
	return &observer{ReadCloser: body, check: func(_ []byte) {
		m.VerifyBillingFailure(a)
	}}
}
