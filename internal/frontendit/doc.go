// Package frontendit holds integration tests that run the public language
// frontends in pkg/frontend through the internal merge, verify and composer
// engines.
//
// The package has no production code. The tests live here, not next to the
// frontends, because pkg/ is the public SDK surface and must not import
// internal/, test files included; scripts/check-boundaries.sh enforces that.
package frontendit
