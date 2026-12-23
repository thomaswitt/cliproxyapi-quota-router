package main

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func seedIssueUsage(t *testing.T, s *historyStore, totals map[projectKey]usageTotals) {
	t.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := saveProjectTotals(tx, totals); err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(addUsageSQL)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	for k, v := range totals {
		if err := v.save(stmt, k.bucket, k.provider, k.account, k.model); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestProjectIssueMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	now := time.Now().UTC().Truncate(5 * time.Minute)
	at := now.Unix()
	bucket := historyBucket(now)
	project := func(origin, owner string) projectRegistration {
		id := fmt.Sprintf("%x", sha256.Sum256([]byte("quota-repository:v1\x00"+origin+"/"+owner+"/example")))
		return projectRegistration{ID: id, Name: "example", Owner: owner, Issue: 42, Group: "epic", Parent: 1}
	}
	a, b := project("github.com", "first"), project("github.com", "second")
	other := project("gitlab.com", "first")
	historical := a
	historical.Parent = 2
	key := usageKey{bucket, "claude", "account", "opus"}
	earlier := usageKey{bucket - 1, "claude", "account", "opus"}
	seedIssueUsage(t, s, map[projectKey]usageTotals{
		{key, a}:              {Success: 1, Total: 10},
		{earlier, a}:          {Success: 2, Total: 20},
		{earlier, historical}: {Success: 4, Total: 40},
		{key, b}:              {Success: 8, Total: 80},
		{key, other}:          {Success: 16, Total: 160},
	})
	if _, err := s.db.Exec(`ALTER TABLE project_issues DROP COLUMN state;
		ALTER TABLE project_issues DROP COLUMN parent_state;
		ALTER TABLE project_issues DROP COLUMN state_checked_at;
		INSERT INTO project_issues VALUES
		(?1,42,'First',3,'Current epic',?4),
		(?2,42,'Second',0,'',?4),
		(?3,42,'Invalid origin',0,'',?4),
		(?1,43,'Different issue',0,'',?4)`, a.ID, b.ID, other.ID, at); err != nil {
		t.Fatal(err)
	}
	r := testUsageRouter(path, now)
	r.config.ProjectRegistryDir = t.TempDir()
	r.config.ProjectAliases = map[string]string{a.ID: "Alias"}
	read := func() []map[string]any {
		body := fmt.Appendf(nil, `{"edges":[%d,%d],"projects":true,"model":"opus"}`, at-300, at+300)
		result, err := r.statistics(body, now)
		if err != nil {
			t.Fatal(err)
		}
		report := result.(statisticsReport)
		if len(report.Projects.Rows) != 4 {
			t.Fatal("lost or duplicated usage", report.Projects.Rows)
		}
		var successes, tokens int64
		for _, row := range report.Projects.Rows {
			successes += row["success"].(int64)
			tokens += row["total_tokens"].(int64)
		}
		if successes != 31 || tokens != 310 {
			t.Fatalf("issue metadata changed counts: %d / %d", successes, tokens)
		}
		return report.Projects.Rows
	}
	noMetadata := func(row map[string]any) {
		for _, name := range []string{"github_title", "github_parent", "github_parent_title", "github_checked_at", "github_state", "github_parent_state", "github_parent_checked_at"} {
			if _, ok := row[name]; ok {
				t.Fatalf("unexpected %s in %v", name, row)
			}
		}
	}
	// A paused database retains its titles. Only the writer upgrades it, and
	// existing titles have no known state until the helper refreshes them.
	checkTitles := func() {
		t.Helper()
		for _, row := range read() {
			_, issueState := row["github_state"]
			_, parentState := row["github_parent_state"]
			if issueState || parentState {
				t.Fatal("returned an unmeasured state", row)
			}
			if row["project_id"] == a.ID && (row["github_title"] != "First" ||
				row["github_parent_title"] != "Current epic" || row["github_checked_at"] != at || row["github_parent_checked_at"] != at) {
				t.Fatal(row)
			}
		}
	}
	checkTitles()
	if usageValue(t, s, "SELECT count(*) FROM pragma_table_info('project_issues') WHERE name IN ('state','parent_state')") != 0 {
		t.Fatal("reading added state columns to the legacy cache")
	}
	if err := initHistorySchema(s.db); err != nil {
		t.Fatal(err)
	}
	checkTitles()
	if _, err := s.db.Exec(`UPDATE project_issues SET state=CASE WHEN project_id=? THEN 'UNKNOWN' ELSE 'CLOSED' END,
		parent_state='OPEN', state_checked_at=checked_at`, b.ID); err != nil {
		t.Fatal(err)
	}
	for _, row := range read() {
		switch row["project_id"] {
		case a.ID:
			if row["project"] != "Alias" || row["github_title"] != "First" || row["github_parent"] != int64(3) ||
				row["github_state"] != "CLOSED" || row["github_parent_state"] != "OPEN" ||
				row["github_parent_title"] != "Current epic" || row["github_checked_at"] != at ||
				map[int64]int64{1: 3, 2: 4}[row["parent"].(int64)] != row["success"] {
				t.Fatal(row)
			}
		case b.ID:
			if row["github_title"] != "Second" || row["github_parent"] != int64(0) ||
				row["github_state"] != nil || row["github_parent_state"] != nil ||
				row["github_parent_title"] != "" || row["github_parent_checked_at"] != nil || row["parent"] != int64(1) {
				t.Fatal(row)
			}
		default:
			noMetadata(row)
		}
	}
	if _, err := s.db.Exec("UPDATE project_issues SET state_checked_at=checked_at-1"); err != nil {
		t.Fatal(err)
	}
	checkTitles()
	// A negative result and malformed data both leave ordinary issue links intact.
	for _, change := range []string{"UPDATE project_issues SET title=''", "UPDATE project_issues SET title='Valid', parent=42", "DROP TABLE project_issues"} {
		if _, err := s.db.Exec(change); err != nil {
			t.Fatal(err)
		}
		for _, row := range read() {
			noMetadata(row)
			if row["project_id"] == a.ID && row["github_repo"] != "first/example" {
				t.Fatal("lost verified origin", row)
			}
		}
	}
	if usageValue(t, s, "SELECT count(*) FROM sqlite_schema WHERE name='project_issues'") != 0 {
		t.Fatal("statistics migrated the legacy database")
	}
}

func TestProjectParentUsesLatestVerifiedObservation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	now := time.Now().UTC().Truncate(5 * time.Minute)
	at, bucket := now.Unix(), historyBucket(now)
	project := fmt.Sprintf("%x", sha256.Sum256([]byte("quota-repository:v1\x00github.com/owner/example")))
	child := func(number int64) projectRegistration {
		return projectRegistration{ID: project, Name: "example", Owner: "owner", Issue: number, Group: "epic", Parent: 99}
	}
	key := usageKey{bucket, "claude", "account", "opus"}
	earlier := usageKey{bucket - 10, "claude", "account", "sonnet"}
	seedIssueUsage(t, s, map[projectKey]usageTotals{
		{key, child(42)}:     {Success: 1, Total: 10},
		{key, child(43)}:     {Success: 2, Total: 20},
		{earlier, child(44)}: {Success: 4, Total: 40},
	})
	if _, err := s.db.Exec(`INSERT INTO project_issues(project_id,issue,title,parent,parent_title,checked_at,state,parent_state,state_checked_at)
		VALUES (?1,42,'First',3,'Old epic',?2-500,'CLOSED','OPEN',?2-500),
			(?1,43,'Second',3,'Renamed epic',?2-400,'OPEN','OPEN',?2-400),
			(?1,44,'Earlier',3,'Finished epic',?2-300,'OPEN','CLOSED',?2-300),
			(?1,45,'Legacy',3,'Unverified',?2-200,'OPEN','OPEN',?2-600),
			(?1,46,'Invalid',3,' ',?2-100,'OPEN','OPEN',?2-100),
			(?1,47,'Future',3,'Future',?2+500,'OPEN','OPEN',?2+500),
			('other',48,'Unrelated',3,'Other repository',?2,'OPEN','OPEN',?2)`, project, at); err != nil {
		t.Fatal(err)
	}
	r := testUsageRouter(path, now)
	r.config.ProjectRegistryDir = t.TempDir()
	check := func(title, state string, checked int64) {
		t.Helper()
		body := fmt.Appendf(nil, `{"edges":[%d,%d],"projects":true,"model":"opus"}`, at, at+300)
		result, err := r.statistics(body, now)
		if err != nil {
			t.Fatal(err)
		}
		rows := result.(statisticsReport).Projects.Rows
		if len(rows) != 2 {
			t.Fatal("filter changed", rows)
		}
		for i, row := range rows {
			if row["github_parent"] != int64(3) || row["parent"] != int64(99) || row["github_parent_title"] != title ||
				row["github_parent_state"] != state || row["github_parent_checked_at"] != checked ||
				row["github_checked_at"] != at-500+int64(i)*100 || row["github_state"] != []string{"CLOSED", "OPEN"}[i] ||
				row["success"] != int64(i+1) {
				t.Fatal(row)
			}
		}
	}
	check("Finished epic", "CLOSED", at-300)
	if _, err := s.db.Exec(`INSERT INTO project_issues(project_id,issue,title,parent,parent_title,checked_at,state,parent_state,state_checked_at)
		VALUES (?1,3,'Reopened epic',0,'',?2,'OPEN','',?2)`, project, at); err != nil {
		t.Fatal(err)
	}
	check("Reopened epic", "OPEN", at)
}

