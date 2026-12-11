package sqlite

import "github.com/0xmhha/knowledge-system/pkg/spi"

// Compile-time port contract assertions.
var (
	_ spi.GraphStore      = (*Store)(nil)
	_ spi.VectorStore     = (*Store)(nil)
	_ spi.GovernanceStore = (*Store)(nil)
	_ spi.OntologyStore   = (*Store)(nil)
	_ spi.GraphStore      = (*graphPort)(nil)
	_ spi.VectorStore     = (*vectorPort)(nil)
	_ spi.GovernanceStore = (*governancePort)(nil)
	_ spi.OntologyStore   = (*ontologyPort)(nil)
)

// Graph returns a narrow spi.GraphStore view over s whose Close() is a safe
// no-op so callers sharing one Store handle can close views independently while
// Store.Close() owns the underlying database connection.
func (s *Store) Graph() spi.GraphStore {
	return &graphPort{Store: s}
}

// Vector returns a narrow spi.VectorStore view over s whose Close() is a safe
// no-op while Store.Close() owns the underlying database connection.
func (s *Store) Vector() spi.VectorStore {
	return &vectorPort{Store: s}
}

// Governance returns a narrow spi.GovernanceStore view over s whose Close() is a
// safe no-op while Store.Close() owns the underlying database connection.
func (s *Store) Governance() spi.GovernanceStore {
	return &governancePort{Store: s}
}

// Ontology returns a narrow spi.OntologyStore view over s whose Close() is a
// safe no-op while Store.Close() owns the underlying database connection.
func (s *Store) Ontology() spi.OntologyStore {
	return &ontologyPort{Store: s}
}

type graphPort struct{ *Store }

func (p *graphPort) Close() error { return nil }

type vectorPort struct{ *Store }

func (p *vectorPort) Close() error { return nil }

type governancePort struct{ *Store }

func (p *governancePort) Close() error { return nil }

type ontologyPort struct{ *Store }

func (p *ontologyPort) Close() error { return nil }
