package workflow

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestRecoverExcludingBots_RecoversEmptyBotIDAndSkipsOnlineAndOfflineOwners(t *testing.T) {
	repo := NewRepository(nil, zap.NewNop().Sugar())
	m := NewManager(repo, nil, nil, nil, EngineConfig{ScheduleInterval: 5 * time.Millisecond}, zap.NewNop().Sugar(), nil)
	t.Cleanup(m.Close)

	save := func(id, botID string) {
		wf := NewWorkflow(id, "req", []*DAGNode{{ID: "n1", Name: "step", Status: NodePending}})
		wf.BotID = botID
		wf.Status = WorkflowInterrupted
		if err := repo.Save(wf); err != nil {
			t.Fatal(err)
		}
	}
	save("wf-empty", "")
	save("wf-online", "bot-online")
	save("wf-offline", "bot-stopped")

	res, err := m.RecoverExcludingBots(context.Background(), map[string]bool{"bot-online": true})
	if err != nil {
		t.Fatal(err)
	}

	gotEmpty, _ := repo.Get("wf-empty")
	gotOnline, _ := repo.Get("wf-online")
	gotOffline, _ := repo.Get("wf-offline")

	if gotOnline.Status != WorkflowInterrupted {
		t.Errorf("online bot workflow status=%s, want interrupted (must not be recovered by fallback)", gotOnline.Status)
	}
	if gotOffline.Status != WorkflowInterrupted {
		t.Errorf("offline bot workflow status=%s, want interrupted (must not resume on another bot engine)", gotOffline.Status)
	}
	if gotEmpty.Status == WorkflowInterrupted {
		t.Errorf("empty BotID workflow stayed interrupted; fallback recovery should pick it up (result=%+v)", res)
	}
}
