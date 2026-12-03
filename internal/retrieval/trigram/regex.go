package trigram

import (
	"regexp/syntax"
	"sort"
	"strings"
	"unicode"
)

type queryKind uint8

const (
	qAll  queryKind = iota // cannot prefilter; match all docs
	qNone                  // unsatisfiable; match 0 docs
	qTri                   // single trigram lookup
	qAnd                   // intersection of children
	qOr                    // union of children
)

type trigQuery struct {
	kind queryKind
	tri  Trigram
	sub  []trigQuery
}

var (
	queryAll  = trigQuery{kind: qAll}
	queryNone = trigQuery{kind: qNone}
)

func makeTriQuery(tri Trigram) trigQuery {
	return trigQuery{kind: qTri, tri: tri}
}

func makeAndQuery(subs ...trigQuery) trigQuery {
	flat := make([]trigQuery, 0, len(subs))
	for _, s := range subs {
		switch s.kind {
		case qNone:
			return queryNone
		case qAll:
			continue
		case qAnd:
			flat = append(flat, s.sub...)
		default:
			flat = append(flat, s)
		}
	}
	switch len(flat) {
	case 0:
		return queryAll
	case 1:
		return flat[0]
	default:
		return trigQuery{kind: qAnd, sub: flat}
	}
}

func makeOrQuery(subs ...trigQuery) trigQuery {
	flat := make([]trigQuery, 0, len(subs))
	for _, s := range subs {
		switch s.kind {
		case qAll:
			return queryAll
		case qNone:
			continue
		case qOr:
			flat = append(flat, s.sub...)
		default:
			flat = append(flat, s)
		}
	}
	switch len(flat) {
	case 0:
		return queryNone
	case 1:
		return flat[0]
	default:
		return trigQuery{kind: qOr, sub: flat}
	}
}

const maxExactSet = 8

type regexInfo struct {
	q      trigQuery
	exact  []string // finite set of exact strings matched (len <= maxExactSet) when non-empty
	prefix string   // guaranteed literal prefix of every match
	suffix string   // guaranteed literal suffix of every match
}

func stringTrigramsQuery(s string) trigQuery {
	if len(s) < 3 {
		return queryAll
	}
	subs := make([]trigQuery, 0, len(s)-2)
	for i := 0; i <= len(s)-3; i++ {
		subs = append(subs, makeTriQuery(MakeTrigram(s[i], s[i+1], s[i+2])))
	}
	return makeAndQuery(subs...)
}

func exactStringsQuery(strs []string) trigQuery {
	if len(strs) == 0 {
		return queryAll
	}
	subs := make([]trigQuery, 0, len(strs))
	for _, s := range strs {
		q := stringTrigramsQuery(s)
		if q.kind == qAll {
			return queryAll
		}
		subs = append(subs, q)
	}
	return makeOrQuery(subs...)
}

// runeLowerFoldForms returns the distinct lowercased UTF-8 strings for r under
// RE2 FoldCase. For 99.9% of runes this has length 1; for 'k' and 's' it has
// length 2 (including 'K' and 'ſ').
func runeLowerFoldForms(r rune) []string {
	seen := make(map[string]struct{}, 2)
	var out []string
	add := func(x rune) {
		s := strings.ToLower(string(x))
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	add(r)
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		add(f)
	}
	return out
}

func combineExact(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 || len(a)*len(b) > maxExactSet {
		return nil
	}
	out := make([]string, 0, len(a)*len(b))
	for _, x := range a {
		for _, y := range b {
			out = append(out, x+y)
		}
	}
	return out
}

func analyzeFoldLiteral(runes []rune) regexInfo {
	if len(runes) == 0 {
		return regexInfo{q: queryAll, exact: []string{""}}
	}
	// Try building exact folded combinations when small.
	exact := []string{""}
	for _, r := range runes {
		forms := runeLowerFoldForms(r)
		exact = combineExact(exact, forms)
		if exact == nil {
			break
		}
	}
	if exact != nil {
		q := exactStringsQuery(exact)
		info := regexInfo{q: q, exact: exact}
		if len(exact) == 1 {
			info.prefix = exact[0]
			info.suffix = exact[0]
		}
		return info
	}

	// Large FoldCase literal with multiple 'k'/'s' runes: inspect every 3-rune
	// window independently so each window has at most 2^3=8 combinations.
	if len(runes) < 3 {
		return regexInfo{q: queryAll}
	}
	var windowQueries []trigQuery
	for i := 0; i <= len(runes)-3; i++ {
		win := []string{""}
		for k := 0; k < 3; k++ {
			win = combineExact(win, runeLowerFoldForms(runes[i+k]))
			if win == nil {
				break
			}
		}
		if win != nil {
			windowQueries = append(windowQueries, exactStringsQuery(win))
		}
	}
	return regexInfo{q: makeAndQuery(windowQueries...)}
}

