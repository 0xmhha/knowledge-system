// Package safefs provides confined, symlink-safe, size-bounded filesystem
// primitives for reading untrusted repository files.
//
// It prevents two classes of build- and ingestion-time vulnerabilities:
//   - Symlink escapes and special-file reads (RR-B01): directory entries are
//     checked without following symbolic links, and file reads under a
//     repository root are confined via os.Root plus component-wise Lstat,
//     post-open Stat/SameFile identity verification, and no-follow opens.
//   - Unbounded memory allocation and uint32 offset overflow (RR-B02): file
//     reads enforce an explicit byte cap (DefaultMaxSourceFileBytes = 16 MiB
//     by default) both before reading (via Lstat/Stat size) and during reading
//     (via io.LimitReader).
//
// This package uses only the Go standard library and belongs to architectural
// Layer 0 (L0) with zero internal dependencies.
package safefs
