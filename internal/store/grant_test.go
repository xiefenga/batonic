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

func TestGrantUpgradeFromVersion17(t *testing.T) {
	for _, tc := range []struct {
		name, setup string
		grants      int
	}{
		{"main", "DROP TABLE repair_offers; DROP TABLE repair_grants;", 0},
		{"grant preview", `DROP TRIGGER reset_revision_status; DROP TABLE revision_status;
 INSERT INTO repair_grants(task_id,version,head,snapshot,round,retired)
 SELECT id,1,'head','snapshot',1,1 FROM tasks;`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, home := t.Context(), t.TempDir()
			s := openStore(t, home)
			task := trackedPR(t, s)
			if _, err := s.db.ExecContext(ctx, tc.setup+" PRAGMA user_version=17;"); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			for _, want := range []int{0, tc.grants, tc.grants} {
				rows, err := ReadStatus(ctx, home, false, 42)
				if err != nil || len(rows) != 1 || rows[0].ID != task.ID || rows[0].Grants != want || rows[0].GrantPending {
					t.Fatal(rows, err)
				}
				s = openStore(t, home)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
