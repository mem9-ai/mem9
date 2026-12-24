package logsafe

import "testing"

func TestClusterIDForTenant(t *testing.T) {
	const (
		numericID = "10006636"
		uuidID    = "3f0c2a52-6d0b-4a55-9c53-0f3a3d1b7e11"
	)
	tests := []struct {
		name      string
		clusterID string
		tenantID  string
		want      string
	}{
		{"numeric cluster separate from tenant", numericID, uuidID, numericID},
		{"numeric cluster used as tenant", numericID, numericID, TenantID(numericID)},
		{"uuid cluster used as tenant", uuidID, uuidID, TenantID(uuidID)},
		{"uuid cluster without tenant", uuidID, "", TenantID(uuidID)},
		{"default label", "default", uuidID, "default"},
		{"empty", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClusterIDForTenant(tt.clusterID, tt.tenantID); got != tt.want {
				t.Fatalf("ClusterIDForTenant() = %q, want %q", got, tt.want)
			}
		})
	}
}
