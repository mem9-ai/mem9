// Package chainlock coordinates node replacement with Space revocation.
package chainlock

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/qiffang/mnemos/server/internal/domain"
)

// Tenants checks the live rows in the same transaction as the node writes.
// Revoke updates the same rows before detaching nodes. A credential lookup
// alone is insufficient because settlement still needs revoked mappings.
func Tenants(ctx context.Context, tx *sql.Tx, nodes []domain.SpaceChainNode, query string) error {
	ids := make([]string, len(nodes))
	for i, node := range nodes {
		ids[i] = node.TenantID
	}
	slices.Sort(ids)
	for _, id := range ids {
		var active int
		err := tx.QueryRowContext(ctx, query, id).Scan(&active)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock Space Chain tenant: %w", err)
		}
	}
	return nil
}
