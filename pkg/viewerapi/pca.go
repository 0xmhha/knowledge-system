package viewerapi

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"path"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

type axisPole struct {
	Axis string `json:"axis,omitempty"`
	Pos  string `json:"pos"`
	Neg  string `json:"neg"`
}

// atlasMetaTuple matches the 9-element Atlas point metadata tuple:
// [chunk_id, sym, file, category, lang, kind, line, isTest, cluster].
// line is the first line of the symbol, or 0 when it is unknown.
type atlasMetaTuple [9]any

type cachedPCA struct {
	viewGen       int64
	slabCount     int
	fingerprint   [32]byte
	dims          int
	modelName     string
	mean          []float64
	components    [3][]float64
	axisScales    [3]float64
	evr           [3]float64
	n             int
	xyz           []float64
	meta          []atlasMetaTuple
	clusterLabels []string
	axes          []axisPole
}

func (c *cachedPCA) projectQuery(qVec []float32) []float64 {
	if c == nil || c.n == 0 || c.dims == 0 || len(qVec) != c.dims {
		return nil
	}
	out := make([]float64, 3)
	for axis := 0; axis < 3; axis++ {
		comp := c.components[axis]
		if len(comp) != c.dims {
			continue
		}
		var dot float64
		for j := 0; j < c.dims; j++ {
			dot += (float64(qVec[j]) - c.mean[j]) * comp[j]
		}
		v := dot / c.axisScales[axis]
		if v > 1 {
			v = 1
		} else if v < -1 {
			v = -1
		}
		out[axis] = v
	}
	return out
}

func (s *Server) getOrComputePCA() (*cachedPCA, error) {
	if s.cfg.Vector == nil {
		return &cachedPCA{}, nil
	}

	viewGen, err := s.activeViewGen()
	if err != nil {
		return nil, err
	}
	slabs, err := s.cfg.Vector.ListVectorChunkSlabs()
	if err != nil {
		return nil, err
	}
	fp := fingerprintSlabs(slabs)

	s.pcaMu.RLock()
	if s.pcaCache != nil && s.pcaCache.viewGen == viewGen && s.pcaCache.slabCount == len(slabs) && s.pcaCache.fingerprint == fp {
		cached := s.pcaCache
		s.pcaMu.RUnlock()
		return cached, nil
	}
	s.pcaMu.RUnlock()

	s.pcaMu.Lock()
	defer s.pcaMu.Unlock()
	if s.pcaCache != nil && s.pcaCache.viewGen == viewGen && s.pcaCache.slabCount == len(slabs) && s.pcaCache.fingerprint == fp {
		return s.pcaCache, nil
	}

	const maxPCASlabs = 25000
	sampled := slabs
	if len(slabs) > maxPCASlabs {
		sampled = make([]spi.VectorChunkSlab, 0, maxPCASlabs)
		step := float64(len(slabs)) / float64(maxPCASlabs)
		for i := 0; i < maxPCASlabs; i++ {
			idx := int(float64(i) * step)
			if idx >= len(slabs) {
				idx = len(slabs) - 1
			}
			sampled = append(sampled, slabs[idx])
		}
	}

	locations, err := s.listSymbolLocations(viewGen)
	if err != nil {
		return nil, err
	}
	computed, err := s.computeAtlasPCA(viewGen, sampled, len(slabs), fp, locations)
	if err != nil {
		return nil, err
	}
	s.pcaCache = computed
	return computed, nil
}

