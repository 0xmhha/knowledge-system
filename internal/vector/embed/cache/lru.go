// Package cache preserves the internal import path for the shared embedding cache.
package cache

import (
	"time"

	shared "github.com/0xmhha/knowledge-system/pkg/vector/embed/cache"
	"github.com/0xmhha/knowledge-system/pkg/vector/types"
)

const DefaultSize = shared.DefaultSize
const MaxSize = shared.MaxSize
const DefaultVerifyTTL = shared.DefaultVerifyTTL

type Cached = shared.Cached

func New(emb types.Embedder, size int) *Cached { return shared.New(emb, size) }
func NewWithVerifyTTL(emb types.Embedder, size int, ttl time.Duration) *Cached {
	return shared.NewWithVerifyTTL(emb, size, ttl)
}
func ValidateSize(size int) error { return shared.ValidateSize(size) }
