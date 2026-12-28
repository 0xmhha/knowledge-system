package memory

import (
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/store/storetest"
)

func TestStore_ContractSuite_TS04(t *testing.T) {
	newMem := func(t *testing.T) storetest.StoreBundle {
		t.Helper()
		st := New()
		return storetest.StoreBundle{
			Graph:      st.Graph(),
			Vector:     st.Vector(),
			Governance: st.Governance(),
			Ontology:   st.Ontology(),
			Close:      st.Close,
		}
	}
	storetest.RunContractSuite(t, newMem)
	storetest.RunBuildPortContract(t, newMem)
	t.Run("ConcurrentAuditChain", func(t *testing.T) {
		storetest.RunConcurrentAuditChainContract(t, newMem)
	})
}