func fingerprintSlabs(slabs []spi.VectorChunkSlab) [32]byte {
	h := sha256.New()
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(len(slabs)))
	_, _ = h.Write(buf[:])
	for _, sl := range slabs {
		_, _ = h.Write([]byte(sl.ChunkID))
		_, _ = h.Write([]byte{0})
		binary.LittleEndian.PutUint64(buf[:], uint64(sl.Dims))
		_, _ = h.Write(buf[:])
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func (s *Server) computeAtlasPCA(viewGen int64, slabs []spi.VectorChunkSlab, totalSlabCount int, fp [32]byte, locations symbolLocations) (*cachedPCA, error) {
	mName, embedDims, _, _ := s.cfg.Vector.DetectVectorEmbedConfig()
	if mName == "" && s.cfg.QueryEmbedder != nil {
		mName = s.cfg.QueryEmbedder.ModelName()
	}

	chunksByID := make(map[string]model.VectorChunk, len(slabs))
	if len(slabs) > 0 {
		ids := make([]string, 0, len(slabs))
		for _, sl := range slabs {
			if sl.ChunkID != "" && sl.DriftStatus != "quarantined_untrusted" {
				ids = append(ids, sl.ChunkID)
			}
		}
		const batchSize = 500
		for i := 0; i < len(ids); i += batchSize {
			end := i + batchSize
			if end > len(ids) {
				end = len(ids)
			}
			hydrated, err := s.cfg.Vector.GetVectorChunksByIDs(ids[i:end])
			if err != nil {
				return nil, err
			}
			for _, ch := range hydrated {
				if isQuarantinedChunk(ch) {
					continue
				}
				chunksByID[ch.ChunkID] = ch
			}
		}
	}

	dims := embedDims
	if dims <= 0 {
		for _, sl := range slabs {
			if len(sl.VecInt8) > 0 {
				dims = len(sl.VecInt8)
				break
			}
			if sl.Dims > 0 {
				dims = sl.Dims
				break
			}
			if ch, ok := chunksByID[sl.ChunkID]; ok && len(ch.VecF32) > 0 {
				dims = len(ch.VecF32)
				break
			}
		}
	}

	type pointItem struct {
		slab  spi.VectorChunkSlab
		chunk model.VectorChunk
		vec   []float64
	}
	items := make([]pointItem, 0, len(slabs))
	for _, sl := range slabs {
		if sl.DriftStatus == "quarantined_untrusted" {
			continue
		}
		ch, hasChunk := chunksByID[sl.ChunkID]
		if hasChunk && isQuarantinedChunk(ch) {
			continue
		}
		vec := extractSlabVector(sl, ch, dims)
		if len(vec) == 0 || (dims > 0 && len(vec) != dims) {
			continue
		}
		if dims == 0 {
			dims = len(vec)
		}
		items = append(items, pointItem{slab: sl, chunk: ch, vec: vec})
	}

	n := len(items)
	if n == 0 || dims == 0 {
		return &cachedPCA{
			viewGen:     viewGen,
			slabCount:   totalSlabCount,
			fingerprint: fp,
			dims:        dims,
			modelName:   mName,
			xyz:         []float64{},
			meta:        []atlasMetaTuple{},
			axes:        []axisPole{},
		}, nil
	}

	// Center vectors.
	mean := make([]float64, dims)
	for _, it := range items {
		for j := 0; j < dims; j++ {
			mean[j] += it.vec[j]
		}
	}
	invN := 1.0 / float64(n)
	for j := 0; j < dims; j++ {
		mean[j] *= invN
	}

	centered := make([][]float64, n)
	residual := make([][]float64, n)
	var totalVar float64
	for i, it := range items {
		c := make([]float64, dims)
		r := make([]float64, dims)
		for j := 0; j < dims; j++ {
			v := it.vec[j] - mean[j]
			c[j] = v
			r[j] = v
			totalVar += v * v
		}
		centered[i] = c
		residual[i] = r
	}
	totalVar *= invN

	// Top-3 principal components via deflated power iteration.
	var components [3][]float64
	var evr [3]float64
	numComp := 3
	if n < numComp {
		numComp = n
	}
	if dims < numComp {
		numComp = dims
	}

	for k := 0; k < numComp; k++ {
		if totalVar <= 1e-18 {
			break
		}
		v := initialPrincipalGuess(dims, k, components[:k])
		if v == nil {
			break
		}
		proj := make([]float64, n)
		w := make([]float64, dims)
		const maxIters = 60
		for iter := 0; iter < maxIters; iter++ {
			for i := 0; i < n; i++ {
				proj[i] = dotF64(residual[i], v)
			}
			clear(w)
			for i := 0; i < n; i++ {
				p := proj[i]
				if p == 0 {
					continue
				}
				ri := residual[i]
				for j := 0; j < dims; j++ {
					w[j] += ri[j] * p
				}
			}
			for j := 0; j < dims; j++ {
				w[j] *= invN
			}
			orthogonalizeAgainst(w, components[:k])
			norm := normF64(w)
			if norm <= 1e-15 {
				v = nil
				break
			}
			invNorm := 1.0 / norm
			var diff float64
			for j := 0; j < dims; j++ {
				nv := w[j] * invNorm
				d := nv - v[j]
				diff += d * d
				v[j] = nv
			}
			if diff < 1e-20 {
				break
			}
		}
		if v == nil {
			break
		}
		canonicalizeSign(v)
		components[k] = v

		var lambda float64
		for i := 0; i < n; i++ {
			p := dotF64(residual[i], v)
			lambda += p * p
			if p != 0 {
				ri := residual[i]
				for j := 0; j < dims; j++ {
					ri[j] -= p * v[j]
				}
			}
		}
		lambda *= invN
		evr[k] = lambda / totalVar
	}

	// Ensure unused components are zero vectors of length dims for safe projection.
	for k := 0; k < 3; k++ {
		if len(components[k]) == 0 {
			components[k] = make([]float64, dims)
		}
	}

	// Project points and normalize each axis to [-1, 1].
	xyz := make([]float64, n*3)
	var axisScales [3]float64
	for k := 0; k < 3; k++ {
		var maxAbs float64
		for i := 0; i < n; i++ {
			val := dotF64(centered[i], components[k])
			xyz[i*3+k] = val
			if a := math.Abs(val); a > maxAbs {
				maxAbs = a
			}
		}
		if maxAbs < 1e-9 {
			maxAbs = 1
		}
		axisScales[k] = maxAbs
		invScale := 1.0 / maxAbs
		for i := 0; i < n; i++ {
			xyz[i*3+k] *= invScale
		}
	}

	// Deterministic spherical k-means clustering (k = min(16, n)).
	vecs := make([][]float64, n)
	for i := 0; i < n; i++ {
		vecs[i] = items[i].vec
	}
	clusters := sphericalKMeans(vecs, min(16, n))

	meta := make([]atlasMetaTuple, n)
	clusterCounts := make(map[int]map[string]int)
	for i, it := range items {
		sym := it.chunk.Title
		if sym == "" {
			sym = path.Base(it.slab.SourcePath)
		}
		filePath := it.slab.SourcePath
		if filePath == "" {
			filePath = it.chunk.SourcePath
		}
		category := it.chunk.RationaleSlot
		if category == "" {
			category = it.slab.SourceKind
		}
		lang := it.chunk.Language
		kind := it.slab.SourceKind
		isTest := 0
		if strings.Contains(strings.ToLower(filePath), "_test.") || strings.Contains(strings.ToLower(filePath), "/test") {
			isTest = 1
		}
		cl := clusters[i]
		meta[i] = atlasMetaTuple{
			it.slab.ChunkID,
			sym,
			filePath,
			category,
			lang,
			kind,
			locations.linesOf(it.slab.ChunkID, filePath).start,
			isTest,
			cl,
		}
		if clusterCounts[cl] == nil {
			clusterCounts[cl] = make(map[string]int)
		}
		labelTok := clusterTokenForPoint(filePath, kind, sym)
		clusterCounts[cl][labelTok]++
	}

	kClusters := min(16, n)
	clusterLabels := make([]string, kClusters)
	for cl := 0; cl < kClusters; cl++ {
		clusterLabels[cl] = topClusterLabel(cl, clusterCounts[cl])
	}

	axes := computeAxisPoles(xyz, meta)

	return &cachedPCA{
		viewGen:       viewGen,
		slabCount:     totalSlabCount,
		fingerprint:   fp,
		dims:          dims,
		modelName:     mName,
		mean:          mean,
		components:    components,
		axisScales:    axisScales,
		evr:           evr,
		n:             n,
		xyz:           xyz,
		meta:          meta,
		clusterLabels: clusterLabels,
		axes:          axes,
	}, nil
}

func extractSlabVector(sl spi.VectorChunkSlab, ch model.VectorChunk, dims int) []float64 {
	if len(sl.VecInt8) > 0 && sl.VecScale > 0 {
		scale := float64(sl.VecScale)
		if math.IsNaN(scale) || math.IsInf(scale, 0) {
			return nil
		}
		out := make([]float64, len(sl.VecInt8))
		for i, q := range sl.VecInt8 {
			v := float64(q) * scale
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil
			}
			out[i] = v
		}
		return out
	}
	if len(ch.VecF32) > 0 {
		out := make([]float64, len(ch.VecF32))
		for i, v := range ch.VecF32 {
			f := float64(v)
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return nil
			}
			out[i] = f
		}
		return out
	}
	if len(ch.VecInt8) > 0 && ch.VecScale > 0 {
		scale := float64(ch.VecScale)
		if math.IsNaN(scale) || math.IsInf(scale, 0) {
			return nil
		}
		out := make([]float64, len(ch.VecInt8))
		for i, q := range ch.VecInt8 {
			v := float64(q) * scale
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil
			}
			out[i] = v
		}
		return out
	}
	if dims > 0 && len(sl.VecInt8) == dims {
		return make([]float64, dims)
	}
	return nil
}

