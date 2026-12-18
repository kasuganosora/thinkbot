package workflow

import (
	"testing"
	"time"

	"github.com/kasuganosora/thinkbot/config"
)

func TestReviewTimeoutUsesEngineConfig(t *testing.T) {
	s := &Scheduler{}
	if got := s.reviewTimeout(); got != 30*time.Minute {
		t.Fatalf("default review timeout=%s, want 30m", got)
	}
	s.ec.ReviewTimeout = 45 * time.Minute
	if got := s.reviewTimeout(); got != 45*time.Minute {
		t.Fatalf("configured review timeout=%s, want 45m", got)
	}
}

func TestEngineConfigMapsReviewTimeout(t *testing.T) {
	wc := config.DefaultWorkflowConfig()
	if wc.ReviewTimeoutMS != 1800000 {
		t.Fatalf("default review timeout ms=%d, want 1800000", wc.ReviewTimeoutMS)
	}
	wc.ReviewTimeoutMS = 1200000
	ec := engineConfigFromWorkflowConfig(wc, nil)
	if ec.ReviewTimeout != 20*time.Minute {
		t.Fatalf("engine review timeout=%s, want 20m", ec.ReviewTimeout)
	}
	store := config.NewStore(nil)
	store.SetTemporary(config.KeyWorkflowReviewTimeoutMS, "900000")
	got := config.NewBuilder(store, nil).GetWorkflowConfig()
	if got.ReviewTimeoutMS != 900000 {
		t.Fatalf("stored review timeout=%d, want 900000", got.ReviewTimeoutMS)
	}
}
