package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/store"
)

const inventoryFixture = `
INSERT INTO title(tmdb_id,media_type,name_zh,name_en,year,origin,state,updated_at) VALUES
(10,'tv','同名','Other',2020,'KR','Finished',20),
(20,'tv','同名','Seasons',2021,'CN','Watching',30),
(30,'movie','电影',NULL,NULL,NULL,'Matched',NULL),
(40,'tv','空剧',NULL,NULL,NULL,'Discovered',40);
INSERT INTO user_state(tmdb_id,favorited,watched_to) VALUES(20,1,2);
INSERT INTO episode(tmdb_id,season,episode,air_date,state) VALUES
(10,1,1,NULL,'materialized'),(10,1,2,NULL,'materialized'),
(20,1,1,'20000101','sourced'),(20,1,2,'20000101','materialized'),
(20,1,3,'20250230','missing'),(20,1,4,'29990101','discovered'),
(20,1,5,NULL,'missing'),(20,2,1,NULL,'sourced');
INSERT INTO artifact(tmdb_id,season,episode,kind) VALUES
(20,1,1,'strm'),(20,1,1,'mp4'),(30,NULL,NULL,'mp4'),(40,1,1,'strm');
INSERT INTO withdrawal(tmdb_id,scope,season,episode,created_at,updated_at,restored_at) VALUES
(10,'title',NULL,NULL,1,1,NULL),(10,'episode',1,1,2,2,NULL),
(20,'episode',1,3,3,4,4),(20,'episode',1,5,5,5,NULL);
`

func inventoryDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(inventoryFixture); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLibraryInventory(t *testing.T) {
	dir := inventoryDir(t)
	run := func(args ...string) string {
		t.Helper()
		out, stderr, err := runRoot(t, append([]string{"--config", dir}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, stderr)
		}
		return out
	}
	if out := run("library", "show", "--title", "20", "--episodes"); strings.Count(out, "air=unknown") != 3 {
		t.Fatal(out)
	}
	list := func(args ...string) inventoryReport {
		t.Helper()
		var r inventoryReport
		out := run(append([]string{"library", "list", "--json"}, args...)...)
		if err := json.Unmarshal([]byte(out), &r); err != nil || r.Version != 1 || r.Rows == nil || r.Total != len(r.Rows) {
			t.Fatal(out, err)
		}
		return r
	}
	all := list()
	if all.Total != 4 || all.Summary.Artifacts != (artifactCounts{4, 2, 2}) || all.Summary.WithArtifacts != 2 || all.Rows[3].Ranges["with_artifacts"] != "S01E01" || all.Summary.Missing != 3 || all.Summary.Unaired != 1 || all.Summary.Anomalies != 3 || all.Summary.Withdrawals != (withdrawalCounts{3, 1, 2}) || all.Rows[2].Tracking != "not_applicable" || all.Rows[3].Tracking != "untracked" {
		t.Fatalf("%+v", all)
	}
	if all.Summary.MissingTitles != 1 || all.Summary.UntrackedTitles != 1 || all.Rows[0].Anomalies != 0 || all.Rows[3].Episodes != 0 || all.Rows[3].Ranges["episode_missing"] != "S01E01" {
		t.Fatalf("撤下或缺行判断错误 %+v", all)
	}
	text := run("library", "list")
	for _, want := range []string{"partial        6    1    3", "untracked=1 missing_titles=1", "episode_missing=S01E01"} {
		if !strings.Contains(text, want) {
			t.Errorf("未找到 %q: %s", want, text)
		}
	}
	r := list("--type", "tv", "--origin", "kr,CN", "--state", "Watching", "--state", "finished", "--favorited", "--missing", "--exclude-withdrawn")
	if r.Summary.UntrackedTitles != 0 || r.Summary.MissingTitles != 1 || r.Total != 1 || r.Rows[0].TMDBID != 20 || r.Rows[0].Ranges["missing"] != "S01E02-E03,S02E01" || r.Summary.Artifacts.Total != 2 || r.Summary.Withdrawals.Episodes != 1 {
		t.Fatalf("%+v", r)
	}
	if list("--season", "2").Summary.Missing != 1 || list("--withdrawn").Total != 2 || list("--sort", "missing").Rows[0].TMDBID != 20 || list("--sort", "updated").Rows[0].TMDBID != 40 || list("--origin", "US").Total != 0 {
		t.Fatal("筛选或排序错误")
	}
	var d inventoryDetail
	out := run("library", "show", "--title", "seasons", "--history", "--json", "--season", "1")
	if err := json.Unmarshal([]byte(out), &d); err != nil || len(d.Episodes) != 5 || len(d.Active) != 1 || d.History == nil || len(*d.History) != 2 || inventoryValue((*d.History)[0].RestoredAt) != 4 || d.Episodes[0].Anomaly != "artifact_without_materialized" || d.Episodes[1].Anomaly != "materialized_without_artifact" || !d.Episodes[2].AirDateUnknown || d.Episodes[2].Availability != "missing" || d.Episodes[3].Availability != "unaired" || !d.Episodes[4].EpisodeWithdrawn {
		t.Fatal(out, err)
	}
	if strings.Contains(run("library", "show", "--title", "10", "--json"), "history") || !strings.Contains(run("library", "show", "--title", "电影"), "not_applicable") || !strings.Contains(run("library", "show", "--title", "20", "--history"), "restored_at="+time.Unix(4, 0).Format(time.RFC3339)) || !strings.Contains(run("library", "list"), "S01E02-E03,S02E01") {
		t.Fatal("历史或文本输出错误")
	}
	t.Setenv("FNTV_BASE", "")
	t.Setenv("FNTV_TOKEN", "")
	t.Setenv("FLYNIU_TOKEN", "")
	t.Setenv("RK_SOURCES", "")
	var status statusReport
	out = run("status", "--json")
	if err := json.Unmarshal([]byte(out), &status); err != nil || status.Withdrawals != all.Summary.Withdrawals || status.Artifacts != all.Summary.Artifacts {
		t.Fatal(out, err)
	}
}