func analyzeRegexp(re *syntax.Regexp) regexInfo {
	if re == nil {
		return regexInfo{q: queryAll}
	}
	switch re.Op {
	case syntax.OpNoMatch:
		return regexInfo{q: queryNone}

	case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine,
		syntax.OpBeginText, syntax.OpEndText, syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return regexInfo{q: queryAll, exact: []string{""}}

	case syntax.OpAnyCharNotNL, syntax.OpAnyChar:
		return regexInfo{q: queryAll}

	case syntax.OpLiteral:
		if re.Flags&syntax.FoldCase != 0 {
			return analyzeFoldLiteral(re.Rune)
		}
		s := string(re.Rune)
		return regexInfo{
			q:      stringTrigramsQuery(s),
			exact:  []string{s},
			prefix: s,
			suffix: s,
		}

	case syntax.OpCharClass:
		// Expand tiny character classes (e.g., [tT]) so adjacent literals can
		// combine across them (e.g., [tT]ool -> "tool" | "Tool").
		total := 0
		for i := 0; i+1 < len(re.Rune); i += 2 {
			hi, lo := re.Rune[i+1], re.Rune[i]
			if hi >= lo {
				total += int(hi-lo) + 1
			}
			if total > maxExactSet {
				return regexInfo{q: queryAll}
			}
		}
		if total == 0 {
			return regexInfo{q: queryNone}
		}
		exact := make([]string, 0, total)
		for i := 0; i+1 < len(re.Rune); i += 2 {
			for r := re.Rune[i]; r <= re.Rune[i+1]; r++ {
				if re.Flags&syntax.FoldCase != 0 {
					for _, f := range runeLowerFoldForms(r) {
						exact = append(exact, f)
					}
				} else {
					exact = append(exact, string(r))
				}
				if len(exact) > maxExactSet {
					return regexInfo{q: queryAll}
				}
			}
		}
		q := exactStringsQuery(exact)
		info := regexInfo{q: q, exact: exact}
		if len(exact) == 1 {
			info.prefix = exact[0]
			info.suffix = exact[0]
		}
		return info

	case syntax.OpCapture:
		if len(re.Sub) > 0 {
			return analyzeRegexp(re.Sub[0])
		}
		return regexInfo{q: queryAll}

	case syntax.OpStar, syntax.OpQuest:
		return regexInfo{q: queryAll}

	case syntax.OpPlus:
		if len(re.Sub) == 0 {
			return regexInfo{q: queryAll}
		}
		sub := analyzeRegexp(re.Sub[0])
		return regexInfo{
			q:      sub.q,
			prefix: sub.prefix,
			suffix: sub.suffix,
		}

	case syntax.OpRepeat:
		if re.Min <= 0 || len(re.Sub) == 0 {
			return regexInfo{q: queryAll}
		}
		sub := analyzeRegexp(re.Sub[0])
		if re.Min == 1 && re.Max == 1 {
			return sub
		}
		if len(sub.exact) == 1 && sub.exact[0] != "" && len(sub.exact[0])*re.Min <= 64 {
			rep := strings.Repeat(sub.exact[0], re.Min)
			q := stringTrigramsQuery(rep)
			if re.Max == re.Min {
				return regexInfo{q: q, exact: []string{rep}, prefix: rep, suffix: rep}
			}
			return regexInfo{q: makeAndQuery(sub.q, q), prefix: rep, suffix: rep}
		}
		return regexInfo{
			q:      sub.q,
			prefix: sub.prefix,
			suffix: sub.suffix,
		}

	case syntax.OpConcat:
		return analyzeConcat(re.Sub)

	case syntax.OpAlternate:
		return analyzeAlternate(re.Sub)

	default:
		return regexInfo{q: queryAll}
	}
}

