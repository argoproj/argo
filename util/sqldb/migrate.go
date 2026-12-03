package sqldb

import (
	"context"
	"fmt"

	"github.com/upper/db/v4"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

type Change interface {
	Apply(ctx context.Context, session db.Session) error
}

// TypedChanges holds database-specific alternatives for a single migration step.
type TypedChanges map[DBType]Change

// TypedChange wraps a TypedChanges with a resolved DBType so it can be applied.
type TypedChange struct {
	DBType  DBType
	Changes TypedChanges
}

func (tc TypedChange) Apply(ctx context.Context, session db.Session) error {
	if change, ok := tc.Changes[tc.DBType]; ok {
		return change.Apply(ctx, session)
	}
	return nil
}

func ByType(dbType DBType, changes TypedChanges) Change {
	return TypedChange{DBType: dbType, Changes: changes}
}

func Migrate(ctx context.Context, session db.Session, dbType DBType, versionTableName string, changes []Change) error {
	ctx, logger := logging.RequireLoggerFromContext(ctx).WithField("dbType", dbType).InContext(ctx)
	logger.Info(ctx, "Migrating database schema")
	session = session.WithContext(ctx)

	{
		// poor mans SQL migration
		_, err := session.SQL().Exec(fmt.Sprintf("create table if not exists %s(schema_version int not null, primary key(schema_version))", versionTableName))
		if err != nil {
			return err
		}

		// Ensure the schema_history table has a primary key, creating it if necessary
		// This logic is implemented separately from regular migrations to improve compatibility with databases running in strict or HA modes
		dbIdentifierColumn := "table_schema"
		if dbType == Postgres {
			dbIdentifierColumn = "table_catalog"
		}

		// QueryRow.Scan closes the cursor before another statement needs the pool connection.
		row, err := session.SQL().QueryRow(
			fmt.Sprintf("select count(*) from information_schema.table_constraints where constraint_type = 'PRIMARY KEY' and table_name = '%s' and %s = ?",
				versionTableName, dbIdentifierColumn),
			session.Name())
		if err != nil {
			return err
		}
		var primaryKeys int
		if err = row.Scan(&primaryKeys); err != nil {
			return err
		}
		if primaryKeys == 0 {
			_, alterErr := session.SQL().Exec(fmt.Sprintf("alter table %s add primary key(schema_version)", versionTableName))
			if alterErr != nil {
				return alterErr
			}
		}

		row, err = session.SQL().QueryRow(fmt.Sprintf("select count(*) from %s", versionTableName))
		if err != nil {
			return err
		}
		var versions int
		if err = row.Scan(&versions); err != nil {
			return err
		}
		if versions == 0 {
			_, err := session.SQL().Exec(fmt.Sprintf("insert into %s values(-1)", versionTableName))
			if err != nil {
				return err
			}
		}
	}

	// try and make changes idempotent, as it is possible for the change to apply, but the archive update to fail
	// and therefore try and apply again next try
	for changeSchemaVersion, change := range changes {
		err := applyChange(ctx, session, changeSchemaVersion, versionTableName, change)
		if err != nil {
			return err
		}
	}

	return nil
}

func applyChange(ctx context.Context, session db.Session, changeSchemaVersion int, versionTableName string, c Change) error {
	// https://upper.io/blog/2020/08/29/whats-new-on-upper-v4/#transactions-enclosed-by-functions
	logger := logging.RequireLoggerFromContext(ctx)
	logger.WithField("change", c).Info(ctx, "apply change")
	err := session.Tx(func(tx db.Session) error {
		rs, err := tx.SQL().Exec(fmt.Sprintf("update %s set schema_version = ? where schema_version = ?", versionTableName), changeSchemaVersion, changeSchemaVersion-1)
		if err != nil {
			logger.WithFields(logging.Fields{"err": err, "change": c}).Error(ctx, "Error applying database change")
			return err
		}
		rowsAffected, err := rs.RowsAffected()
		if err != nil {
			logger.WithError(err).WithField("change", c).Error(ctx, "Rows affected problem")
			return err
		}
		if rowsAffected == 1 {
			logger.WithFields(logging.Fields{"changeSchemaVersion": changeSchemaVersion, "change": c}).Info(ctx, "applying database change")
			if c != nil {
				err := c.Apply(ctx, tx)
				if err != nil {
					return err
				}
			}
		}
		logger.WithFields(logging.Fields{"change": c, "rowsaffected": rowsAffected}).Info(ctx, "done")
		return nil
	})
	return err
}
