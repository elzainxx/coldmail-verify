package config

import (
	"strings"
	"testing"
	"time"
)

// ADR-0025: TM_CANCEL_SWEEP_BUDGET_MS, the time one cancel call (and one maintenance pass) may keep sweeping a cancelled job's unclaimed rows before it answers
// with what is left. Default 8000, accepted 100..30000. The property: the budget must stay below the caller's per-attempt timeout (15000 ms), or the answer
// arrives after the caller stopped listening, and 0 or a negative number would make a call that answers before it has swept what it could; a number beyond the
// ceiling means nothing; so the loader refuses all of them rather than start a control plane whose cancel is only theoretically bounded.

func loadCancelBudget(v string) (Config, error) {
	return Load(func(k string) string {
		if k == "TM_CANCEL_SWEEP_BUDGET_MS" {
			return v
		}
		return ""
	})
}

func TestCancelSweepBudget_Default(t *testing.T) {
	c := Defaults()
	if c.Dials.CancelSweepBudgetMS != 8000 || c.CancelSweepBudget() != 8*time.Second {
		t.Errorf("default = %d ms (%s), want 8000 ms (8s): below the platform's 15 s per-attempt timeout", c.Dials.CancelSweepBudgetMS, c.CancelSweepBudget())
	}
	if err := c.Validate(); err != nil {
		t.Errorf("defaults must validate: %v", err)
	}
	loaded, err := loadCancelBudget("")
	if err != nil || loaded.Dials.CancelSweepBudgetMS != 8000 {
		t.Errorf("an unset TM_CANCEL_SWEEP_BUDGET_MS must load as 8000, got %d (err %v)", loaded.Dials.CancelSweepBudgetMS, err)
	}
}

func TestCancelSweepBudget_LoadsFromEnv(t *testing.T) {
	c, err := loadCancelBudget("2500")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Dials.CancelSweepBudgetMS != 2500 || c.CancelSweepBudget() != 2500*time.Millisecond {
		t.Errorf("env not applied: %d ms (%s)", c.Dials.CancelSweepBudgetMS, c.CancelSweepBudget())
	}
}

func TestCancelSweepBudget_RejectsWhatCannotBoundACall(t *testing.T) {
	for _, v := range []string{"0", "-1", "99", "30001", "600000", "abc", "8.5", " ", "8s"} {
		_, err := loadCancelBudget(v)
		if err == nil {
			t.Errorf("TM_CANCEL_SWEEP_BUDGET_MS=%q must be rejected at startup", v)
		} else if !strings.Contains(err.Error(), "config:") || !strings.Contains(err.Error(), "TM_CANCEL_SWEEP_BUDGET_MS") {
			t.Errorf("TM_CANCEL_SWEEP_BUDGET_MS=%q: unexpected error shape: %v", v, err)
		}
	}
	// A Config built any other way (a test, a future file source) cannot carry them past Validate either.
	for _, n := range []int{0, -5, 99, 30001} {
		c := Defaults()
		c.Dials.CancelSweepBudgetMS = n
		if err := c.Validate(); err == nil {
			t.Errorf("Validate must reject cancel_sweep_budget_ms=%d", n)
		}
	}
	// CONTROL: the boundary values ARE accepted, so the rejections above are about the value, not the key.
	for _, ok := range []string{"100", "8000", "14000", "30000"} {
		if _, err := loadCancelBudget(ok); err != nil {
			t.Errorf("TM_CANCEL_SWEEP_BUDGET_MS=%s must be accepted: %v", ok, err)
		}
	}
}