func analyzeConcat(subs []*syntax.Regexp) regexInfo {
	if len(subs) == 0 {
		return regexInfo{q: queryAll, exact: []string{""}}
	}
	var qs []trigQuery
	buf := []string{""}
	prefix := ""
	prefixDone := false

	for _, subRe := range subs {
		sub := analyzeRegexp(subRe)
		qs = append(qs, sub.q)

		if len(sub.exact) > 0 {
			if combined := combineExact(buf, sub.exact); combined != nil {
				buf = combined
				if !prefixDone && len(buf) == 1 {
					prefix = buf[0]
				} else if len(buf) > 1 {
					prefixDone = true
				}
				continue
			}
			// Exact set grew too large; flush with each branch's prefix if any.
			if len(sub.exact) > 0 {
				qs = append(qs, exactStringsQuery(buf))
				if len(sub.exact) <= maxExactSet {
					buf = sub.exact
				} else {
					buf = nil
				}
				prefixDone = true
				continue
			}
		}

		// Non-exact child: combine buf with child's guaranteed prefix to catch
		// boundary trigrams (e.g., "fo" + "o+" -> "foo").
		if len(buf) > 0 {
			if sub.prefix != "" {
				if joined := combineExact(buf, []string{sub.prefix}); joined != nil {
					qs = append(qs, exactStringsQuery(joined))
					if !prefixDone && len(joined) == 1 {
						prefix = joined[0]
					}
				} else {
					qs = append(qs, exactStringsQuery(buf))
				}
			} else {
				qs = append(qs, exactStringsQuery(buf))
			}
		}
		prefixDone = true
		if sub.suffix != "" {
			buf = []string{sub.suffix}
		} else {
			buf = []string{""}
		}
	}

	if len(buf) > 0 {
		qs = append(qs, exactStringsQuery(buf))
	}

	info := regexInfo{q: makeAndQuery(qs...)}
	if len(buf) > 0 && prefixDone == false {
		info.exact = buf
		if len(buf) == 1 {
			info.prefix = buf[0]
			info.suffix = buf[0]
		}
	} else {
		info.prefix = prefix
		if len(buf) == 1 {
			info.suffix = buf[0]
		}
	}
	return info
}

func analyzeAlternate(subs []*syntax.Regexp) regexInfo {
	if len(subs) == 0 {
		return regexInfo{q: queryNone}
	}
	qs := make([]trigQuery, 0, len(subs))
	var exact []string
	allExact := true
	for _, subRe := range subs {
		sub := analyzeRegexp(subRe)
		qs = append(qs, sub.q)
		if allExact && len(sub.exact) > 0 && len(exact)+len(sub.exact) <= maxExactSet {
			exact = append(exact, sub.exact...)
		} else {
			allExact = false
			exact = nil
		}
	}
	return regexInfo{
		q:     makeOrQuery(qs...),
		exact: exact,
	}
}

// QueryRegex parses pattern using Go's RE2 (Perl) syntax and returns a sorted
// slice of candidate docIDs that could match the pattern.
//
// When exactPrefilter is true, candidates is a sound superset of all matching
// documents (zero false negatives). When exactPrefilter is false (for example,
// pure wildcards, <3-character literals, or invalid syntax), all indexed docIDs
// are returned so callers still achieve zero false negatives.
func (idx *Index) QueryRegex(pattern string) (candidates []uint32, exactPrefilter bool) {
	if len(idx.docs) == 0 {
		return nil, true
	}
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return idx.allDocsCopy(), false
	}
	info := analyzeRegexp(re)
	switch info.q.kind {
	case qAll:
		return idx.allDocsCopy(), false
	case qNone:
		return nil, true
	default:
		res, isAll := idx.evalQuery(info.q)
		if isAll {
			return idx.allDocsCopy(), false
		}
		return res, true
	}
}

func (idx *Index) evalQuery(q trigQuery) ([]uint32, bool) {
	switch q.kind {
	case qAll:
		return nil, true
	case qNone:
		return nil, false
	case qTri:
		list := idx.postings[q.tri]
		if len(list) == 0 {
			return nil, false
		}
		out := make([]uint32, len(list))
		copy(out, list)
		return out, false
	case qAnd:
		// Evaluate direct trigram leaves first, shortest posting list first,
		// so intersections shrink immediately and exit early on empty lists.
		type scored struct {
			q    trigQuery
			cost int
		}
		items := make([]scored, len(q.sub))
		for i, s := range q.sub {
			cost := len(idx.docs) + 1
			if s.kind == qTri {
				cost = len(idx.postings[s.tri])
				if cost == 0 {
					return nil, false
				}
			}
			items[i] = scored{q: s, cost: cost}
		}
		sort.Slice(items, func(i, j int) bool { return items[i].cost < items[j].cost })

		var acc []uint32
		hasAcc := false
		for _, item := range items {
			sub, isAll := idx.evalQuery(item.q)
			if isAll {
				continue
			}
			if len(sub) == 0 {
				return nil, false
			}
			if !hasAcc {
				acc = sub
				hasAcc = true
				continue
			}
			acc = Intersect(acc, sub)
			if len(acc) == 0 {
				return nil, false
			}
		}
		if !hasAcc {
			return nil, true
		}
		return acc, false
	case qOr:
		var acc []uint32
		for _, s := range q.sub {
			sub, isAll := idx.evalQuery(s)
			if isAll {
				return nil, true
			}
			acc = Union(acc, sub)
		}
		return acc, false
	default:
		return nil, true
	}
}