func initialPrincipalGuess(dims, compIdx int, prev [][]float64) []float64 {
	v := make([]float64, dims)
	for j := 0; j < dims; j++ {
		v[j] = math.Cos(float64(compIdx+1)*float64(j+1)*0.61803398875) +
			0.5*math.Sin(float64(compIdx+2)*float64(j+1)*0.31415926535)
	}
	orthogonalizeAgainst(v, prev)
	if n := normF64(v); n > 1e-12 {
		inv := 1.0 / n
		for j := range v {
			v[j] *= inv
		}
		return v
	}
	for basis := 0; basis < dims; basis++ {
		clear(v)
		v[basis] = 1
		orthogonalizeAgainst(v, prev)
		if n := normF64(v); n > 1e-12 {
			inv := 1.0 / n
			for j := range v {
				v[j] *= inv
			}
			return v
		}
	}
	return nil
}

func orthogonalizeAgainst(v []float64, basis [][]float64) {
	for _, u := range basis {
		if len(u) != len(v) {
			continue
		}
		d := dotF64(v, u)
		if d == 0 {
			continue
		}
		for j := range v {
			v[j] -= d * u[j]
		}
	}
}

func canonicalizeSign(v []float64) {
	var maxAbs float64
	maxIdx := 0
	for i, x := range v {
		if a := math.Abs(x); a > maxAbs {
			maxAbs = a
			maxIdx = i
		}
	}
	if v[maxIdx] < 0 {
		for i := range v {
			v[i] = -v[i]
		}
	}
}