func TestLibraryInventoryRefusals(t *testing.T) {
	dir := inventoryDir(t)
	for _, args := range []string{"show", "show --title 同名", "show --title Sea", "show --title 0", "show --title -1", "show --title 30 --season 2", "list --season 0", "list --withdrawn --exclude-withdrawn", "list --type film", "list --state bad", "list --sort bad"} {
		if _, _, err := runRoot(t, append([]string{"--config", dir, "library"}, strings.Fields(args)...)...); err == nil {
			t.Error(args)
		}
	}
	empty := t.TempDir()
	if _, _, err := runRoot(t, "--config", empty, "library", "list"); err == nil {
		t.Fatal("缺库应报错")
	}
	if entries, err := os.ReadDir(empty); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}

func TestInventoryRestoredAndMissingEpisodeRows(t *testing.T) {
	dir := inventoryDir(t)
	db, err := sql.Open("sqlite", filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, step := range []struct{ scope, want string }{
		{"title", "S01E02"}, {"episode", "S01E01-E02"},
	} {
		if _, err := db.Exec("UPDATE withdrawal SET restored_at=10 WHERE tmdb_id=10 AND scope=?", step.scope); err != nil {
			t.Fatal(err)
		}
		out, _, err := runRoot(t, "--config", dir, "library", "show", "--title", "10", "--json")
		var d inventoryDetail
		if err != nil || json.Unmarshal([]byte(out), &d) != nil || d.Title.Ranges["anomalies"] != step.want || d.Title.Ranges["missing"] != step.want {
			t.Fatal(out, err)
		}
	}
	if _, err := db.Exec("INSERT INTO artifact(tmdb_id,season,episode,kind) VALUES(10,1,3,'strm'),(10,1,3,'mp4')"); err != nil {
		t.Fatal(err)
	}
	out, _, err := runRoot(t, "--config", dir, "library", "show", "--title", "10", "--json")
	var d inventoryDetail
	if err != nil || json.Unmarshal([]byte(out), &d) != nil || len(d.Episodes) != 2 || d.Title.Episodes != 2 || d.Title.Missing != 2 || d.Title.Anomalies != 3 || d.Title.Ranges["episode_missing"] != "S01E03" || d.Title.Ranges["anomalies"] != "S01E01-E03" {
		t.Fatal(out, err)
	}
}

func TestInventoryPartial(t *testing.T) {
	dir := inventoryDir(t)
	db, err := sql.Open("sqlite", filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`
 INSERT INTO title(tmdb_id,media_type,state,updated_at) VALUES(5,'tv','Watching',100);
 INSERT INTO episode(tmdb_id,season,episode,air_date) VALUES
 (5,1,1,NULL),(5,1,2,'29990101'),(5,1,3,NULL),(5,2,1,NULL),(5,1,4,NULL),(5,1,5,NULL);
 INSERT INTO artifact(tmdb_id,season,episode,kind) VALUES
 (5,1,2,'mp4'),(5,1,3,'strm'),(5,1,9,'mp4'),(5,2,1,'strm');
 INSERT INTO withdrawal(tmdb_id,scope,season,episode,created_at,updated_at) VALUES (5,'episode',1,3,1,1);`)
	if err != nil {
		t.Fatal(err)
	}
	list := func(args ...string) inventoryReport {
		t.Helper()
		out, stderr, err := runRoot(t, append([]string{"--config", dir, "library", "list", "--json"}, args...)...)
		var r inventoryReport
		if err != nil || json.Unmarshal([]byte(out), &r) != nil {
			t.Fatal(err, stderr, out)
		}
		return r
	}
	r := list("--season", "1", "--missing")
	if r.Total != 2 || r.Summary.PartialTitles != 1 || r.Summary.EmptyTitles != 1 || r.Rows[0].TMDBID != 20 || r.Rows[0].EligibleWithArtifacts != 1 || r.Rows[1].TMDBID != 5 || r.Rows[1].EligibleWithArtifacts != 0 || r.Rows[1].Missing != 3 {
		t.Fatal(r)
	}
	for _, order := range []string{"tmdb", "missing", "updated"} {
		if list("--season", "1", "--missing", "--sort", order).Rows[0].TMDBID != 5 {
			t.Fatal(order)
		}
	}
	for _, args := range [][]string{{"--partial"}, {"--partial", "--missing"}} {
		r = list(append(args, "--season", "1")...)
		if r.Total != 1 || r.Rows[0].TMDBID != 20 || r.Summary.PartialTitles != 1 || r.Summary.EmptyTitles != 0 || r.Summary.MissingTitles != 1 {
			t.Fatal(r)
		}
	}
	if list("--partial").Total != 2 || list("--partial", "--season", "2").Total != 0 {
		t.Fatal("跨季判断错误")
	}
}

func TestInventoryLongHistory(t *testing.T) {
	dir := inventoryDir(t)
	path := filepath.Join(dir, "registry.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`
 WITH RECURSIVE n(i) AS (VALUES(6) UNION ALL SELECT i+1 FROM n WHERE i<556)
 INSERT INTO episode(tmdb_id,season,episode) SELECT 20,1,i FROM n;
 INSERT INTO withdrawal(tmdb_id,scope,season,episode,created_at,updated_at) VALUES(20,'episode',1,3,6,6);`); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	before := read()
	show := func(flags ...string) string {
		t.Helper()
		out, stderr, err := runRoot(t, append([]string{"--config", dir, "library", "show", "--title", "20", "--history"}, flags...)...)
		if err != nil {
			t.Fatal(err, stderr)
		}
		return out
	}
	folded := show()
	for _, want := range []string{"artifact_without_materialized=S01E01", "materialized_without_artifact=S01E02", "Active 2", "History 3", "restored_at=" + time.Unix(4, 0).Format(time.RFC3339), "S01 episodes=556", "S02 episodes=1", "--episodes"} {
		if !strings.Contains(folded, want) {
			t.Fatal(folded)
		}
	}
	if strings.Contains(folded, "air=") || strings.Index(folded, "History") > strings.Index(folded, "S01 episodes=") {
		t.Fatal(folded)
	}
	expanded := show("--episodes")
	if strings.Count(expanded, "air=") != 557 || strings.Index(expanded, "History") > strings.Index(expanded, "air=") {
		t.Fatal("明细数量或顺序错误")
	}
	var d inventoryDetail
	if err = json.Unmarshal([]byte(show("--json")), &d); err != nil || len(d.Episodes) != 557 || d.History == nil || len(*d.History) != 3 || (*d.History)[2].CreatedAt != 6 {
		t.Fatal("JSON 明细或历史错误", err)
	}
	if read() != before {
		t.Fatal("盘点改写了登记库")
	}
}

func TestInventoryFilters(t *testing.T) {
	dir := inventoryDir(t)
	run := func(args string) string {
		t.Helper()
		out, stderr, err := runRoot(t, append([]string{"--config", dir, "library"}, strings.Fields(args)...)...)
		if err != nil {
			t.Fatal(err, stderr)
		}
		return out
	}
	var report inventoryReport
	if err := json.Unmarshal([]byte(run("list --search 同 --sort updated --limit 1 --json")), &report); err != nil || report.Total != 2 || len(report.Rows) != 1 || report.Rows[0].TMDBID != 20 || report.Summary.Episodes != 8 {
		t.Fatal(report, err)
	}
	if !strings.Contains(run("list --search EAS --empty --season 2"), "empty        ") {
		t.Fatal("expected empty second season")
	}
	for _, cmd := range []string{"list --search Other", "show --title 10"} {
		fields := strings.Fields(strings.Split(run(cmd), "\n")[1])
		if fields[2] != "withdrawn" || fields[5] != "-" {
			t.Fatal(fields)
		}
	}
	for flags, want := range map[string]string{"--range 1-1": "11 21", "--only anomaly": "11 12", "--only missing --limit 2": "12 13", "--only withdrawn": "15", "--only registered": "11", "--only unaired": "14", "--range 7-8": ""} {
		var d inventoryDetail
		if err := json.Unmarshal([]byte(run("show --title 20 --history --json --episodes "+flags)), &d); err != nil || d.Episodes == nil || d.Title.Episodes != 6 || d.Title.Missing != 3 || d.History == nil || len(*d.History) != 2 {
			t.Fatal(d, err)
		}
		var got []string
		for _, e := range d.Episodes {
			got = append(got, fmt.Sprintf("%d%d", e.Season, e.Episode))
		}
		if strings.Join(got, " ") != want {
			t.Fatal(flags, got)
		}
	}
	for _, args := range []string{"list --limit 0", "list --search=", "list --partial --empty", "show --title 20 --only missing", "show --title 20 --episodes --only unknown", "show --title 20 --episodes --range 2-1", "show --title 20 --episodes --range 0-3", "show --title 20 --episodes --range 1-2-3", "show --title 20 --episodes --limit -1"} {
		if _, _, err := runRoot(t, append([]string{"--config", dir, "library"}, strings.Fields(args)...)...); err == nil {
			t.Fatal(args)
		}
	}
}

func TestInventoryHumanHistoryAndSummary(t *testing.T) {
	dir := inventoryDir(t)
	run := func(args ...string) string {
		t.Helper()
		out, stderr, err := runRoot(t, append([]string{"--config", dir, "library"}, args...)...)
		if err != nil {
			t.Fatal(err, stderr)
		}
		return out
	}
	history := run("show", "--title", "20", "--history")
	if strings.Count(history, "#4 active") != 1 || strings.Count(history, "#3 restored") != 1 || strings.Index(history, "#4") > strings.Index(history, "#3") || !strings.Contains(history, "missing=2 (S01E02-E03)") {
		t.Fatal(history)
	}
	if active := run("show", "--title", "20"); strings.Contains(active, "#3") || strings.Count(active, "#4 active") != 1 {
		t.Fatal(active)
	}
	if whole := run("show", "--title", "10"); !strings.Contains(whole, "missing=- ") || strings.Contains(whole, "missing=0") {
		t.Fatal(whole)
	}
	if list := run("list", "--withdrawn", "--limit", "1"); !strings.Contains(list, "shown=1 titles=2 withdrawn_titles=1 withdrawn_episodes=2") || strings.Contains(list, "with_artifacts=") {
		t.Fatal(list)
	}
	if list := run("list", "--missing"); !strings.Contains(list, "missing=3 partial=1 empty=0") {
		t.Fatal(list)
	}
	for _, flag := range []string{"-v", "--verbose"} {
		if list := run("list", flag, "--limit", "1"); !strings.Contains(list, "shown=1 titles=4") || !strings.Contains(list, "with_artifacts=2") {
			t.Fatal(list)
		}
	}
}
