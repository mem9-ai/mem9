package handler

import (
	"database/sql"
	"fmt"
	"testing"
)

func TestForgetTenantDBDropsCachedServices(t *testing.T) {
	db, other := new(sql.DB), new(sql.DB)
	srv := &Server{}
	kept := tenantSvcKey(fmt.Sprintf("tenant-a-%p", other))
	for _, key := range []tenantSvcKey{tenantSvcKey(fmt.Sprintf("tenant-a-%p", db)), tenantSvcKey(fmt.Sprintf("db-%p", db)), kept} {
		srv.svcCache.Store(key, resolvedSvc{})
	}

	srv.ForgetTenantDB("tenant-a", db)
	srv.svcCache.Range(func(key, _ any) bool {
		if key != kept {
			t.Errorf("%v is still cached", key)
		}
		return true
	})
	if _, ok := srv.svcCache.Load(kept); !ok {
		t.Error("services of another handle were dropped")
	}
}
