package packagecli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

type tarEntry struct {
	name string
	body []byte
	mode int64
	typ  byte
}

type bundleFixture struct {
	t         *testing.T
	dir       string
	pubKey    ed25519.PublicKey
	privKey   ed25519.PrivateKey
	keyID     string
	commit    string
	targetOS  string
	targetArc string
	rootName  string

	pubPath     string
	releasePath string
	sigPath     string
	archivePath string
}

func newTestBundle(t *testing.T, mutateEntries func([]tarEntry) []tarEntry, mutateManifest func(map[string]any), mutateRelease func(map[string]any)) *bundleFixture {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate Ed25519 key: %v", err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatalf("marshal PKIX public key: %v", err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	dir := t.TempDir()
	pubPath := filepath.Join(dir, "release.pub.pem")
	if err := os.WriteFile(pubPath, pubPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	targetOS := "darwin"
	targetArch := "arm64"
	commit := strings.Repeat("a1b2c3d4", 5)
	rootName := "cks-preview-darwin-arm64"
	archiveName := rootName + ".tar.gz"

	modLicense := []byte("MIT License\n")
	vendorLicense := []byte("BSD-3-Clause\n")
	invObj := map[string]any{
		"schema_version": 1,
		"review_status":  "pending",
		"modules": []map[string]any{
			{
				"module": "example.com/mod1",
				"license_files": []map[string]string{
					{"path": "third-party-licenses/mod1/LICENSE", "sha256": hashBytes(modLicense)},
				},
			},
		},
		"vendored_assets": []map[string]any{
			{
				"name": "vendor1",
				"license_files": []map[string]string{
					{"path": "third-party-licenses/vendor1/LICENSE", "sha256": hashBytes(vendorLicense)},
				},
			},
		},
	}
	invBytes, err := json.Marshal(invObj)
	if err != nil {
		t.Fatal(err)
	}

	cksBin := []byte("#!/bin/sh\necho cks\n")
	ckgBin := []byte("#!/bin/sh\necho ckg\n")
	ckvBin := []byte("#!/bin/sh\necho ckv\n")
	modulesTxt := []byte("example.com/mod1 v1.0.0\n")
	rootLicense := []byte("Apache-2.0\n")
	installDoc := []byte("# Installation\n")
	sanitRules := []byte("rules: []\n")
	extraNote := []byte("ignored extra member\n")

	manifestMap := map[string]any{
		"scope":     "host-preview",
		"commit":    commit,
		"host_os":   targetOS,
		"host_arch": targetArch,
		"binaries": map[string]any{
			"cks": map[string]string{"sha256": hashBytes(cksBin)},
			"ckg": map[string]string{"sha256": hashBytes(ckgBin)},
			"ckv": map[string]string{"sha256": hashBytes(ckvBin)},
		},
		"third_party_license_inventory": map[string]string{
			"sha256": hashBytes(invBytes),
		},
	}
	if mutateManifest != nil {
		mutateManifest(manifestMap)
	}
	manifestBytes, err := json.Marshal(manifestMap)
	if err != nil {
		t.Fatal(err)
	}

	entries := []tarEntry{
		{name: rootName + "/", mode: 0o755, typ: tar.TypeDir},
		{name: rootName + "/policies", mode: 0o755, typ: tar.TypeDir},
		{name: rootName + "/third-party-licenses", mode: 0o755, typ: tar.TypeDir},
		{name: rootName + "/manifest.json", body: manifestBytes, mode: 0o644, typ: tar.TypeReg},
		{name: rootName + "/modules.txt", body: modulesTxt, mode: 0o644, typ: tar.TypeReg},
		{name: rootName + "/LICENSE", body: rootLicense, mode: 0o644, typ: tar.TypeReg},
		{name: rootName + "/INSTALLATION.md", body: installDoc, mode: 0o644, typ: tar.TypeReg},
		{name: rootName + "/policies/sanitization_rules.yaml", body: sanitRules, mode: 0o644, typ: tar.TypeReg},
		{name: rootName + "/third-party-licenses.json", body: invBytes, mode: 0o644, typ: tar.TypeReg},
		{name: rootName + "/third-party-licenses/mod1/LICENSE", body: modLicense, mode: 0o644, typ: tar.TypeReg},
		{name: rootName + "/third-party-licenses/vendor1/LICENSE", body: vendorLicense, mode: 0o644, typ: tar.TypeReg},
		{name: rootName + "/cks", body: cksBin, mode: 0o755, typ: tar.TypeReg},
		{name: rootName + "/ckg", body: ckgBin, mode: 0o755, typ: tar.TypeReg},
		{name: rootName + "/ckv", body: ckvBin, mode: 0o755, typ: tar.TypeReg},
		{name: rootName + "/README.txt", body: extraNote, mode: 0o644, typ: tar.TypeReg},
	}
	if mutateEntries != nil {
		entries = mutateEntries(entries)
	}

	archiveBytes := buildTarGz(t, entries)
	archivePath := filepath.Join(dir, archiveName)
	if err := os.WriteFile(archivePath, archiveBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Recompute hashes of files actually present in entries so inner mutations stay signed cleanly.
	entryHashes := map[string]string{}
	for _, e := range entries {
		rel := strings.TrimPrefix(e.name, rootName+"/")
		entryHashes[rel] = hashBytes(e.body)
	}
	getHash := func(rel string, fallback []byte) string {
		if h, ok := entryHashes[rel]; ok {
			return h
		}
		return hashBytes(fallback)
	}

	keyID := hashBytes(der)
	releaseMap := map[string]any{
		"schema_version":           1,
		"signature_algorithm":      "Ed25519",
		"scope":                    "test-signed-preview",
		"key_id":                   keyID,
		"archive_name":             archiveName,
		"archive_sha256":           hashBytes(archiveBytes),
		"archive_bytes":            len(archiveBytes),
		"host_os":                  targetOS,
		"host_arch":                targetArch,
		"commit":                   commit,
		"manifest_sha256":          getHash("manifest.json", manifestBytes),
		"modules_sha256":           getHash("modules.txt", modulesTxt),
		"license_sha256":           getHash("LICENSE", rootLicense),
		"license_inventory_sha256": getHash("third-party-licenses.json", invBytes),
	}
	if mutateRelease != nil {
		mutateRelease(releaseMap)
	}
	canonical, err := json.Marshal(releaseMap)
	if err != nil {
		t.Fatal(err)
	}
	releaseData := append(canonical, '\n')
	releasePath := filepath.Join(dir, "release.json")
	if err := os.WriteFile(releasePath, releaseData, 0o600); err != nil {
		t.Fatal(err)
	}

	sig := ed25519.Sign(priv, releaseData)
	sigPath := filepath.Join(dir, "release.json.sig")
	if err := os.WriteFile(sigPath, sig, 0o600); err != nil {
		t.Fatal(err)
	}

	return &bundleFixture{
		t:           t,
		dir:         dir,
		pubKey:      pub,
		privKey:     priv,
		keyID:       keyID,
		commit:      commit,
		targetOS:    targetOS,
		targetArc:   targetArch,
		rootName:    rootName,
		pubPath:     pubPath,
		releasePath: releasePath,
		sigPath:     sigPath,
		archivePath: archivePath,
	}
}

func buildTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     e.mode,
			Size:     int64(len(e.body)),
			Typeflag: e.typ,
		}
		if e.typ == tar.TypeSymlink {
			hdr.Linkname = "/etc/passwd"
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %q: %v", e.name, err)
		}
		if e.typ == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatalf("write tar body %q: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

// buildRawTarHeaderGzip crafts a single 512-byte POSIX/USTAR tar header followed
// by optional raw payload bytes and optional padding/EOF trailer blocks,
// allowing tests to exercise bounds that Go's tar.Writer rejects (e.g. non-zero
// directory size or truncated member stream).
func buildRawTarHeaderGzip(t *testing.T, name string, typeflag byte, size int64, payload []byte, truncated bool) []byte {
	t.Helper()
	var hdr [512]byte
	copy(hdr[0:100], name)
	copy(hdr[100:108], fmt.Sprintf("%07o\x00", 0o755))
	copy(hdr[108:116], "0000000\x00")
	copy(hdr[116:124], "0000000\x00")
	copy(hdr[124:136], fmt.Sprintf("%011o\x00", size))
	copy(hdr[136:148], "00000000000\x00")
	for i := 148; i < 156; i++ {
		hdr[i] = ' '
	}
	hdr[156] = typeflag
	copy(hdr[257:263], "ustar\x00")
	copy(hdr[263:265], "00")
	var sum int
	for _, b := range hdr {
		sum += int(b)
	}
	copy(hdr[148:156], fmt.Sprintf("%06o\x00 ", sum))

	var tarBuf bytes.Buffer
	tarBuf.Write(hdr[:])
	if len(payload) > 0 {
		tarBuf.Write(payload)
	}
	if !truncated {
		if rem := len(payload) % 512; rem != 0 {
			tarBuf.Write(make([]byte, 512-rem))
		}
		tarBuf.Write(make([]byte, 1024))
	}

	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	if _, err := gz.Write(tarBuf.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return gzBuf.Bytes()
}

func resignRawArchive(t *testing.T, b *bundleFixture, archiveBytes []byte) {
	t.Helper()
	if err := os.WriteFile(b.archivePath, archiveBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(b.releasePath)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["archive_bytes"] = len(archiveBytes)
	m["archive_sha256"] = hashBytes(archiveBytes)
	canonical, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	data := append(canonical, '\n')
	if err := os.WriteFile(b.releasePath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.sigPath, ed25519.Sign(b.privKey, data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func replaceEntry(entries []tarEntry, rel, root string, fn func(*tarEntry)) []tarEntry {
	out := make([]tarEntry, len(entries))
	copy(out, entries)
	target := root + "/" + rel
	for i := range out {
		if out[i].name == target {
			fn(&out[i])
			break
		}
	}
	return out
}

func dropEntry(entries []tarEntry, rel, root string) []tarEntry {
	target := root + "/" + rel
	out := make([]tarEntry, 0, len(entries))
	for _, e := range entries {
		if e.name != target {
			out = append(out, e)
		}
	}
	return out
}

func TestVerifyRelease_ValidBundlesAndCLI(t *testing.T) {
	t.Parallel()

	for _, target := range []struct {
		osName string
		arch   string
	}{
		{"darwin", "arm64"},
		{"linux", "amd64"},
	} {
		t.Run(target.osName+"_"+target.arch, func(t *testing.T) {
			t.Parallel()
			b := newTestBundle(t, nil,
				func(m map[string]any) {
					m["host_os"] = target.osName
					m["host_arch"] = target.arch
				},
				func(r map[string]any) {
					r["host_os"] = target.osName
					r["host_arch"] = target.arch
				},
			)
			res, err := verifyRelease(b.pubPath, b.releasePath, b.sigPath, b.archivePath, target.osName, target.arch)
			if err != nil {
				t.Fatalf("verifyRelease(%s/%s): %v", target.osName, target.arch, err)
			}
			if res["status"] != "verified" || res["scope"] != "test-signed-preview" ||
				res["target"] != target.osName+"/"+target.arch || res["commit"] != b.commit || res["key_id"] != b.keyID {
				t.Fatalf("unexpected verification result: %+v", res)
			}
		})
	}

	t.Run("cobra_command_success_and_error", func(t *testing.T) {
		t.Parallel()
		b := newTestBundle(t, nil,
			func(m map[string]any) {
				m["host_os"] = runtime.GOOS
				m["host_arch"] = runtime.GOARCH
			},
			func(r map[string]any) {
				r["host_os"] = runtime.GOOS
				r["host_arch"] = runtime.GOARCH
			},
		)

		cmd := NewCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{
			"verify",
			"--public-key", b.pubPath,
			"--release", b.releasePath,
			"--signature", b.sigPath,
			"--archive", b.archivePath,
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("cobra verify failed: %v", err)
		}
		var decoded map[string]string
		if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
			t.Fatalf("decode CLI stdout JSON: %v (%q)", err, out.String())
		}
		if decoded["status"] != "verified" || decoded["target"] != runtime.GOOS+"/"+runtime.GOARCH {
			t.Fatalf("unexpected CLI output: %+v", decoded)
		}

		// Tamper signature and verify CLI returns error.
		if err := os.WriteFile(b.sigPath, bytes.Repeat([]byte{0x42}, ed25519.SignatureSize), 0o600); err != nil {
			t.Fatal(err)
		}
		cmdErr := NewCmd()
		var errOut bytes.Buffer
		cmdErr.SetOut(&errOut)
		cmdErr.SetErr(&errOut)
		cmdErr.SetArgs([]string{
			"verify",
			"--public-key", b.pubPath,
			"--release", b.releasePath,
			"--signature", b.sigPath,
			"--archive", b.archivePath,
		})
		if err := cmdErr.Execute(); err == nil || !strings.Contains(err.Error(), "signature verification failed") {
			t.Fatalf("expected signature error via CLI, got: %v", err)
		}
	})
}

func TestVerifyRelease_KeyReleaseAndSignatureErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		setup   func(t *testing.T, b *bundleFixture) (pub, rel, sig, arch string)
		wantErr string
	}{
		{
			name: "empty_public_key_path",
			setup: func(_ *testing.T, b *bundleFixture) (string, string, string, string) {
				return "", b.releasePath, b.sigPath, b.archivePath
			},
			wantErr: "all verification paths are required",
		},
		{
			name: "empty_release_path",
			setup: func(_ *testing.T, b *bundleFixture) (string, string, string, string) {
				return b.pubPath, "", b.sigPath, b.archivePath
			},
			wantErr: "all verification paths are required",
		},
		{
			name: "empty_signature_path",
			setup: func(_ *testing.T, b *bundleFixture) (string, string, string, string) {
				return b.pubPath, b.releasePath, "", b.archivePath
			},
			wantErr: "all verification paths are required",
		},
		{
			name: "empty_archive_path",
			setup: func(_ *testing.T, b *bundleFixture) (string, string, string, string) {
				return b.pubPath, b.releasePath, b.sigPath, ""
			},
			wantErr: "all verification paths are required",
		},
		{
			name: "missing_public_key_file",
			setup: func(_ *testing.T, b *bundleFixture) (string, string, string, string) {
				return filepath.Join(b.dir, "missing.pem"), b.releasePath, b.sigPath, b.archivePath
			},
			wantErr: "no such file",
		},
		{
			name: "invalid_pem_garbage",
			setup: func(t *testing.T, b *bundleFixture) (string, string, string, string) {
				p := filepath.Join(b.dir, "bad.pem")
				if err := os.WriteFile(p, []byte("not a pem"), 0o600); err != nil {
					t.Fatal(err)
				}
				return p, b.releasePath, b.sigPath, b.archivePath
			},
			wantErr: "expected one public key PEM block",
		},
		{
			name: "pem_with_trailing_bytes",
			setup: func(t *testing.T, b *bundleFixture) (string, string, string, string) {
				raw, err := os.ReadFile(b.pubPath)
				if err != nil {
					t.Fatal(err)
				}
				p := filepath.Join(b.dir, "trailing.pem")
				if err := os.WriteFile(p, append(raw, []byte("extra")...), 0o600); err != nil {
					t.Fatal(err)
				}
				return p, b.releasePath, b.sigPath, b.archivePath
			},
			wantErr: "expected one public key PEM block",
		},
		{
			name: "wrong_pem_block_type",
			setup: func(t *testing.T, b *bundleFixture) (string, string, string, string) {
				der, err := x509.MarshalPKIXPublicKey(b.pubKey)
				if err != nil {
					t.Fatal(err)
				}
				p := filepath.Join(b.dir, "rsa-type.pem")
				if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: der}), 0o600); err != nil {
					t.Fatal(err)
				}
				return p, b.releasePath, b.sigPath, b.archivePath
			},
			wantErr: "expected one public key PEM block",
		},
		{
			name: "corrupted_pkix_der",
			setup: func(t *testing.T, b *bundleFixture) (string, string, string, string) {
				p := filepath.Join(b.dir, "bad-der.pem")
				if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("corrupt")}), 0o600); err != nil {
					t.Fatal(err)
				}
				return p, b.releasePath, b.sigPath, b.archivePath
			},
			wantErr: "asn1",
		},
		{
			name: "non_ed25519_ecdsa_public_key",
			setup: func(t *testing.T, b *bundleFixture) (string, string, string, string) {
				ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				der, err := x509.MarshalPKIXPublicKey(&ecKey.PublicKey)
				if err != nil {
					t.Fatal(err)
				}
				p := filepath.Join(b.dir, "ec.pem")
				if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600); err != nil {
					t.Fatal(err)
				}
				return p, b.releasePath, b.sigPath, b.archivePath
			},
			wantErr: "public key is not Ed25519",
		},
		{
			name: "missing_release_file",
			setup: func(_ *testing.T, b *bundleFixture) (string, string, string, string) {
				return b.pubPath, filepath.Join(b.dir, "missing.json"), b.sigPath, b.archivePath
			},
			wantErr: "no such file",
		},
		{
			name: "release_manifest_exceeds_4096_bytes",
			setup: func(t *testing.T, b *bundleFixture) (string, string, string, string) {
				p := filepath.Join(b.dir, "big-release.json")
				if err := os.WriteFile(p, bytes.Repeat([]byte("a"), 4097), 0o600); err != nil {
					t.Fatal(err)
				}
				return b.pubPath, p, b.sigPath, b.archivePath
			},
			wantErr: "release manifest too large",
		},
		{
			name: "missing_signature_file",
			setup: func(_ *testing.T, b *bundleFixture) (string, string, string, string) {
				return b.pubPath, b.releasePath, filepath.Join(b.dir, "missing.sig"), b.archivePath
			},
			wantErr: "no such file",
		},
		{
			name: "short_signature_bytes",
			setup: func(t *testing.T, b *bundleFixture) (string, string, string, string) {
				if err := os.WriteFile(b.sigPath, []byte("short"), 0o600); err != nil {
					t.Fatal(err)
				}
				return b.pubPath, b.releasePath, b.sigPath, b.archivePath
			},
			wantErr: "release signature verification failed",
		},
		{
			name: "corrupted_signature_bytes",
			setup: func(t *testing.T, b *bundleFixture) (string, string, string, string) {
				sig, err := os.ReadFile(b.sigPath)
				if err != nil {
					t.Fatal(err)
				}
				sig[0] ^= 0xff
				if err := os.WriteFile(b.sigPath, sig, 0o600); err != nil {
					t.Fatal(err)
				}
				return b.pubPath, b.releasePath, b.sigPath, b.archivePath
			},
			wantErr: "release signature verification failed",
		},
		{
			name: "wrong_ed25519_public_key",
			setup: func(t *testing.T, b *bundleFixture) (string, string, string, string) {
				otherPub, _, err := ed25519.GenerateKey(rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				der, err := x509.MarshalPKIXPublicKey(otherPub)
				if err != nil {
					t.Fatal(err)
				}
				p := filepath.Join(b.dir, "other.pem")
				if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600); err != nil {
					t.Fatal(err)
				}
				return p, b.releasePath, b.sigPath, b.archivePath
			},
			wantErr: "release signature verification failed",
		},
		{
			name: "tampered_release_json_after_signing",
			setup: func(t *testing.T, b *bundleFixture) (string, string, string, string) {
				raw, err := os.ReadFile(b.releasePath)
				if err != nil {
					t.Fatal(err)
				}
				tampered := bytes.Replace(raw, []byte(b.commit), []byte(strings.Repeat("0", 40)), 1)
				if err := os.WriteFile(b.releasePath, tampered, 0o600); err != nil {
					t.Fatal(err)
				}
				return b.pubPath, b.releasePath, b.sigPath, b.archivePath
			},
			wantErr: "release signature verification failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newTestBundle(t, nil, nil, nil)
			pub, rel, sig, arch := tc.setup(t, b)
			_, err := verifyRelease(pub, rel, sig, arch, b.targetOS, b.targetArc)
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantErr)) {
				t.Fatalf("verifyRelease() = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestVerifyRelease_ReleaseContractAndArchiveMetadataErrors(t *testing.T) {
	t.Parallel()

	signReleaseData := func(t *testing.T, b *bundleFixture, data []byte) {
		t.Helper()
		if err := os.WriteFile(b.releasePath, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(b.sigPath, ed25519.Sign(b.privKey, data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name          string
		mutateRelease func(map[string]any)
		customBundle  func(t *testing.T, b *bundleFixture) (archPath, targetOS, targetArch string)
		wantErr       string
	}{
		{
			name: "signed_invalid_json",
			customBundle: func(t *testing.T, b *bundleFixture) (string, string, string) {
				signReleaseData(t, b, []byte("{broken json\n"))
				return b.archivePath, b.targetOS, b.targetArc
			},
			wantErr: "invalid character",
		},
		{
			name: "signed_non_canonical_pretty_json",
			customBundle: func(t *testing.T, b *bundleFixture) (string, string, string) {
				raw, err := os.ReadFile(b.releasePath)
				if err != nil {
					t.Fatal(err)
				}
				var m map[string]any
				if err := json.Unmarshal(raw, &m); err != nil {
					t.Fatal(err)
				}
				pretty, err := json.MarshalIndent(m, "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				signReleaseData(t, b, append(pretty, '\n'))
				return b.archivePath, b.targetOS, b.targetArc
			},
			wantErr: "not canonical contract JSON",
		},
		{
			name: "signed_extra_field_count_not_14",
			mutateRelease: func(r map[string]any) {
				r["extra_field"] = "unexpected"
			},
			wantErr: "not canonical contract JSON",
		},
		{
			name: "unsupported_schema_version",
			mutateRelease: func(r map[string]any) {
				r["schema_version"] = 2
			},
			wantErr: "unsupported release contract",
		},
		{
			name: "unsupported_signature_algorithm",
			mutateRelease: func(r map[string]any) {
				r["signature_algorithm"] = "RSA"
			},
			wantErr: "unsupported release contract",
		},
		{
			name: "unsupported_scope",
			mutateRelease: func(r map[string]any) {
				r["scope"] = "production"
			},
			wantErr: "unsupported release contract",
		},
		{
			name: "mismatched_key_id",
			mutateRelease: func(r map[string]any) {
				r["key_id"] = strings.Repeat("0", 64)
			},
			wantErr: "trusted key ID differs",
		},
		{
			name: "invalid_archive_digest_uppercase",
			mutateRelease: func(r map[string]any) {
				r["archive_sha256"] = strings.Repeat("A", 64)
			},
			wantErr: "invalid digest",
		},
		{
			name: "invalid_manifest_digest_short",
			mutateRelease: func(r map[string]any) {
				r["manifest_sha256"] = "abcd"
			},
			wantErr: "invalid digest",
		},
		{
			name: "host_os_mismatch",
			customBundle: func(_ *testing.T, b *bundleFixture) (string, string, string) {
				return b.archivePath, "linux", b.targetArc
			},
			wantErr: "package target differs from requested runtime",
		},
		{
			name: "host_arch_mismatch",
			customBundle: func(_ *testing.T, b *bundleFixture) (string, string, string) {
				return b.archivePath, b.targetOS, "amd64"
			},
			wantErr: "package target differs from requested runtime",
		},
		{
			name: "unsupported_target_os",
			mutateRelease: func(r map[string]any) {
				r["host_os"] = "windows"
			},
			customBundle: func(_ *testing.T, b *bundleFixture) (string, string, string) {
				return b.archivePath, "windows", b.targetArc
			},
			wantErr: "package target differs from requested runtime",
		},
		{
			name: "unsupported_target_arch",
			mutateRelease: func(r map[string]any) {
				r["host_arch"] = "386"
			},
			customBundle: func(_ *testing.T, b *bundleFixture) (string, string, string) {
				return b.archivePath, b.targetOS, "386"
			},
			wantErr: "package target differs from requested runtime",
		},
		{
			name: "invalid_commit_format",
			mutateRelease: func(r map[string]any) {
				r["commit"] = "not-a-40-hex-commit"
			},
			wantErr: "invalid commit or archive size",
		},
		{
			name: "zero_archive_bytes",
			mutateRelease: func(r map[string]any) {
				r["archive_bytes"] = 0
			},
			wantErr: "invalid commit or archive size",
		},
		{
			name: "archive_bytes_over_limit",
			mutateRelease: func(r map[string]any) {
				r["archive_bytes"] = maxArchiveBytes + 1
			},
			wantErr: "invalid commit or archive size",
		},
		{
			name: "archive_name_contains_slash",
			mutateRelease: func(r map[string]any) {
				r["archive_name"] = "sub/pkg.tar.gz"
			},
			wantErr: "archive name differs from signed release",
		},
		{
			name: "archive_name_not_targz",
			mutateRelease: func(r map[string]any) {
				r["archive_name"] = "pkg.zip"
			},
			wantErr: "archive name differs from signed release",
		},
		{
			name: "archive_name_non_ascii",
			mutateRelease: func(r map[string]any) {
				r["archive_name"] = "pkg-é.tar.gz"
			},
			wantErr: "archive name differs from signed release",
		},
		{
			name: "archive_path_basename_mismatch",
			customBundle: func(t *testing.T, b *bundleFixture) (string, string, string) {
				other := filepath.Join(b.dir, "other.tar.gz")
				raw, err := os.ReadFile(b.archivePath)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(other, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				return other, b.targetOS, b.targetArc
			},
			wantErr: "archive name differs from signed release",
		},
		{
			name: "missing_archive_file_on_disk",
			customBundle: func(t *testing.T, b *bundleFixture) (string, string, string) {
				if err := os.Remove(b.archivePath); err != nil {
					t.Fatal(err)
				}
				return b.archivePath, b.targetOS, b.targetArc
			},
			wantErr: "no such file",
		},
		{
			name: "archive_size_differs_on_disk",
			customBundle: func(t *testing.T, b *bundleFixture) (string, string, string) {
				raw, err := os.ReadFile(b.archivePath)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(b.archivePath, append(raw, 0x00), 0o600); err != nil {
					t.Fatal(err)
				}
				return b.archivePath, b.targetOS, b.targetArc
			},
			wantErr: "archive size differs from signed release",
		},
		{
			name: "tampered_archive_same_size_sha256_mismatch",
			customBundle: func(t *testing.T, b *bundleFixture) (string, string, string) {
				raw, err := os.ReadFile(b.archivePath)
				if err != nil {
					t.Fatal(err)
				}
				raw[len(raw)-1] ^= 0xff
				if err := os.WriteFile(b.archivePath, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				return b.archivePath, b.targetOS, b.targetArc
			},
			wantErr: "archive bytes differ from signed release",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newTestBundle(t, nil, nil, tc.mutateRelease)
			archPath, targetOS, targetArch := b.archivePath, b.targetOS, b.targetArc
			if tc.customBundle != nil {
				archPath, targetOS, targetArch = tc.customBundle(t, b)
			}
			_, err := verifyRelease(b.pubPath, b.releasePath, b.sigPath, archPath, targetOS, targetArch)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("verifyRelease() = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestVerifyRelease_ArchiveStreamAndSafetyBounds(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		build   func(t *testing.T, b *bundleFixture) []byte
		wantErr string
	}{
		{
			name: "invalid_gzip_stream",
			build: func(_ *testing.T, _ *bundleFixture) []byte {
				return []byte("not-a-gzip-stream-at-all")
			},
			wantErr: "gzip: invalid header",
		},
		{
			name: "corrupt_tar_stream_inside_gzip",
			build: func(t *testing.T, _ *bundleFixture) []byte {
				var buf bytes.Buffer
				gz := gzip.NewWriter(&buf)
				if _, err := gz.Write([]byte("corrupt-tar-bytes-not-512-aligned")); err != nil {
					t.Fatal(err)
				}
				if err := gz.Close(); err != nil {
					t.Fatal(err)
				}
				return buf.Bytes()
			},
			wantErr: "unexpected EOF",
		},
		{
			name: "empty_tar_archive",
			build: func(t *testing.T, _ *bundleFixture) []byte {
				return buildTarGz(t, nil)
			},
			wantErr: "empty archive",
		},
		{
			name: "too_many_archive_members",
			build: func(t *testing.T, b *bundleFixture) []byte {
				entries := make([]tarEntry, 0, maxArchiveMembers+1)
				for i := range maxArchiveMembers + 1 {
					entries = append(entries, tarEntry{
						name: b.rootName + "/f" + strconv.Itoa(i),
						mode: 0o644,
						typ:  tar.TypeReg,
					})
				}
				return buildTarGz(t, entries)
			},
			wantErr: "archive member bound exceeded",
		},
		{
			name: "member_size_exceeds_max_member_bytes",
			build: func(t *testing.T, b *bundleFixture) []byte {
				return buildRawTarHeaderGzip(t, b.rootName+"/huge", tar.TypeReg, maxMemberBytes+1, nil, false)
			},
			wantErr: "archive member bound exceeded",
		},
		{
			name: "path_traversal_dotdot",
			build: func(t *testing.T, b *bundleFixture) []byte {
				return buildTarGz(t, []tarEntry{{name: b.rootName + "/../escape", body: []byte("x"), mode: 0o644, typ: tar.TypeReg}})
			},
			wantErr: "unsafe archive member",
		},
		{
			name: "leading_slash_path",
			build: func(t *testing.T, b *bundleFixture) []byte {
				return buildTarGz(t, []tarEntry{{name: "/" + b.rootName + "/file", body: []byte("x"), mode: 0o644, typ: tar.TypeReg}})
			},
			wantErr: "unsafe archive member",
		},
		{
			name: "backslash_path",
			build: func(t *testing.T, b *bundleFixture) []byte {
				return buildTarGz(t, []tarEntry{{name: b.rootName + `\evil`, body: []byte("x"), mode: 0o644, typ: tar.TypeReg}})
			},
			wantErr: "unsafe archive member",
		},
		{
			name: "unclean_dot_segment_path",
			build: func(t *testing.T, b *bundleFixture) []byte {
				return buildTarGz(t, []tarEntry{{name: b.rootName + "/./file", body: []byte("x"), mode: 0o644, typ: tar.TypeReg}})
			},
			wantErr: "unsafe archive member",
		},
		{
			name: "empty_dir_name_slash",
			build: func(t *testing.T, _ *bundleFixture) []byte {
				return buildTarGz(t, []tarEntry{{name: "/", mode: 0o755, typ: tar.TypeDir}})
			},
			wantErr: "unsafe archive member",
		},
		{
			name: "multiple_archive_roots",
			build: func(t *testing.T, b *bundleFixture) []byte {
				return buildTarGz(t, []tarEntry{
					{name: b.rootName + "/a", body: []byte("a"), mode: 0o644, typ: tar.TypeReg},
					{name: "other-root/b", body: []byte("b"), mode: 0o644, typ: tar.TypeReg},
				})
			},
			wantErr: "archive has multiple roots",
		},
		{
			name: "duplicate_archive_member",
			build: func(t *testing.T, b *bundleFixture) []byte {
				return buildTarGz(t, []tarEntry{
					{name: b.rootName + "/a", body: []byte("a"), mode: 0o644, typ: tar.TypeReg},
					{name: b.rootName + "/a", body: []byte("b"), mode: 0o644, typ: tar.TypeReg},
				})
			},
			wantErr: "duplicate archive member",
		},
		{
			name: "unsafe_symlink_entry_type",
			build: func(t *testing.T, b *bundleFixture) []byte {
				return buildTarGz(t, []tarEntry{
					{name: b.rootName + "/link", mode: 0o777, typ: tar.TypeSymlink},
				})
			},
			wantErr: "unsafe archive entry type",
		},
		{
			name: "directory_with_nonzero_size",
			build: func(t *testing.T, b *bundleFixture) []byte {
				return buildRawTarHeaderGzip(t, b.rootName+"/dir", tar.TypeDir, 5, []byte("hello"), false)
			},
			wantErr: "directory has contents",
		},
		{
			name: "truncated_archive_member",
			build: func(t *testing.T, b *bundleFixture) []byte {
				return buildRawTarHeaderGzip(t, b.rootName+"/manifest.json", tar.TypeReg, 50, []byte("short"), true)
			},
			wantErr: "unexpected EOF",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newTestBundle(t, nil, nil, nil)
			resignRawArchive(t, b, tc.build(t, b))
			_, err := verifyRelease(b.pubPath, b.releasePath, b.sigPath, b.archivePath, b.targetOS, b.targetArc)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("verifyRelease() = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestVerifyRelease_InnerManifestMetadataLicensesAndBinaries(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		mutateEntries  func(entries []tarEntry, root string) []tarEntry
		mutateManifest func(map[string]any)
		mutateRelease  func(map[string]any)
		wantErr        string
	}{
		{
			name: "manifest_hash_differs_from_signed_release",
			mutateRelease: func(r map[string]any) {
				r["manifest_sha256"] = strings.Repeat("0", 64)
			},
			wantErr: "manifest.json differs from signed hash",
		},
		{
			name: "modules_txt_missing_differs_from_signed_hash",
			mutateEntries: func(entries []tarEntry, root string) []tarEntry {
				return dropEntry(entries, "modules.txt", root)
			},
			mutateRelease: func(r map[string]any) {
				r["modules_sha256"] = strings.Repeat("0", 64)
			},
			wantErr: "modules.txt differs from signed hash",
		},
		{
			name: "license_tampered_differs_from_signed_hash",
			mutateRelease: func(r map[string]any) {
				r["license_sha256"] = strings.Repeat("0", 64)
			},
			wantErr: "LICENSE differs from signed hash",
		},
		{
			name: "missing_installation_md",
			mutateEntries: func(entries []tarEntry, root string) []tarEntry {
				return dropEntry(entries, "INSTALLATION.md", root)
			},
			wantErr: "package metadata missing",
		},
		{
			name: "empty_sanitization_rules_yaml",
			mutateEntries: func(entries []tarEntry, root string) []tarEntry {
				return replaceEntry(entries, "policies/sanitization_rules.yaml", root, func(e *tarEntry) { e.body = nil })
			},
			wantErr: "package metadata missing",
		},
		{
			name: "invalid_inner_manifest_json",
			mutateEntries: func(entries []tarEntry, root string) []tarEntry {
				return replaceEntry(entries, "manifest.json", root, func(e *tarEntry) { e.body = []byte("{invalid") })
			},
			wantErr: "invalid character",
		},
		{
			name: "inner_manifest_scope_mismatch",
			mutateManifest: func(m map[string]any) {
				m["scope"] = "other-scope"
			},
			wantErr: "package manifest differs from signed target",
		},
		{
			name: "inner_manifest_commit_mismatch",
			mutateManifest: func(m map[string]any) {
				m["commit"] = strings.Repeat("b", 40)
			},
			wantErr: "package manifest differs from signed target",
		},
		{
			name: "inner_manifest_os_mismatch",
			mutateManifest: func(m map[string]any) {
				m["host_os"] = "linux"
			},
			wantErr: "package manifest differs from signed target",
		},
		{
			name: "inner_manifest_license_inventory_digest_mismatch",
			mutateManifest: func(m map[string]any) {
				m["third_party_license_inventory"] = map[string]string{"sha256": strings.Repeat("0", 64)}
			},
			wantErr: "package license inventory digest differs",
		},
		{
			name: "invalid_license_inventory_json",
			mutateEntries: func(entries []tarEntry, root string) []tarEntry {
				return replaceEntry(entries, "third-party-licenses.json", root, func(e *tarEntry) { e.body = []byte("{invalid") })
			},
			mutateManifest: func(m map[string]any) {
				m["third_party_license_inventory"] = map[string]string{"sha256": hashBytes([]byte("{invalid"))}
			},
			wantErr: "invalid character",
		},
		{
			name: "invalid_license_inventory_review_status",
			mutateEntries: func(entries []tarEntry, root string) []tarEntry {
				inv := []byte(`{"schema_version":1,"review_status":"approved","modules":[{"license_files":[]}]}`)
				entries = replaceEntry(entries, "third-party-licenses.json", root, func(e *tarEntry) { e.body = inv })
				return replaceEntry(entries, "manifest.json", root, func(e *tarEntry) {
					var m map[string]any
					_ = json.Unmarshal(e.body, &m)
					m["third_party_license_inventory"] = map[string]string{"sha256": hashBytes(inv)}
					e.body, _ = json.Marshal(m)
				})
			},
			wantErr: "invalid license inventory",
		},
		{
			name: "license_inventory_empty_modules",
			mutateEntries: func(entries []tarEntry, root string) []tarEntry {
				inv := []byte(`{"schema_version":1,"review_status":"pending","modules":[]}`)
				entries = replaceEntry(entries, "third-party-licenses.json", root, func(e *tarEntry) { e.body = inv })
				return replaceEntry(entries, "manifest.json", root, func(e *tarEntry) {
					var m map[string]any
					_ = json.Unmarshal(e.body, &m)
					m["third_party_license_inventory"] = map[string]string{"sha256": hashBytes(inv)}
					e.body, _ = json.Marshal(m)
				})
			},
			wantErr: "invalid license inventory",
		},
		{
			name: "third_party_license_unsafe_path_prefix",
			mutateEntries: func(entries []tarEntry, root string) []tarEntry {
				inv := []byte(`{"schema_version":1,"review_status":"pending","modules":[{"license_files":[{"path":"LICENSE","sha256":"` + hashBytes([]byte("Apache-2.0\n")) + `"}]}]}`)
				entries = replaceEntry(entries, "third-party-licenses.json", root, func(e *tarEntry) { e.body = inv })
				return replaceEntry(entries, "manifest.json", root, func(e *tarEntry) {
					var m map[string]any
					_ = json.Unmarshal(e.body, &m)
					m["third_party_license_inventory"] = map[string]string{"sha256": hashBytes(inv)}
					e.body, _ = json.Marshal(m)
				})
			},
			wantErr: "third-party license differs from inventory",
		},
		{
			name: "third_party_vendored_asset_tampered",
			mutateEntries: func(entries []tarEntry, root string) []tarEntry {
				return replaceEntry(entries, "third-party-licenses/vendor1/LICENSE", root, func(e *tarEntry) { e.body = []byte("tampered\n") })
			},
			wantErr: "third-party license differs from inventory",
		},
		{
			name: "binary_missing",
			mutateEntries: func(entries []tarEntry, root string) []tarEntry {
				return dropEntry(entries, "ckv", root)
			},
			wantErr: "ckv differs from package manifest",
		},
		{
			name: "binary_not_executable",
			mutateEntries: func(entries []tarEntry, root string) []tarEntry {
				return replaceEntry(entries, "ckg", root, func(e *tarEntry) { e.mode = 0o644 })
			},
			wantErr: "ckg differs from package manifest",
		},
		{
			name: "binary_tampered_hash_mismatch",
			mutateEntries: func(entries []tarEntry, root string) []tarEntry {
				return replaceEntry(entries, "cks", root, func(e *tarEntry) { e.body = []byte("tampered binary") })
			},
			wantErr: "cks differs from package manifest",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var entriesHook func([]tarEntry) []tarEntry
			if tc.mutateEntries != nil {
				entriesHook = func(entries []tarEntry) []tarEntry {
					return tc.mutateEntries(entries, "cks-preview-darwin-arm64")
				}
			}
			b := newTestBundle(t, entriesHook, tc.mutateManifest, tc.mutateRelease)
			_, err := verifyRelease(b.pubPath, b.releasePath, b.sigPath, b.archivePath, b.targetOS, b.targetArc)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("verifyRelease() = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestVerifyHelpers(t *testing.T) {
	t.Parallel()

	if !validHash(strings.Repeat("0123456789abcdef", 4)) {
		t.Error("valid lowercase 64-hex hash rejected")
	}
	for _, bad := range []string{"", "abc", strings.Repeat("A", 64), strings.Repeat("g", 64)} {
		if validHash(bad) {
			t.Errorf("validHash(%q) = true, want false", bad)
		}
	}
	if !validCommit(strings.Repeat("0123456789abcdef", 2) + "01234567") {
		t.Error("valid 40-hex commit rejected")
	}
	if validCommit(strings.Repeat("a", 39)) || validCommit(strings.Repeat("Z", 40)) {
		t.Error("invalid commit accepted")
	}
	if !ascii("cks-preview-darwin-arm64.tar.gz") || ascii("cks-é.tar.gz") {
		t.Error("ascii() check failed")
	}
}
