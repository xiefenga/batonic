package store

import "testing"

func TestGrantRequiresConfirmedExit(t *testing.T) {
	s := openStore(t, t.TempDir())
	task := trackedPR(t, s)
	task = mustTask(t)(s.OfferRepair(t.Context(), task, "snapshot", "failed"))
	if task.RepairOffer != "" || task.Reason != "repair_limit" {
		t.Fatal(task)
	}
	if _, err := s.GrantRepair(t.Context(), task, "snapshot"); err == nil {
		t.Fatal("unconfirmed writer exit")
	}
}
