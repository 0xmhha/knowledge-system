package python

import (
	"fmt"

	"github.com/0xmhha/knowledge-system/internal/core/model"
)

// ComputeC3MRO computes Python C3 Method Resolution Order linearization for
// every class in basesOf (classKey -> ordered direct base keys).
func ComputeC3MRO(basesOf map[string][]string) map[string][]string {
	memo := make(map[string][]string, len(basesOf))
	visiting := make(map[string]bool)

	var linearize func(cls string) ([]string, error)
	linearize = func(cls string) ([]string, error) {
		if mro, ok := memo[cls]; ok {
			return mro, nil
		}
		if visiting[cls] {
			return nil, fmt.Errorf("python mro cycle involving %s", cls)
		}
		visiting[cls] = true
		defer delete(visiting, cls)

		bases := basesOf[cls]
		if len(bases) == 0 {
			mro := []string{cls}
			memo[cls] = mro
			return mro, nil
		}

		seqs := make([][]string, 0, len(bases)+1)
		for _, b := range bases {
			bmro, err := linearize(b)
			if err != nil {
				return nil, err
			}
			seqs = append(seqs, append([]string(nil), bmro...))
		}
		seqs = append(seqs, append([]string(nil), bases...))

		merged, err := c3Merge(seqs)
		if err != nil {
			// Fallback to deterministic preorder deduplication if hierarchy is inconsistent.
			fallback := []string{cls}
			seen := map[string]bool{cls: true}
			for _, b := range bases {
				if bmro, ok := memo[b]; ok {
					for _, x := range bmro {
						if !seen[x] {
							seen[x] = true
							fallback = append(fallback, x)
						}
					}
				} else if !seen[b] {
					seen[b] = true
					fallback = append(fallback, b)
				}
			}
			memo[cls] = fallback
			return fallback, nil
		}

		mro := append([]string{cls}, merged...)
		memo[cls] = mro
		return mro, nil
	}

	for cls := range basesOf {
		_, _ = linearize(cls)
	}
	return memo
}

func c3Merge(seqs [][]string) ([]string, error) {
	var result []string
	for {
		nonEmpty := seqs[:0]
		for _, s := range seqs {
			if len(s) > 0 {
				nonEmpty = append(nonEmpty, s)
			}
		}
		seqs = nonEmpty
		if len(seqs) == 0 {
			return result, nil
		}

		var candidate string
		found := false
		for _, s := range seqs {
			cand := s[0]
			inTail := false
			for _, other := range seqs {
				for i := 1; i < len(other); i++ {
					if other[i] == cand {
						inTail = true
						break
					}
				}
				if inTail {
					break
				}
			}
			if !inTail {
				candidate = cand
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("inconsistent C3 MRO hierarchy")
		}
		result = append(result, candidate)
		for i := range seqs {
			if len(seqs[i]) > 0 && seqs[i][0] == candidate {
				seqs[i] = seqs[i][1:]
			}
		}
	}
}

// ResolveMethodMRO resolves `Class.method` along C3 MRO starting at startOffset
// (0 for direct/instance calls, 1 for `super().method()`).
func ResolveMethodMRO(
	mro []string,
	startOffset int,
	methodName string,
	classMethods map[string]map[string]model.Symbol,
) (model.Symbol, bool) {
	if startOffset < 0 {
		startOffset = 0
	}
	for i := startOffset; i < len(mro); i++ {
		clsKey := mro[i]
		if meths, ok := classMethods[clsKey]; ok {
			if sym, found := meths[methodName]; found {
				return sym, true
			}
		}
	}
	return model.Symbol{}, false
}