func TestProjectIssueTitles(t *testing.T) {
	row := map[string]any{"github_parent": int64(1), "github_parent_title": "Epic", "github_checked_at": int64(123)}
	for _, title := range []string{"", " ", "line\nbreak", string([]byte{0xff}), strings.Repeat("ø", 513)} {
		row["github_title"] = title
		if validIssueMetadata(row, 2) {
			t.Fatalf("accepted invalid title: %q", title)
		}
	}
	row["github_title"] = strings.Repeat("ø", 512)
	if !validIssueMetadata(row, 2) {
		t.Fatal("rejected 512-character title")
	}
	row["github_parent_title"] = ""
	if validIssueMetadata(row, 2) {
		t.Fatal("accepted parent without a title")
	}
}

func TestProjectIssueRetention(t *testing.T) {
	s := testHistoryStore(t, filepath.Join(t.TempDir(), "history.db"))
	now := time.Now().UTC().Truncate(5 * time.Minute)
	first := historyBucket(now.Add(-storeRetention))
	a := projectRegistration{ID: "a", Issue: 42}
	b := projectRegistration{ID: "b", Issue: 42}
	old := usageKey{first - 1, "claude", "example", "opus"}
	keep := usageKey{first, "claude", "another", "sonnet"}
	seedIssueUsage(t, s, map[projectKey]usageTotals{
		{old, a}: {Success: 1}, {old, b}: {Success: 1}, {keep, a}: {Success: 1},
	})
	if _, err := s.db.Exec(`INSERT INTO project_issues(project_id,issue,title,parent,parent_title,checked_at)
		VALUES ('a',42,'First',0,'',?1), ('b',42,'Second',0,'',?1)`, now.Unix()); err != nil {
		t.Fatal(err)
	}
	flush := func(at time.Time) {
		var h usageHistory
		if err := s.saveUsage(h.nextBatch(at, true), at); err != nil {
			t.Fatal(err)
		}
	}
	flush(now)
	if usageValue(t, s, "SELECT count(*) FROM project_issues") != 1 ||
		usageValue(t, s, "SELECT count(*) FROM project_issues WHERE project_id='a'") != 1 {
		t.Fatal("expiry ignored remaining usage or project identity")
	}
	flush(now.Add(5 * time.Minute))
	if usageValue(t, s, "SELECT count(*) FROM project_issues") != 0 {
		t.Fatal("metadata survived the last usage bucket")
	}
}
