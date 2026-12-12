package engine

import (
	"testing"

	"github.com/hexagon-codes/hexclaw/adapter"
	"github.com/hexagon-codes/hexclaw/session"
	"github.com/hexagon-codes/hexclaw/storage"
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

func TestChatStatusFollowsOnlyPairedLocalTurns(t *testing.T) {
	ctx := adapter.WithPlatformInstanceIdentity(t.Context(), "physical", "dingtalk")
	calls := 0
	e := newDegradeEngine(t, &degradeProvider{name: "test", fn: func(int) (string, error) {
		calls++
		return "new provider result", nil
	}})
	message := func(id, text, quote string) *adapter.Message {
		return &adapter.Message{
			ID: id, Content: text, ReplyTo: quote, Platform: adapter.PlatformDingtalk, InstanceID: "test-instance",
			UserID: "owner", ChatID: "owner", Metadata: map[string]string{
				"conversation_type": "1", "request_id": storage.IMRequestIDForEvent("dingtalk", "physical", id),
			},
		}
	}
	first := message("original", "请完成这项任务", "")
	sess, err := e.sessions.GetOrCreate(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.sessions.SaveUserMessage(ctx, sess.ID, first); err != nil {
		t.Fatal(err)
	}
	saveReply := func(msg *adapter.Message, text, localTurn string) {
		t.Helper()
		id := canonicalAssistantMessageID(msg)
		wire := adapter.NewRuntimeWire(id, adapter.ReasoningDisclosure{Visibility: adapter.ReasoningNotExposed})
		wire.Decorate(&adapter.ReplyChunk{Content: text, Done: true})
		snapshot := wire.Snapshot()
		if _, err := e.sessions.SaveAssistantReply(ctx, sess.ID, text, session.AssistantMeta{
			LocalTurn: localTurn, RequestID: messageRequestID(msg), MessageID: id,
			RuntimeEvents: snapshot.RuntimeEvents, LastSequence: snapshot.LastSequence,
		}); err != nil {
			t.Fatal(err)
		}
	}
	saveReply(first, "saved answer", "")
	const completed = "上一条请求的回复已完成，可在本会话中查看。"
	const unknown = "暂时查不到这条请求的终态。你可以引用想查询的那条消息。"
	check := func(msg *adapter.Message, want string) {
		t.Helper()
		reply, err := e.Process(ctx, msg)
		if err != nil || reply == nil || reply.Content != want || calls != 0 {
			t.Fatalf("%s: status reply=%v provider calls=%d err=%v", msg.ID, reply, calls, err)
		}
	}
	check(message("quoted", "上个请求怎么样了？", first.ID), completed)
	check(message("next", "刚才的请求完成了吗？", ""), completed)
	check(message("receipt", "收到", ""), "收到。")
	check(message("after-receipt", "处理好了吗？", ""), completed)
	check(message("quoted-short", "处理好了吗？", first.ID), completed)
	other := message("different-session", "处理好了吗？", first.ID)
	other.ChatID, other.UserID = "other", "other"
	check(other, unknown)
	pending := message("pending", "请处理新图片", "")
	if err := e.sessions.SaveUserMessage(ctx, sess.ID, pending); err != nil {
		t.Fatal(err)
	}
	check(message("pending-status", "处理好了吗？", ""), unknown)
	check(message("pending-reference", "处理好了吗？", pending.ID), unknown)
	check(message("earlier", "处理好了吗？", first.ID), completed)
	check(message("still-pending", "处理好了吗？", ""), unknown)
	saveReply(pending, "second answer", "")
	check(message("now-complete", "处理好了吗？", ""), completed)
	// 本地回复与相邻用户消息不属于同一请求时，不能把这条真实提问一起跳过。
	newer := message("newer", "请核对另一份结果", "")
	if err := e.sessions.SaveUserMessage(ctx, sess.ID, newer); err != nil {
		t.Fatal(err)
	}
	saveReply(message("orphan", "收到", ""), "收到。", "receipt")
	check(message("mismatched", "处理好了吗？", ""), unknown)
	if _, err := e.Process(ctx, message("new-task", "处理好了吗？请再检查下一题", "")); err != nil || calls != 1 {
		t.Fatalf("new request intercepted: provider calls=%d err=%v", calls, err)
	}
}
