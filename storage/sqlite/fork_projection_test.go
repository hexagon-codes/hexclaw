package sqlite

import (
	"github.com/hexagon-codes/hexclaw/storage"
	"testing"
)

func TestForkPrefixFactsAndIMScope(t *testing.T) {
	s, err := New(t.TempDir() + "/fork.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	if err = s.Init(ctx); err != nil {
		t.Fatal(err)
	}
	from := &storage.Session{ID: "source", UserID: "local", Platform: "dingtalk", InstanceID: "first", ChatID: "private", Status: 1}
	if err = s.CreateSession(ctx, from); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*storage.MessageRecord{
		{ID: "m1", Content: "question", Role: "user", PromptTokens: 4},
		{ID: "m2", Content: "answer", Role: "assistant", ParentID: "m1", CompletionTokens: 7},
		{ID: "m3", Content: "not included", Role: "user", PromptTokens: 10},
	} {
		m.SessionID = from.ID
		if err = s.SaveMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	fork, err := s.ForkSession(ctx, from.ID, "m2", from.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if fork.MessageCount != 2 || fork.TotalPromptTokens != 4 || fork.TotalCompletionTokens != 7 || fork.LastMessagePreview != "answer" {
		t.Fatalf("wrong fork projection: %+v", fork)
	}
	got, err := s.GetSession(ctx, fork.ID)
	if err != nil || got.MessageCount != 2 || got.LastMessagePreview != "answer" {
		t.Fatal(got, err)
	}
	msgs, err := s.ListMessages(ctx, fork.ID, 10, 0)
	if err != nil || len(msgs) != 2 {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.Role == "assistant" && (m.ParentID == "" || m.ParentID == "m1") {
			t.Fatalf("unmapped parent %q", m.ParentID)
		}
	}
	next, err := s.FindSessionByScope(ctx, from.UserID, from.Platform, from.InstanceID, from.ChatID)
	if err != nil || next.ID != from.ID {
		t.Fatal(next, err)
	}
}
