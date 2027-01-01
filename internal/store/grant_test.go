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

func TestGrantUpgradeAndReopen(t *testing.T) {
	for _, name := range []string{"main27", "ownership28", "grant preview"} {
		preview := name == "grant preview"
		t.Run(name, func(t *testing.T) {
			ctx, home := t.Context(), t.TempDir()
			s := openStore(t, home)
			task := trackedPR(t, s)
			setup := `INSERT INTO task_messages(id,run_id,version,binding,state)
 SELECT 'receipt',id,1,'binding','delivered' FROM runs LIMIT 1;
 INSERT INTO task_merge_consent(task_id,revision,enabled,pull_request,target,method)
 SELECT id,3,0,0,'','' FROM tasks;
 DROP TABLE paused_grant_runs; DROP TABLE repair_offers; DROP TABLE repair_grants;
`
			switch name {
			case "main27":
				setup += "DROP TABLE run_owners; DROP TABLE daemon_starts; PRAGMA user_version=27;"
			case "ownership28":
				setup += `INSERT INTO run_owners(run_id,writer,tree,target,activity)
 SELECT id,writer,'tree',baseline_sha,12345 FROM runs;
 INSERT INTO daemon_starts(writer,started,stopped) SELECT writer,100,200 FROM runs;
 PRAGMA user_version=28;`
			}
			if preview {
				setup = `INSERT INTO repair_grants(task_id,version,head,snapshot,round)
 SELECT id,version,head_sha,'pending-snapshot',repair_rounds+1 FROM tasks;
 INSERT INTO paused_grant_runs SELECT id FROM runs;
 DROP TABLE review_inputs; DROP TABLE target_syncs;
 PRAGMA user_version=22;`
				task.Grant = "pending-snapshot"
			}
			if _, err := s.db.ExecContext(ctx, setup); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			for pass := 0; pass < 3; pass++ {
				want := GrantStatus{}
				if preview && pass > 0 {
					want = GrantStatus{Grants: 1, GrantPending: true}
				}
				rows, err := ReadStatus(ctx, home, false, task.Issue)
				if err != nil || len(rows) != 1 || rows[0].GrantStatus != want || rows[0].Version != task.Version {
					t.Fatal(pass, rows, err)
				}
				history, err := ReadHistory(ctx, home, task.Issue, 10)
				if err != nil || len(history) != 1 || history[0].GrantStatus != want || history[0].ID != task.RunID {
					t.Fatal(pass, history, err)
				}
				if name == "ownership28" && (rows[0].LastActivity != 12345 || history[0].LastActivity != 12345) {
					t.Fatal("lost activity", rows, history)
				}
				s = openStore(t, home)
				if name == "ownership28" {
					var count int
					err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM run_owners o JOIN runs r ON r.id=o.run_id AND r.writer=o.writer
 JOIN daemon_starts d ON d.writer=o.writer WHERE r.id=? AND o.tree='tree' AND o.target=r.baseline_sha AND d.started=100 AND d.stopped=200`, task.RunID).Scan(&count)
					if err != nil || count != 1 {
						t.Fatal(count, err)
					}
				}
				checkTask(t, s, task)
				var version, fk, paused int
				var integrity string
				err = s.db.QueryRowContext(ctx, `SELECT (SELECT user_version FROM pragma_user_version),
 (SELECT count(*) FROM pragma_foreign_key_check),(SELECT integrity_check FROM pragma_integrity_check),
 (SELECT count(*) FROM paused_grant_runs WHERE run_id=?)`, task.RunID).Scan(&version, &fk, &integrity, &paused)
				if err != nil || version != currentSchemaVersion || fk != 0 || integrity != "ok" || (paused == 1) != preview {
					t.Fatal(version, fk, integrity, paused, err)
				}
				if !preview {
					consent, rev, err := s.AutoMergeConsent(ctx, task)
					if err != nil || !consent.Off || rev != 3 {
						t.Fatal(consent, rev, err)
					}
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
