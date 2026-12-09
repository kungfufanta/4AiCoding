package agent

import (
	"context"
	"testing"
	"time"

	"github.com/tastyeffectco/sandboxd/portal/internal/db"
	"github.com/tastyeffectco/sandboxd/portal/internal/llm"
	"github.com/tastyeffectco/sandboxd/portal/internal/llm/llmtest"
)

// probedToollessSource resolves every run to a connection whose model
// list says supports_tools=false (the admin's probe result).
type probedToollessSource struct{ c *llm.Client }

func (s probedToollessSource) Client(_ context.Context, run Run) (LLMChoice, error) {
	c := *s.c
	c.Model = run.Model
	return LLMChoice{Client: &c, ToolsKnown: true, SupportsTools: false}, nil
}

// TestRunFailsFastOnProbedToollessModel — a connection whose model
// list carries supports_tools=false (the streamed probe stored it,
// issue #110) cannot run the agent: the run fails with llm_error and
// the chat note says so in Vietnamese, instead of starting a run that
// silently answers text without doing anything. Nothing reaches the
// provider.
func TestRunFailsFastOnProbedToollessModel(t *testing.T) {
	handle := setupDB(t)
	st := NewStore(handle.Pool)
	orgID, userID, sandboxID := seedOrg(t, st, "toolless")

	fake := llmtest.NewServer(
		llmtest.Scenario{Chunks: []any{llmtest.TextChunk("must never be called")}})
	defer fake.Close()
	client := &llm.Client{BaseURL: fake.URL, APIKey: "k", Model: "glm-4.6", Flavor: "webhub"}

	w, _ := newWorker(t, st, probedToollessSource{client}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	w.Start(ctx)
	defer func() { cancel(); w.Shutdown(0); w.Wait() }()

	var chatID string
	if err := db.WithOrg(db.WithUserID(ctx, userID), st.Pool, orgID, func(tx db.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO chat_conversations (org_id, user_id, title)
			VALUES ($1::uuid, $2::uuid, 'toolless probe')
			RETURNING id::text`, orgID, userID).Scan(&chatID)
	}); err != nil {
		t.Fatal(err)
	}

	run, _, err := st.CreateRun(db.WithUserID(ctx, userID), CreateIn{
		OrgID: orgID, SandboxID: sandboxID, ConversationID: chatID,
		CreatedByUser: userID, Prompt: "xây trang landing",
		Model: "glm-4.6", MaxSteps: 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	fin := waitForStatus(t, st, orgID, run.ID, 10*time.Second)
	if fin.Status != StatusFailed || fin.ErrorCode != ErrLLM {
		t.Fatalf("status = %s/%s, want failed/llm_error", fin.Status, fin.ErrorCode)
	}

	var summaries []string
	if err := db.WithOrg(db.WithUserID(ctx, userID), st.Pool, orgID, func(tx db.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT content FROM chat_messages WHERE agent_run_id = $1::uuid`, run.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				return err
			}
			summaries = append(summaries, c)
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0] != noToolSupportVN {
		t.Fatalf("chat notes = %v, want [%s]", summaries, noToolSupportVN)
	}

	if len(fake.Requests) != 0 {
		t.Fatalf("provider got %d requests, want 0 (fail fast)", len(fake.Requests))
	}
}
