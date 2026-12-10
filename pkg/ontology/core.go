// Package ontology provides Pure-Go L3 domain ontology management:
// immutable Core 20 concept seeding and protection, YAML Domain Pack loading
// with CISO anti-poisoning validation, and fast in-memory multilingual query
// expansion over spi.OntologyStore.
package ontology

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

const (
	// CorePackID identifies the immutable 20-concept core ontology pack.
	CorePackID = "core"
	// CorePackVersion is the version assigned to seeded core ontology concepts.
	CorePackVersion = "1.0.0"
)

// ErrCoreRedefinition is returned when a domain pack attempts to define or
// overwrite any of the 20 immutable core ontology concept IDs.
var ErrCoreRedefinition = errors.New("ontology: domain pack cannot redefine immutable core concept ID")

var coreConceptKinds = map[string]string{
	"project":              "entity",
	"dataset":              "artifact",
	"source-snapshot":      "artifact",
	"source-file":          "artifact",
	"code-symbol":          "entity",
	"vector-chunk":         "artifact",
	"document-section":     "artifact",
	"claim":                "entity",
	"evidence-span":        "artifact",
	"semantic-assertion":   "entity",
	"concept":              "entity",
	"term":                 "artifact",
	"requirement":          "rule",
	"acceptance-criterion": "rule",
	"test-case":            "artifact",
	"test-run":             "process",
	"policy":               "rule",
	"evidence-pack":        "artifact",
	"patch-attempt":        "process",
	"criterion-decision":   "process",
}

// CoreConceptKinds returns a defensive copy of the 20 immutable core concept ID
// to kind mappings.
func CoreConceptKinds() map[string]string {
	out := make(map[string]string, len(coreConceptKinds))
	for k, v := range coreConceptKinds {
		out[k] = v
	}
	return out
}

// IsCoreConceptID reports whether id matches one of the 20 immutable core
// concept IDs using a trimmed, case-insensitive, normalization-hardened check.
func IsCoreConceptID(id string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(id))
	if trimmed == "" {
		return false
	}
	if _, ok := coreConceptKinds[trimmed]; ok {
		return true
	}
	normed, _ := sanitizer.Normalize(trimmed)
	_, ok := coreConceptKinds[strings.ToLower(strings.TrimSpace(normed))]
	return ok
}

// SeedCoreConcepts idempotently seeds all 20 immutable core ontology concepts
// into store with PackID="core" and Status="verified".
func SeedCoreConcepts(store spi.OntologyStore) error {
	if store == nil {
		return errors.New("ontology.SeedCoreConcepts: store is required")
	}

	ids := make([]string, 0, len(coreConceptKinds))
	for id := range coreConceptKinds {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, id := range ids {
		kind := coreConceptKinds[id]
		if err := store.UpsertConcept(spi.OntologyConcept{
			ConceptID:   id,
			Name:        id,
			Kind:        kind,
			Description: "Immutable CKS core ontology concept",
			PackID:      CorePackID,
			PackVersion: CorePackVersion,
			Status:      string(StatusVerified),
			ReviewedBy:  "core-ontology",
			AttrsJSON:   `{"immutable":true}`,
		}); err != nil {
			return fmt.Errorf("seed core concept %q: %w", id, err)
		}
	}
	return nil
}
