//go:build !windows

package sqldb_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/config"
	sqldbtest "github.com/argoproj/argo-workflows/v4/test/util/sqldb"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/sqldb"
)

func TestMigrateWithSingleConnection(t *testing.T) {
	backends := map[string]func(context.Context, *testing.T) config.DBConfig{"Postgres": sqldbtest.Postgres}
	for name, variant := range sqldb.MySQLVariants {
		backends[name] = func(ctx context.Context, t *testing.T) config.DBConfig {
			return sqldbtest.MySQL(ctx, t, variant)
		}
	}
	for name, setup := range backends {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			cfg := setup(ctx, t)
			cfg.ConnectionPool = &config.ConnectionPool{MaxOpenConns: 1, MaxIdleConns: 1}
			sp, err := sqldb.NewSessionProxy(ctx, sqldb.SessionProxyConfig{DBConfig: cfg, Username: sqldbtest.Username, Password: sqldbtest.Password})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sp.Close()) })
			assert.Equal(t, 1, sp.Session(ctx).MaxOpenConns())

			for _, state := range []string{"fresh", "legacy"} {
				t.Run(state, func(t *testing.T) {
					history := "single_connection_" + state
					data := history + "_data"
					if state == "legacy" {
						// Old history tables may contain a version but lack a primary key.
						_, err := sp.Session(ctx).SQL().Exec("create table " + history + " (schema_version int not null)")
						require.NoError(t, err)
						_, err = sp.Session(ctx).SQL().Exec("insert into " + history + " values(-1)")
						require.NoError(t, err)
					}
					changes := []sqldb.Change{sqldb.AnsiSQLChange("create table " + data + " (id int not null)")}
					for range 2 {
						migrationCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
						err := sqldb.Migrate(migrationCtx, sp.Session(migrationCtx), sp.DBType(), history, changes)
						cancel()
						require.NoError(t, err, "initial and repeated migration must release cursors before borrowing another connection")
					}
					row, err := sp.Session(ctx).SQL().QueryRow("select schema_version from " + history)
					require.NoError(t, err)
					var version int
					require.NoError(t, row.Scan(&version))
					assert.Equal(t, 0, version)
					exists, err := sp.Session(ctx).Collection(data).Exists()
					require.NoError(t, err)
					assert.True(t, exists, "the migration must actually create the data table")
				})
			}
		})
	}
}
