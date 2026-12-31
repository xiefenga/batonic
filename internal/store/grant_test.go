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

func TestGrantUpgrades(t *testing.T) {
	const noMessages = "DROP TRIGGER expire_run_messages; DROP TRIGGER expire_task_messages; DROP TABLE task_messages;"
	const noGrants = "DROP TABLE paused_grant_runs; DROP TABLE repair_offers; DROP TABLE repair_grants;"
	const noRequests = "DROP TRIGGER retire_request; DROP TABLE retry_requests;"
	const grant = `INSERT INTO repair_grants(task_id,version,head,snapshot,round,retired)
 SELECT id,1,'head','snapshot',1,1 FROM tasks;`
	for _, tc := range []struct {
		name, setup string
		grants      int
	}{
		{"online retry", noGrants + `INSERT INTO retry_requests SELECT id,version,'verify',3 FROM tasks;
 INSERT INTO read_retries(project_id, issue, task_id, version, head, stage, reason, attempt, due, budget, provider_until)
 SELECT project_id,issue,id,version,head_sha,'revision','rate_limit',1,500,3,450 FROM tasks;
 PRAGMA user_version=20;`, 0},
		{"grant preview with messages", noRequests + grant + "PRAGMA user_version=20;", 1},
		{"revision status", noMessages + noGrants + "PRAGMA user_version=17;", 0},
		{"messages", noGrants + `INSERT INTO task_messages(id,run_id,version,binding,state)
 SELECT 'receipt',id,1,'binding','delivered' FROM runs LIMIT 1; PRAGMA user_version=18;`, 0},
		{"grant preview 17", noMessages + grant + "DROP TRIGGER reset_revision_status; DROP TABLE revision_status; PRAGMA user_version=17;", 1},
		{"grant preview 18", noMessages + grant + "PRAGMA user_version=18;", 1},
		{"grant preview 19", noMessages + grant + "PRAGMA user_version=19;", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, home := t.Context(), t.TempDir()
			s := openStore(t, home)
			task := trackedPR(t, s)
			if _, err := s.db.ExecContext(ctx, tc.setup); err != nil {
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
				if tc.name == "online retry" {
					got, err := s.Task(ctx, task.ProjectID, task.Issue)
					if err != nil || got.RetryStep != "verify" || got.RetryLimit != 3 {
						t.Fatal(got, err)
					}
					saved, err := s.ReadRetry(ctx, Retry{ProjectID: task.ProjectID, Issue: task.Issue, TaskID: task.ID, Version: task.Version, Head: task.HeadSHA})
					if err != nil || saved.ProviderUntil != 450 || saved.Due.UnixNano() != 500 || saved.Stage != "revision" || saved.Attempt != 1 {
						t.Fatal(saved, err)
					}
				}
				if tc.name == "messages" {
					var state string
					if err := s.db.QueryRowContext(ctx, "SELECT state FROM task_messages WHERE id='receipt'").Scan(&state); err != nil || state != "delivered" {
						t.Fatal(state, err)
					}
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
