package session

import (
	"github.com/hexagon-codes/hexclaw/adapter"
	"testing"
)

func TestTransientTurnNeverReusesOrPersistsUserConversation(t *testing.T) {
	m, s := newTestManager(t)
	msg := &adapter.Message{UserID: "reader", Platform: adapter.PlatformAPI, Content: "normal"}
	normal, err := m.GetOrCreate(t.Context(), msg)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.SaveUserMessage(t.Context(), normal.ID, msg); err != nil {
		t.Fatal(err)
	}
	ctx := WithTransientTurn(t.Context())
	msg.SessionID = normal.ID
	work, err := m.GetOrCreate(ctx, msg)
	if err != nil || work.ID == normal.ID || work.UserID != normal.UserID {
		t.Fatal(work, err)
	}
	if prev, err := m.BuildContext(ctx, normal.ID); err != nil || len(prev) != 0 {
		t.Fatal(prev, err)
	}
	if err = m.SaveUserMessage(ctx, work.ID, msg); err != nil {
		t.Fatal(err)
	}
	if _, err = m.SaveAssistantReply(ctx, work.ID, "private", AssistantMeta{}); err != nil {
		t.Fatal(err)
	}
	if sessions, err := s.ListSessions(ctx, msg.UserID, 10, 0); err != nil || len(sessions) != 1 || sessions[0].MessageCount != 1 {
		t.Fatal(sessions, err)
	}
}
