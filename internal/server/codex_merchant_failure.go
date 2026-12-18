package server

import "strings"

// Match the relay's complete outage diagnostic, not arbitrary validation text
// containing a quoted vendor message. The optional request ID is diagnostic.
func fixedMerchantUnavailable(message string) bool {
	const diagnostic = "固定商家当前不可用。 原因：该商家上游返回了错误，平台未能进一步细分原因。 解决方案：请稍后重试；持续出现请切换固定商家，或带 request_id 联系客服。"
	message = strings.Join(strings.Fields(message), " ")
	if message == diagnostic {
		return true
	}
	const prefix = diagnostic + " request_id: "
	if !strings.HasPrefix(message, prefix) {
		return false
	}
	id := strings.TrimPrefix(message, prefix)
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
