package engine

import (
	"testing"

	"github.com/hexagon-codes/hexclaw/adapter"
	"github.com/hexagon-codes/hexclaw/session"
)

func TestChatReceiptAdmissionAndReplay(t *testing.T) {
	const notice = "OK，已收到。重要进展和完成汇总会通过这里通知。"
	for _, mode := range []string{"sync", "stream"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			e := newDegradeEngine(t, &degradeProvider{name: "test", fn: func(int) (string, error) {
				calls++
				return "answer from provider", nil
			}})
			msg := kbQueryMsg("receipt")
			msg.Content, msg.SessionID = notice, "receipt-session"
			msg.Metadata = map[string]string{"request_id": "receipt"}
			process := func() string {
				t.Helper()
				if mode == "sync" {
					reply, err := e.Process(t.Context(), msg)
					if err != nil || reply == nil || !reply.ReceiptOnly {
						t.Fatalf("receipt=%+v err=%v", reply, err)
					}
					return reply.Content
				}
				ch, err := e.ProcessStream(t.Context(), msg)
				if err != nil {
					t.Fatal(err)
				}
				s, err := drainStream(t, ch)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			if first, replay := process(), process(); first == "" || first != replay || calls != 0 {
				t.Fatalf("first=%q replay=%q calls=%d", first, replay, calls)
			}
			if n, err := e.store.CountMessages(t.Context(), msg.SessionID); err != nil || n != 2 {
				t.Fatalf("messages=%d err=%v", n, err)
			}
			for _, text := range []string{"收到，帮我查天气", "收到吗？", "继续评审", "那上一个呢？"} {
				msg.Content = text
				if reply, err := e.handleLocalChatTurn(t.Context(), msg); err != nil || reply != nil {
					t.Fatalf("intercepted %q: %v %v", text, reply, err)
				}
			}
			if _, err := e.sessions.SaveAssistantReply(t.Context(), msg.SessionID, "是否从明天起每天早上创建定时任务？", session.AssistantMeta{}); err != nil {
				t.Fatal(err)
			}
			msg.Content = "好的"
			if reply, err := e.handleLocalChatTurn(t.Context(), msg); err != nil || reply != nil {
				t.Fatalf("pending clarification intercepted: %v %v", reply, err)
			}
			msg.Content = notice
			msg.Attachments = []adapter.Attachment{{Type: "image"}}
			if reply, err := e.handleLocalChatTurn(t.Context(), msg); err != nil || reply != nil {
				t.Fatal("image entered receipt path")
			}
		})
	}
}
