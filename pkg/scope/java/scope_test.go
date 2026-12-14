package java_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	javascope "github.com/0xmhha/knowledge-system/pkg/scope/java"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestJavaScopeExtractor_GradleAndLayers(t *testing.T) {
	root := t.TempDir()
	ext := javascope.NewExtractor()
	if ext.BuildSystem() != "gradle" {
		t.Fatalf("BuildSystem() = %q, want gradle", ext.BuildSystem())
	}
	if ext.Detect(root) {
		t.Fatalf("Detect(empty) = true, want false")
	}

	writeJavaScopeFile(t, filepath.Join(root, "build.gradle.kts"), `dependencies {
    implementation("org.springframework.boot:spring-boot-starter-web:3.2.0")
    testImplementation("org.junit.jupiter:junit-jupiter:5.10.0")
}
`)
	writeJavaScopeFile(t, filepath.Join(root, "src/main/java/com/acme/pay/App.java"), `package com.acme.pay;
public class App {
    public static void main(String[] args) {}
}
`)
	writeJavaScopeFile(t, filepath.Join(root, "src/main/java/com/acme/pay/GeneratedDto.java"), `package com.acme.pay;
import javax.annotation.processing.Generated;
@Generated("openapi")
public class GeneratedDto {}
`)
	writeJavaScopeFile(t, filepath.Join(root, "src/test/java/com/acme/pay/AppTest.java"), `package com.acme.pay;
public class AppTest {}
`)
	writeJavaScopeFile(t, filepath.Join(root, "build/generated/sources/Fake.java"), "package fake; class Fake {}\n")
	writeJavaScopeFile(t, filepath.Join(root, ".gradle/cache/Junk.java"), "package junk; class Junk {}\n")
	writeJavaScopeFile(t, filepath.Join(root, "target/classes/Junk2.java"), "package junk; class Junk2 {}\n")

	if !ext.Detect(root) {
		t.Fatalf("Detect(gradle project) = false, want true")
	}

	scope, err := ext.Extract(context.Background(), root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if scope.BuildSystem != "gradle" {
		t.Fatalf("scope.BuildSystem = %q, want gradle", scope.BuildSystem)
	}

	byPath := make(map[string]spi.ScopedFile, len(scope.Files))
	for _, f := range scope.Files {
		byPath[f.Path] = f
		if f.Language != identity.LangJava {
			t.Fatalf("unexpected language %q on %s", f.Language, f.Path)
		}
	}

	for _, excluded := range []string{
		"build/generated/sources/Fake.java",
		".gradle/cache/Junk.java",
		"target/classes/Junk2.java",
	} {
		if _, ok := byPath[excluded]; ok {
			t.Fatalf("excluded build/cache file %s appeared in scope", excluded)
		}
	}

	if f := byPath["src/main/java/com/acme/pay/App.java"]; f.Layer != model.LayerProduction || f.Package != "com.acme.pay" {
		t.Fatalf("App.java = %+v, want production & com.acme.pay", f)
	}
	if f := byPath["src/main/java/com/acme/pay/GeneratedDto.java"]; f.Layer != model.LayerGenerated {
		t.Fatalf("GeneratedDto.java layer = %q, want generated", f.Layer)
	}
	if f := byPath["src/test/java/com/acme/pay/AppTest.java"]; f.Layer != model.LayerTest {
		t.Fatalf("AppTest.java layer = %q, want test", f.Layer)
	}

	wantEntries := []string{"src/main/java/com/acme/pay/App.java"}
	if !reflect.DeepEqual(scope.EntryPoints, wantEntries) {
		t.Fatalf("EntryPoints = %v, want %v", scope.EntryPoints, wantEntries)
	}
	if len(scope.OutsideModules) < 2 {
		t.Fatalf("expected OutsideModules from build.gradle.kts, got %+v", scope.OutsideModules)
	}

	noTests, err := ext.Extract(context.Background(), root, spi.ScopeOptions{SkipTests: true})
	if err != nil {
		t.Fatalf("Extract(SkipTests): %v", err)
	}
	for _, f := range noTests.Files {
		if f.Layer == model.LayerTest {
			t.Fatalf("SkipTests=true included test file %s", f.Path)
		}
	}
}

func TestJavaScopeExtractor_MavenAndSrcFallback(t *testing.T) {
	root := t.TempDir()
	writeJavaScopeFile(t, filepath.Join(root, "pom.xml"), `<project>
  <dependencies>
    <dependency>
      <groupId>com.zaxxer</groupId>
      <artifactId>HikariCP</artifactId>
      <version>5.1.0</version>
    </dependency>
  </dependencies>
</project>
`)
	writeJavaScopeFile(t, filepath.Join(root, "src/main/java/org/example/Main.java"), `package org.example;
public class Main {}
`)
	ext := javascope.NewMavenExtractor()
	if ext.BuildSystem() != "maven" {
		t.Fatalf("BuildSystem() = %q, want maven", ext.BuildSystem())
	}
	if !ext.Detect(root) {
		t.Fatalf("Detect(maven) = false, want true")
	}
	scope, err := ext.Extract(context.Background(), root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract(maven): %v", err)
	}
	if scope.BuildSystem != "maven" {
		t.Fatalf("scope.BuildSystem = %q, want maven", scope.BuildSystem)
	}
	if len(scope.OutsideModules) != 1 || scope.OutsideModules[0].Name != "com.zaxxer:HikariCP" {
		t.Fatalf("OutsideModules = %+v, want com.zaxxer:HikariCP", scope.OutsideModules)
	}

	// Plain src/**/*.java without manifest
	bareRoot := t.TempDir()
	writeJavaScopeFile(t, filepath.Join(bareRoot, "src/Foo.java"), "public class Foo {}\n")
	if !javascope.NewExtractor().Detect(bareRoot) {
		t.Fatalf("Detect(src/**/*.java) = false, want true")
	}
}

func TestJavaScopeExtractor_WithCustomRunner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script shim")
	}
	root := t.TempDir()
	binDir := t.TempDir()
	envLog := filepath.Join(t.TempDir(), "java-env.log")
	writeJavaScopeFile(t, filepath.Join(root, "src/main/java/App.java"), "public class App {}\n")
	if err := os.WriteFile(filepath.Join(binDir, "javac"), []byte("#!/bin/sh\nenv >> '"+envLog+"'\necho 'javac 21.0.99-custom'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CUSTOM_JAVA_MARKER", "active")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	customRunner := &execguard.Runner{
		AllowedEnvKeys: append(execguard.DefaultAllowedEnvKeys(), "CUSTOM_JAVA_MARKER"),
	}
	scope, err := javascope.NewExtractor().WithRunner(customRunner).Extract(context.Background(), root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract with custom runner: %v", err)
	}
	sum := sha256.Sum256([]byte("javac 21.0.99-custom"))
	if scope.ToolchainHash != hex.EncodeToString(sum[:]) {
		t.Fatalf("ToolchainHash = %q, want hash of custom javac version", scope.ToolchainHash)
	}
	envBytes, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(envBytes), "CUSTOM_JAVA_MARKER=active") {
		t.Fatalf("expected custom runner to forward CUSTOM_JAVA_MARKER, got:\n%s", string(envBytes))
	}
}

func writeJavaScopeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}
