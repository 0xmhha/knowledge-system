package viewerapi

import (
	"crypto/sha256"
	"encoding/base64"
	"io"
	"io/fs"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/security/httpguard"
)

const maxCSPHTMLBytes = 8 << 20 // 8 MiB per HTML file

func computeStaticCSP(fsys fs.FS) string {
	if fsys == nil {
		return httpguard.ContentSecurityPolicyWithScriptHashes(nil)
	}
	hashes, err := collectInlineScriptHashes(fsys)
	if err != nil {
		return httpguard.ContentSecurityPolicyWithScriptHashes(nil)
	}
	return httpguard.ContentSecurityPolicyWithScriptHashes(hashes)
}

func collectInlineScriptHashes(fsys fs.FS) ([]string, error) {
	seen := make(map[string]struct{})
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(strings.ToLower(p), ".html") {
			return nil
		}
		f, err := fsys.Open(p)
		if err != nil {
			return err
		}
		data, readErr := io.ReadAll(io.LimitReader(f, maxCSPHTMLBytes+1))
		_ = f.Close()
		if readErr != nil || len(data) > maxCSPHTMLBytes {
			return readErr
		}
		for _, h := range extractInlineScriptHashes(string(data)) {
			seen[h] = struct{}{}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(seen))
	for h := range seen {
		out = append(out, h)
	}
	sort.Strings(out)
	return out, nil
}

func extractInlineScriptHashes(html string) []string {
	var hashes []string
	lower := strings.ToLower(html)
	pos := 0
	for pos < len(lower) {
		idx := strings.Index(lower[pos:], "<script")
		if idx < 0 {
			break
		}
		tagStart := pos + idx
		afterName := tagStart + len("<script")
		if afterName >= len(lower) {
			break
		}
		nextCh := lower[afterName]
		if nextCh != '>' && !isHTMLSpace(nextCh) {
			pos = afterName
			continue
		}

		openEnd := findOpenTagEnd(html, afterName)
		if openEnd < 0 {
			break
		}
		attrs := lower[afterName:openEnd]
		closeIdx := strings.Index(lower[openEnd+1:], "</script")
		if closeIdx < 0 {
			break
		}
		bodyStart := openEnd + 1
		bodyEnd := bodyStart + closeIdx
		closeTagEnd := strings.IndexByte(lower[bodyEnd:], '>')
		if closeTagEnd < 0 {
			break
		}

		if !hasSrcAttr(attrs) {
			body := html[bodyStart:bodyEnd]
			if body != "" {
				sum := sha256.Sum256([]byte(body))
				hashes = append(hashes, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'")
			}
		}
		pos = bodyEnd + closeTagEnd + 1
	}
	return hashes
}

func findOpenTagEnd(html string, start int) int {
	var quote byte
	for i := start; i < len(html); i++ {
		c := html[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '>' {
			return i
		}
	}
	return -1
}

func hasSrcAttr(attrsLower string) bool {
	var quote byte
	for i := 0; i < len(attrsLower); i++ {
		c := attrsLower[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if strings.HasPrefix(attrsLower[i:], "src") {
			prevOK := i == 0 || isHTMLSpace(attrsLower[i-1])
			after := i + 3
			if !prevOK {
				continue
			}
			for after < len(attrsLower) && isHTMLSpace(attrsLower[after]) {
				after++
			}
			if after < len(attrsLower) && attrsLower[after] == '=' {
				return true
			}
		}
	}
	return false
}

func isHTMLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}
