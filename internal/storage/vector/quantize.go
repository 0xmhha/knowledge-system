package vector

import "math"

// QuantizeInt8 performs symmetric per-vector INT8 quantization where
// scale = max(|v|) / 127.0. Returns nil, 0 for an empty vector, and a zero
// slice with scale 0 for an all-zero vector.
func QuantizeInt8(v []float32) ([]int8, float32) {
	if len(v) == 0 {
		return nil, 0
	}
	var maxAbs float64
	for _, x := range v {
		ax := math.Abs(float64(x))
		if ax > maxAbs {
			maxAbs = ax
		}
	}
	out := make([]int8, len(v))
	if maxAbs == 0 {
		return out, 0
	}
	scale := float32(maxAbs / 127.0)
	invScale := 1.0 / float64(scale)
	for i, x := range v {
		q := math.Round(float64(x) * invScale)
		if q > 127 {
			q = 127
		} else if q < -127 {
			q = -127
		}
		out[i] = int8(q)
	}
	return out, scale
}

// EncodeInt8s serializes an int8 slice into raw bytes for BLOB storage.
func EncodeInt8s(vals []int8) []byte {
	if len(vals) == 0 {
		return nil
	}
	buf := make([]byte, len(vals))
	for i, v := range vals {
		buf[i] = byte(v)
	}
	return buf
}

// DecodeInt8s deserializes raw bytes back into an int8 slice.
func DecodeInt8s(b []byte) []int8 {
	if len(b) == 0 {
		return nil
	}
	out := make([]int8, len(b))
	for i, v := range b {
		out[i] = int8(v)
	}
	return out
}

// TruncateMRL truncates v to targetDim components (when targetDim > 0 and
// targetDim < len(v)) and L2-renormalizes the result to unit length, supporting
// Matryoshka Representation Learning (MRL) prefix embeddings.
func TruncateMRL(v []float32, targetDim int) []float32 {
	if len(v) == 0 {
		return nil
	}
	n := len(v)
	if targetDim > 0 && targetDim < n {
		n = targetDim
	}
	out := make([]float32, n)
	copy(out, v[:n])
	l2NormalizeFloat32(out)
	return out
}

// DotInt8Unrolled8 computes the integer dot product sum(a[i]*b[i]) using an
// 8-way unrolled pure-Go loop with bounds-check elimination. Returns 0 when
// slices are empty or have mismatched lengths.
func DotInt8Unrolled8(a, b []int8) int32 {
	n := len(a)
	if n == 0 || n != len(b) {
		return 0
	}
	var s0, s1, s2, s3, s4, s5, s6, s7 int32
	i := 0
	limit := n - 7
	for ; i < limit; i += 8 {
		pa := a[i : i+8 : i+8]
		pb := b[i : i+8 : i+8]
		s0 += int32(pa[0]) * int32(pb[0])
		s1 += int32(pa[1]) * int32(pb[1])
		s2 += int32(pa[2]) * int32(pb[2])
		s3 += int32(pa[3]) * int32(pb[3])
		s4 += int32(pa[4]) * int32(pb[4])
		s5 += int32(pa[5]) * int32(pb[5])
		s6 += int32(pa[6]) * int32(pb[6])
		s7 += int32(pa[7]) * int32(pb[7])
	}
	sum := (s0 + s1) + (s2 + s3) + (s4 + s5) + (s6 + s7)
	for ; i < n; i++ {
		sum += int32(a[i]) * int32(b[i])
	}
	return sum
}

// CosineInt8 approximates the cosine similarity of two unit-normalized vectors
// quantized with QuantizeInt8, clamped to [-1, 1].
func CosineInt8(qA []int8, scaleA float32, qB []int8, scaleB float32) float32 {
	if len(qA) == 0 || len(qA) != len(qB) || scaleA <= 0 || scaleB <= 0 {
		return 0
	}
	dot := DotInt8Unrolled8(qA, qB)
	sim := float64(dot) * float64(scaleA) * float64(scaleB)
	if sim > 1.0 {
		return 1.0
	}
	if sim < -1.0 {
		return -1.0
	}
	return float32(sim)
}