func dotF64(a, b []float64) float64 {
	var s float64
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}

func normF64(v []float64) float64 {
	return math.Sqrt(dotF64(v, v))
}

func normalizeF64Copy(v []float64) []float64 {
	out := make([]float64, len(v))
	copy(out, v)
	n := normF64(out)
	if n > 0 {
		inv := 1.0 / n
		for i := range out {
			out[i] *= inv
		}
	}
	return out
}

func sphericalKMeans(vecs [][]float64, k int) []int {
	n := len(vecs)
	if n == 0 || k <= 0 {
		return nil
	}
	if k > n {
		k = n
	}
	dims := len(vecs[0])
	unit := make([][]float64, n)
	for i, v := range vecs {
		unit[i] = normalizeF64Copy(v)
	}

	// Deterministic farthest-first seeding.
	centroids := make([][]float64, 0, k)
	centroids = append(centroids, normalizeF64Copy(unit[0]))
	minMaxSim := make([]float64, n)
	for i := 0; i < n; i++ {
		minMaxSim[i] = dotF64(unit[i], centroids[0])
	}
	for m := 1; m < k; m++ {
		bestIdx := 0
		bestSim := math.Inf(1)
		for i := 0; i < n; i++ {
			if minMaxSim[i] < bestSim {
				bestSim = minMaxSim[i]
				bestIdx = i
			}
		}
		c := normalizeF64Copy(unit[bestIdx])
		centroids = append(centroids, c)
		for i := 0; i < n; i++ {
			if s := dotF64(unit[i], c); s > minMaxSim[i] {
				minMaxSim[i] = s
			}
		}
	}

	assign := make([]int, n)
	for i := range assign {
		assign[i] = -1
	}

	const maxIters = 20
	for iter := 0; iter < maxIters; iter++ {
		changed := false
		for i := 0; i < n; i++ {
			bestC := 0
			bestSim := -2.0
			for cIdx, c := range centroids {
				if s := dotF64(unit[i], c); s > bestSim {
					bestSim = s
					bestC = cIdx
				}
			}
			if assign[i] != bestC {
				assign[i] = bestC
				changed = true
			}
		}
		if !changed && iter > 0 {
			break
		}

		sums := make([][]float64, k)
		counts := make([]int, k)
		for cIdx := 0; cIdx < k; cIdx++ {
			sums[cIdx] = make([]float64, dims)
		}
		for i := 0; i < n; i++ {
			cIdx := assign[i]
			counts[cIdx]++
			ui := unit[i]
			sc := sums[cIdx]
			for j := 0; j < dims; j++ {
				sc[j] += ui[j]
			}
		}
		for cIdx := 0; cIdx < k; cIdx++ {
			if counts[cIdx] > 0 {
				centroids[cIdx] = normalizeF64Copy(sums[cIdx])
			}
		}
	}
	return assign
}

