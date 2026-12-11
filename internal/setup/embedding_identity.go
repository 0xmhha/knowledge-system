package setup

import (
	"context"
	"encoding/json"
)

// ResolveEmbeddingIdentity returns the complete embedding-space identity of
// the configured backend. It is resolved before the build so dataset_id is
// independent of engine outputs. The removed v1 engine asked a `ckv identity`
// subcommand for it; the v2 identity is derived from the options and, for
// ollama, from the model digest the endpoint reports.
func ResolveEmbeddingIdentity(ctx context.Context, o Options) (json.RawMessage, error) {
	if err := o.CheckSupported(); err != nil {
		return nil, err
	}
	return ResolveV2EmbeddingIdentity(ctx, o)
}
