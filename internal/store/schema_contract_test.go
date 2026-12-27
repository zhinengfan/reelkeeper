package store

import (
	"reflect"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestRegistryColumns(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	models := map[string]any{
		"title": registry.Title{}, "episode": registry.Episode{},
		"source": registry.Source{}, "artifact": registry.Artifact{},
		"withdrawal": registry.Withdrawal{}, "user_state": registry.UserState{},
		"decision_queue": registry.DecisionQueue{}, "event": registry.Event{},
		"alias": registry.Alias{}, "local_save_intent": registry.LocalSaveIntent{},
		"local_save_exclusion": registry.LocalSaveExclusion{}, "download_job": registry.DownloadJob{},
		"download_delivery": registry.DeliveryStep{},
		"download_attempt":  registry.DownloadAttempt{}, "download_torrent": registry.DownloadTorrent{},
		"download_attempt_episode": registry.DownloadAttemptEpisode{}, "library_ingest": registry.LibraryIngest{},
		"favorite_sync": registry.FavoriteSync{}, "favorite_member": registry.FavoriteMember{},
		"artifact_retention": registry.ArtifactRetention{},
	}
	rows, err := s.db.Query(`SELECT m.name, p.name, p.type, p."notnull" = 0 AND p.pk = 0 FROM sqlite_master m, pragma_table_info(m.name) p
 WHERE m.type='table' AND m.name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	nullable := map[string]bool{}
	columns := map[string]string{}
	for rows.Next() {
		var table, column, kind string
		var optional bool
		if err := rows.Scan(&table, &column, &kind, &optional); err != nil {
			t.Fatal(err)
		}
		nullable[table+"."+column] = optional
		columns[table+"."+column] = kind
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// These counters and the pending-decision index key have no public row fields.
	for name, kind := range map[string]string{
		"correction_stat.pattern": "TEXT", "correction_stat.hits": "INTEGER", "correction_stat.last_hit_at": "INTEGER",
		"decision_queue.dedupe_key":       "TEXT",
		"download_search_detail.event_id": "INTEGER", "download_search_detail.payload": "TEXT",
	} {
		if columns[name] != kind {
			t.Errorf("%s: got %q, want %s", name, columns[name], kind)
		}
		delete(columns, name)
	}
	types := map[reflect.Kind]string{
		reflect.Int: "INTEGER", reflect.Int64: "INTEGER", reflect.Bool: "INTEGER",
		reflect.String: "TEXT", reflect.Float64: "REAL",
	}
	for table, model := range models {
		typ := reflect.TypeOf(model)
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			column := field.Tag.Get("db")
			if column == "-" {
				continue
			}
			name := table + "." + column
			ft := field.Type
			if (ft.Kind() == reflect.Pointer) != nullable[name] {
				t.Errorf("%s: nullable=%t but field is %s", name, nullable[name], ft)
			}
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			kind := types[ft.Kind()]
			switch ft {
			case reflect.TypeOf([]int{}), reflect.TypeOf(registry.FavoritePolicy{}):
				kind = "TEXT" // JSON
			}
			if kind == "" || columns[name] != kind {
				t.Errorf("%s.%s (%s): column %s got %q, want %q", typ, field.Name, ft, name, columns[name], kind)
			}
			delete(columns, name)
		}
	}
	for name := range columns {
		t.Errorf("unmapped SQLite column %s", name)
	}
}