func clusterTokenForPoint(filePath, kind, sym string) string {
	if filePath != "" {
		dir := path.Dir(filePath)
		if dir != "." && dir != "/" && dir != "" {
			parts := strings.Split(strings.Trim(dir, "/"), "/")
			if len(parts) > 0 {
				return parts[len(parts)-1]
			}
		}
		return path.Base(filePath)
	}
	if kind != "" {
		return kind
	}
	if sym != "" {
		return sym
	}
	return "cluster"
}

func topClusterLabel(id int, counts map[string]int) string {
	if len(counts) == 0 {
		return fmt.Sprintf("c%d", id)
	}
	bestTok := ""
	bestCnt := -1
	for tok, cnt := range counts {
		if cnt > bestCnt || (cnt == bestCnt && tok < bestTok) {
			bestCnt = cnt
			bestTok = tok
		}
	}
	return fmt.Sprintf("c%d:%s", id, bestTok)
}

func computeAxisPoles(xyz []float64, meta []atlasMetaTuple) []axisPole {
	n := len(meta)
	if n == 0 {
		return []axisPole{}
	}
	axisNames := [3]string{"PC1", "PC2", "PC3"}
	out := make([]axisPole, 3)
	for axis := 0; axis < 3; axis++ {
		type rankedPt struct {
			val   float64
			label string
		}
		pts := make([]rankedPt, n)
		for i := 0; i < n; i++ {
			lbl, _ := meta[i][1].(string)
			if lbl == "" {
				lbl, _ = meta[i][0].(string)
			}
			pts[i] = rankedPt{val: xyz[i*3+axis], label: lbl}
		}
		sort.Slice(pts, func(i, j int) bool {
			if pts[i].val != pts[j].val {
				return pts[i].val > pts[j].val
			}
			return pts[i].label < pts[j].label
		})
		var posLabels, negLabels []string
		for i := 0; i < len(pts) && i < 2; i++ {
			if pts[i].label != "" {
				posLabels = append(posLabels, pts[i].label)
			}
		}
		for i := len(pts) - 1; i >= 0 && len(negLabels) < 2; i-- {
			if pts[i].label != "" {
				negLabels = append(negLabels, pts[i].label)
			}
		}
		out[axis] = axisPole{
			Axis: axisNames[axis],
			Pos:  strings.Join(posLabels, ", "),
			Neg:  strings.Join(negLabels, ", "),
		}
	}
	return out
}

func isQuarantinedChunk(ch model.VectorChunk) bool {
	return ch.DriftStatus == "quarantined_untrusted" || ch.AuthorType == "quarantined_untrusted"
}
