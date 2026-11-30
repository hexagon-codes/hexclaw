package adapter

import (
	"regexp"
	"strings"
)

// 声明发送人将在哪里通知进展，整句须完整匹配，避免吞掉同条消息中的新要求。
var progressNotice = regexp.MustCompile(`^(?:(?:重要|后续|最新)?(?:进展|进度)(?:和|及|与)?(?:完成汇总|完成情况|结果汇总)?|完成汇总|完成情况)(?:我会|我们会|将会|会|将)(?:通过这里|通过本对话|在这里|在本会话|在本对话)(?:通知|同步|告知)(?:你|您)?$`)

// ChatReceipt 返回整条消息是否为回执、发送人是否同时明确声明后续通知。
func ChatReceipt(text string) (receipt, notification bool) {
	text = strings.TrimSpace(text)
	if len(text) > 512 || strings.ContainsAny(text, "?？") {
		return false, false
	}
	clauses := strings.FieldsFunc(text, func(r rune) bool {
		return strings.ContainsRune("，,。.!！；;\r\n", r)
	})
	for _, part := range clauses {
		switch clause := strings.ToLower(strings.TrimSpace(part)); clause {
		case "收到", "已收到", "收到了", "好的", "好", "明白", "明白了", "知道了", "谢谢", "多谢", "ok", "okay", "noted", "got it", "thank you", "thanks":
			receipt = true
		default:
			if !progressNotice.MatchString(clause) {
				return false, false
			}
			notification = true
		}
	}
	return receipt || notification, notification
}
