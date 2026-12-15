package semantic

import (
	"database/sql"
	"errors"
	"fmt"
)

func joinStoreCleanupError(err error, operation string, cleanup func() error) error {
	if cleanupErr := cleanup(); cleanupErr != nil {
		return errors.Join(err, fmt.Errorf("%s: %w", operation, cleanupErr))
	}
	return err
}

func joinRollbackError(err error, rollback func() error) error {
	if rollbackErr := rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
		return errors.Join(err, fmt.Errorf("failed to rollback transaction: %w", rollbackErr))
	}
	return err
}
