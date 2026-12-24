package tenantmerge

import (
	"context"
	"database/sql"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/bengobox/subscription-service/internal/ent"
)

// txDriver runs ent on a database/sql transaction the handler owns, so ent writes and billing's
// raw-SQL ledger writes land in one commit. Its own Tx is a no-op: the handler commits or rolls
// back the *sql.Tx itself.
type txDriver struct{ entsql.Conn }

func (txDriver) Dialect() string { return dialect.Postgres }

func (txDriver) Close() error { return nil }

func (d txDriver) Tx(context.Context) (dialect.Tx, error) { return dialect.NopTx(d), nil }

// entTx is an *ent.Tx whose statements run on tx. Committing it does nothing; commit tx.
func entTx(ctx context.Context, tx *sql.Tx) (*ent.Tx, error) {
	return ent.NewClient(ent.Driver(txDriver{entsql.Conn{ExecQuerier: tx}})).Tx(ctx)
}
