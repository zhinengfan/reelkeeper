package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// Insert through a second SQLite connection between the report's two reads.
type decisionPageReader struct {
	dsn          string
	beforeSecond func() error
}

func (r decisionPageReader) Driver() driver.Driver { return registrySQLiteDriver }

func (r decisionPageReader) Connect(context.Context) (driver.Conn, error) {
	conn, err := openSQLiteConnection(r.dsn)
	if err != nil {
		return nil, err
	}
	return &decisionPageConn{sqliteConnection: conn, beforeSecond: r.beforeSecond}, nil
}

type decisionPageConn struct {
	sqliteConnection
	beforeSecond func() error
	reads        int
}

func (c *decisionPageConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.reads++
	if c.reads == 2 {
		if err := c.beforeSecond(); err != nil {
			return nil, err
		}
	}
	return c.sqliteConnection.QueryContext(ctx, query, args)
}

func TestPendingDecisionPageUsesOneSnapshot(t *testing.T) {
	ctx := context.Background()
	writer := openEpisodeStore(t)
	push := func() error {
		_, err := writer.PushDecision(ctx, registry.KindNoMatch, nil)
		return err
	}
	if err := push(); err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(decisionPageReader{dsn: dataSourceName(writer.path), beforeSecond: push})
	defer db.Close()
	reader := &Store{db: db}
	summary, items, err := reader.PendingDecisionPage(ctx, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(summary) != 1 || summary[0].Pending != 1 || len(items) != 1 {
		t.Fatalf("summary = %+v, page length = %d, want the original row only", summary, len(items))
	}
	latest, err := writer.PullDecisions(ctx, "", 0)
	if err != nil || len(latest) != 2 {
		t.Fatalf("latest page has %d rows, error = %v, want both committed rows", len(latest), err)
	}
}
