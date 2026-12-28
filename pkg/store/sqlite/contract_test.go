package sqlite

import (
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/store/storetest"
)

func TestStore_ContractSuite_TS04(t *testing.T) {
	newSQLite := func(t *testing.T) storetest.StoreBundle {
		t.Helper()
		st, err := Open(filepath.Join(t.TempDir(), "contract.db"))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := st.Migrate(); err != nil {
			_ = st.Close()
			t.Fatalf("Migrate: %v", err)
		}
		return storetest.StoreBundle{
			Graph:      st.Graph(),
			Vector:     st.Vector(),
			Governance: st.Governance(),
			Ontology:   st.Ontology(),
			Close:      st.Close,
		}
	}
	storetest.RunContractSuite(t, newSQLite)
	storetest.RunBuildPortContract(t, newSQLite)
}
