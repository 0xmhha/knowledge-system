// Package java re-exports the Java (Gradle/Maven) BuildScope Extractor from
// github.com/0xmhha/knowledge-system/pkg/scope/java for backward
// compatibility with internal callers.
package java

import pkgjava "github.com/0xmhha/knowledge-system/pkg/scope/java"

// Extractor aliases pkgjava.Extractor.
type Extractor = pkgjava.Extractor

// NewExtractor returns a Gradle/Maven Java ScopeExtractor.
func NewExtractor() *Extractor {
	return pkgjava.NewExtractor()
}

// NewMavenExtractor returns a Maven-focused Java ScopeExtractor.
func NewMavenExtractor() *Extractor {
	return pkgjava.NewMavenExtractor()
}

// ExtractJavaPackage parses the package declaration from Java source bytes.
func ExtractJavaPackage(content []byte, relSlash string) string {
	return pkgjava.ExtractJavaPackage(content, relSlash)
}
