package logic

// Header represents a cached block header.
type Header struct {
	Height uint64
	Extra  string
}

// HeaderCache stores block headers keyed by hash.
type HeaderCache struct {
	entries map[string]*Header
}

// NewHeaderCache constructs an empty HeaderCache.
func NewHeaderCache() *HeaderCache {
	return &HeaderCache{entries: map[string]*Header{}}
}

// Put stores a header pointer in the cache.
func (c *HeaderCache) Put(key string, h *Header) {
	c.entries[key] = h
}

// GetCachedHeader returns the internal *Header pointer directly without copying (GT-GO-17).
func (c *HeaderCache) GetCachedHeader(key string) *Header {
	return c.entries[key]
}

// FormatHeaderRPC formats a cached header for RPC output.
// BUG (GT-GO-17): mutates h.Extra on the shared cached pointer in place.
func FormatHeaderRPC(cache *HeaderCache, key string) string {
	h := cache.GetCachedHeader(key)
	if h == nil {
		return ""
	}
	h.Extra = "rpc:" + h.Extra
	return h.Extra
}
